package ingest

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"spendbox/internal/categorizer"
	"spendbox/internal/config"
	"spendbox/internal/model"
	"spendbox/internal/pdf"
	"spendbox/internal/store"
)

// ScanSummary summarizes the result of a single Inbox scan pass.
type ScanSummary struct {
	Scanned     int      `json:"scanned"`
	Ingested    int      `json:"ingested"`
	NeedsReview int      `json:"needs_review"`
	Skipped     int      `json:"skipped"`
	Errors      []string `json:"errors,omitempty"`
}

// Service watches and processes PDF statements dropped into SyncDir/Inbox/.
type Service struct {
	mu          sync.Mutex
	catMu       sync.Mutex
	bgCtx       context.Context
	cfg         *config.Config
	store       *store.Store
	extractor   *pdf.Extractor
	registry    *pdf.Registry
	classifier  categorizer.LocalLLMClassifier
	synthesizer pdf.ProfileSynthesizer
}

// SetBackgroundContext sets the lifecycle context used for async post-ingest tasks
// (such as background local-LLM merchant auto-categorization).
func (s *Service) SetBackgroundContext(ctx context.Context) {
	if ctx != nil {
		s.bgCtx = ctx
	}
}

// SetClassifier attaches an optional local-LLM merchant classifier used after ingestion
// when cfg.LLM.AutoCategorize is enabled.
func (s *Service) SetClassifier(c categorizer.LocalLLMClassifier) {
	s.classifier = c
}

// SetSynthesizer attaches an optional local-LLM declarative parser synthesizer used to turn
// a first-encounter LLM-parsed statement into a verified local YAML parser (config/parsers.yaml).
func (s *Service) SetSynthesizer(syn pdf.ProfileSynthesizer) {
	s.synthesizer = syn
}

// New creates an ingestion Service and ensures SyncDir/{Inbox,NeedsReview,Archive} exist.
func New(cfg *config.Config, st *store.Store, reg *pdf.Registry) (*Service, error) {
	for _, sub := range []string{"Inbox", "NeedsReview", "Archive"} {
		if err := os.MkdirAll(filepath.Join(cfg.SyncDir, sub), 0o700); err != nil {
			return nil, fmt.Errorf("mkdir sync/%s: %w", sub, err)
		}
	}
	return &Service{
		bgCtx:     context.Background(),
		cfg:       cfg,
		store:     st,
		extractor: pdf.NewExtractor(cfg.PDFToTextBin),
		registry:  reg,
	}, nil
}

// MaxPDFBytes caps individual statement PDF size to prevent disk/memory exhaustion.
const MaxPDFBytes int64 = 25 * 1024 * 1024

// ScanOnce inspects SyncDir/Inbox/ for new PDFs, validates them, persists parsed JSON,
// backs up the raw PDF locally, and (when AutoFile is enabled) moves each file into
// Archive/<account>/<YYYY>/<YYYY-MM>_<account>.pdf or NeedsReview/.
// Uses a cross-process OS flock (state/sync.lock) so scanning never races with rclone bisync.
func (s *Service) ScanOnce(ctx context.Context) ScanSummary {
	var newlyIngested []model.Transaction
	sum := s.scanLocked(ctx, &newlyIngested)

	// Run LLM merchant auto-categorization asynchronously AFTER releasing sync.lock
	// so rclone bisync and the Web UI are never blocked by multi-second CPU LLM calls.
	if len(newlyIngested) > 0 && s.cfg.LLM.AutoCategorize && s.classifier != nil {
		bgCtx := s.bgCtx
		if bgCtx == nil {
			bgCtx = context.Background()
		}
		if bgCtx.Err() == nil {
			go s.autoCategorizeNewMerchants(bgCtx, newlyIngested)
		}
	}
	return sum
}

func (s *Service) scanLocked(ctx context.Context, newlyIngested *[]model.Transaction) ScanSummary {
	s.mu.Lock()
	defer s.mu.Unlock()

	var sum ScanSummary
	if ctx.Err() != nil {
		return sum
	}
	lockPath := filepath.Join(s.store.DataDir(), "state", "sync.lock")
	lockFile, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		sum.Errors = append(sum.Errors, fmt.Sprintf("open sync.lock: %v", err))
		return sum
	}
	defer lockFile.Close()
	if err := syscall.Flock(int(lockFile.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		// Another sync (e.g. rclone bisync) currently holds the lock; skip cleanly until next pass.
		sum.Skipped++
		return sum
	}
	defer func() { _ = syscall.Flock(int(lockFile.Fd()), syscall.LOCK_UN) }()

	inboxDir := filepath.Join(s.cfg.SyncDir, "Inbox")
	synthAttempted := make(map[string]bool)
	_ = filepath.WalkDir(inboxDir, func(path string, d os.DirEntry, err error) error {
		if ctx.Err() != nil {
			return filepath.SkipAll
		}
		if err != nil {
			sum.Errors = append(sum.Errors, err.Error())
			return nil
		}
		if d.IsDir() {
			return nil
		}
		// Only regular files: never follow symlinks (e.g. a link to /etc/spendbox/env) into raw/.
		if !d.Type().IsRegular() {
			return nil
		}
		name := d.Name()
		if isIgnoredTempFile(name) || !strings.EqualFold(filepath.Ext(name), ".pdf") {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		if info.Size() > MaxPDFBytes {
			sum.Scanned++
			hash, hErr := fileSHA256(path)
			if hErr != nil {
				sum.Errors = append(sum.Errors, hErr.Error())
				return nil
			}
			st, pErr := s.sendToNeedsReview(path, name, hash, "", "",
				fmt.Sprintf("file exceeds max PDF size (%d MB > 25 MB)", info.Size()/(1024*1024)), nil)
			if st == "needs_review" {
				sum.NeedsReview++
			}
			if pErr != nil {
				sum.Errors = append(sum.Errors, pErr.Error())
			}
			return nil
		}
		// Wait until file is stable (not mid-sync) unless StableWaitSec == 0 (tests).
		if s.cfg.StableWaitSec > 0 && time.Since(info.ModTime()) < time.Duration(s.cfg.StableWaitSec)*time.Second {
			sum.Skipped++
			return nil
		}

		sum.Scanned++
		status, txs, procErr := s.processFile(ctx, path, name, synthAttempted)
		switch status {
		case "ingested":
			sum.Ingested++
			if len(txs) > 0 {
				*newlyIngested = append(*newlyIngested, txs...)
			}
		case "needs_review":
			sum.NeedsReview++
		case "skipped":
			sum.Skipped++
		}
		if procErr != nil {
			sum.Errors = append(sum.Errors, fmt.Sprintf("%s: %v", name, procErr))
		}
		return nil
	})
	return sum
}

func (s *Service) processFile(ctx context.Context, path string, origName string, synthAttempted map[string]bool) (string, []model.Transaction, error) {
	if ctx.Err() != nil {
		return "skipped", nil, nil
	}
	hash, err := fileSHA256(path)
	if err != nil {
		return "skipped", nil, err
	}
	if rec, exists := s.store.IsIngested(hash); exists {
		// Already processed previously (duplicate upload). If auto-filing is on, file the copy next to the original.
		if s.cfg.AutoFile && rec.FinalPath != "" && rec.FinalPath != path {
			switch rec.Status {
			case "ingested":
				_ = moveFile(path, rec.FinalPath) // identical content (same SHA-256)
			case "needs_review":
				_ = moveFile(path, uniquePath(rec.FinalPath, hash))
			}
		}
		return "skipped", nil, nil
	}

	// Copy raw PDF into immutable local archive BEFORE moving anything in SyncDir.
	rawBackup := filepath.Join(s.store.DataDir(), "raw", hash+".pdf")
	if err := copyFile(path, rawBackup); err != nil {
		return "skipped", nil, fmt.Errorf("backup raw pdf: %w", err)
	}

	layoutText, err := s.extractor.ExtractLayout(ctx, rawBackup)
	if err != nil {
		if ctx.Err() != nil {
			return "skipped", nil, nil
		}
		st, pErr := s.sendToNeedsReview(path, origName, hash, "", "", fmt.Sprintf("pdftotext failed: %v", err), nil)
		return st, nil, pErr
	}

	acct, matched := pdf.Fingerprint(s.store.Accounts(), layoutText)
	var parsed *pdf.ParsedStatement
	usedLLMParse := false
	if !matched {
		if !s.cfg.LLM.Enabled() || !s.cfg.LLM.FallbackParse {
			st, pErr := s.sendToNeedsReview(path, origName, hash, "", "", "unrecognized bank/account (no match in config/accounts.yaml)", nil)
			return st, nil, pErr
		}
		llmProf, ok := s.registry.Get("llm")
		if !ok {
			st, pErr := s.sendToNeedsReview(path, origName, hash, "", "", "llm parser profile not registered", nil)
			return st, nil, pErr
		}
		parsed, err = pdf.ParseWithContext(ctx, llmProf, model.Account{}, layoutText)
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, pdf.ErrParserUnavailable) {
				log.Printf("deferring file %s (auto-detect): %v", shortHash(hash), err)
				return "skipped", nil, nil
			}
			st, pErr := s.sendToNeedsReview(path, origName, hash, "", "", fmt.Sprintf("llm auto-detect parse failed: %v", err), nil)
			return st, nil, pErr
		}
		usedLLMParse = true
		var regErr error
		acct, regErr = s.resolveOrRegisterAccount(parsed.Account, layoutText)
		if regErr != nil {
			st, pErr := s.sendToNeedsReview(path, origName, hash, "", parsed.StatementMonth, regErr.Error(), nil)
			return st, nil, pErr
		}
		rebindStatementAccount(parsed, acct)
	} else {
		parsed, usedLLMParse, err = s.parseWithWaterfall(ctx, acct, layoutText)
		if err != nil {
			// Sleep-safe / shutdown-safe: leave the PDF in Inbox for the next scan.
			if ctx.Err() != nil || errors.Is(err, pdf.ErrParserUnavailable) {
				log.Printf("deferring file %s (%s): %v", shortHash(hash), acct.Slug, err)
				return "skipped", nil, nil
			}
			st, pErr := s.sendToNeedsReview(path, origName, hash, acct.Slug, "", fmt.Sprintf("parse failed: %v", err), nil)
			return st, nil, pErr
		}
	}

	// Penny-exact reconciliation gate.
	if !parsed.Reconciliation.Passed {
		st, pErr := s.sendToNeedsReview(path, origName, hash, acct.Slug, parsed.StatementMonth,
			"reconciliation failed: "+parsed.Reconciliation.Message, &parsed.Reconciliation)
		return st, nil, pErr
	}

	year := parsed.StatementMonth[:4]
	stmtID := fmt.Sprintf("%s_%s", acct.Slug, parsed.StatementMonth)
	// Never silently overwrite a different statement for the same account + month.
	if s.store.StatementConflict(stmtID, hash) {
		st, pErr := s.sendToNeedsReview(path, origName, hash, acct.Slug, parsed.StatementMonth,
			fmt.Sprintf("a different statement for %s %s is already ingested (dismiss or remove it first)", acct.Slug, parsed.StatementMonth), &parsed.Reconciliation)
		return st, nil, pErr
	}
	finalName := fmt.Sprintf("%s_%s.pdf", parsed.StatementMonth, acct.Slug)
	finalPath := path
	if s.cfg.AutoFile {
		dst := filepath.Join(s.cfg.SyncDir, "Archive", acct.Slug, year, finalName)
		if existing, err := fileSHA256(dst); err == nil && existing != hash {
			st, pErr := s.sendToNeedsReview(path, origName, hash, acct.Slug, parsed.StatementMonth,
				"a different PDF already exists at this statement's Archive path", &parsed.Reconciliation)
			return st, nil, pErr
		}
		if err := moveFile(path, dst); err != nil {
			return "skipped", nil, fmt.Errorf("archive move: %w", err)
		}
		finalPath = dst
	}

	st := &model.Statement{
		ID:             stmtID,
		AccountSlug:    acct.Slug,
		StatementMonth: parsed.StatementMonth,
		ClosingDate:    parsed.ClosingDate,
		SourceSHA256:   hash,
		ArchivedPath:   finalPath,
		IngestedAt:     time.Now().UTC(),
		Totals:         parsed.Totals,
		Reconciliation: parsed.Reconciliation,
		Transactions:   parsed.Transactions,
	}
	rec := model.IngestRecord{
		SHA256:         hash,
		OriginalName:   origName,
		Status:         "ingested",
		AccountSlug:    acct.Slug,
		StatementMonth: parsed.StatementMonth,
		FinalPath:      finalPath,
		ProcessedAt:    time.Now().UTC(),
	}
	if err := s.store.SaveStatement(st, rec); err != nil {
		return "skipped", nil, err
	}

	// Self-learning deterministic parser rule: when a brand-new or auto-learned account was just
	// parsed & penny-reconciled by the local LLM, synthesize and verify a reusable YAML parser
	// right away so subsequent PDFs from the same bank (even later in this same scan!) parse in ~40ms.
	if usedLLMParse && s.synthesizer != nil && !synthAttempted[acct.Slug] &&
		(acct.ParserProfile == "" || acct.ParserProfile == "llm" || strings.HasPrefix(acct.ParserProfile, "auto_")) {
		synthAttempted[acct.Slug] = true
		if pc, synthErr := s.LearnParserProfile(ctx, acct, layoutText, parsed, true); synthErr != nil {
			log.Printf("parser synthesis skipped for %s (keeping llm fallback): %v", acct.Slug, synthErr)
		} else {
			log.Printf("learned deterministic parser profile %q for %s (saved to config/parsers.yaml)", pc.Name, acct.Slug)
		}
	}
	return "ingested", st.Transactions, nil
}

// LearnParserProfile invokes the configured ProfileSynthesizer on a verified statement and,
// when persist is true, registers the compiled profile in memory, saves it to config/parsers.yaml,
// and binds acct.Slug to it in config/accounts.yaml.
func (s *Service) LearnParserProfile(ctx context.Context, acct model.Account, layoutText string, verified *pdf.ParsedStatement, persist bool) (config.ParserConfig, error) {
	if s.synthesizer == nil {
		return config.ParserConfig{}, fmt.Errorf("parser synthesizer not configured (enable local LLM)")
	}
	pc, err := s.synthesizer.SynthesizeProfile(ctx, acct, layoutText, verified)
	if err != nil {
		return config.ParserConfig{}, err
	}
	prof, err := pdf.NewDeclarativeProfile(pc)
	if err != nil {
		return config.ParserConfig{}, err
	}
	if persist {
		if err := s.store.SaveParser(pc); err != nil {
			return config.ParserConfig{}, err
		}
		s.registry.Register(prof)
		if err := s.store.SetAccountParserProfile(acct.Slug, pc.Name); err != nil {
			return config.ParserConfig{}, err
		}
	}
	return pc, nil
}

// resolveOrRegisterAccount binds an LLM-detected account to an existing one (by verified last-4 + type)
// or auto-registers it. It refuses accounts whose last-4 digits cannot be verified in the statement text,
// because an institution-name-only fingerprint would match every later statement from that bank.
func (s *Service) resolveOrRegisterAccount(detected model.Account, layoutText string) (model.Account, error) {
	last4 := strings.TrimSpace(detected.Last4)
	if len(last4) != 4 || strings.Trim(last4, "0123456789") != "" || !strings.Contains(layoutText, last4) {
		return model.Account{}, fmt.Errorf("auto-detected account could not be verified (no matching last-4 digits in statement); add it to accounts.yaml")
	}
	existing := s.store.Accounts()
	for _, a := range existing {
		if a.Last4 == last4 && a.Type == detected.Type {
			return a, nil
		}
	}

	// Ensure newly auto-registered accounts only keep verified fingerprint fields that actually appear in layoutText.
	lower := strings.ToLower(layoutText)
	acct := detected
	acct.Last4 = last4
	acct.ParserProfile = "llm"
	for _, a := range existing {
		if a.Slug == acct.Slug {
			acct.Slug = acct.Slug + "-" + last4 // different card at the same issuer
			break
		}
	}
	var kws []string
	if acct.Institution != "" && strings.Contains(lower, strings.ToLower(acct.Institution)) {
		kws = append(kws, acct.Institution)
	}
	if len(kws) == 0 && acct.Name != "" && strings.Contains(lower, strings.ToLower(acct.Name)) {
		kws = append(kws, acct.Name)
	}
	acct.MatchKeywords = kws

	updated := append(existing, acct)
	if err := s.store.SaveAccounts(updated); err != nil {
		log.Printf("warning: failed to auto-register account %s: %v", acct.Slug, err)
	} else {
		log.Printf("auto-registered account slug=%s type=%s", acct.Slug, acct.Type)
	}
	return acct, nil
}

func rebindStatementAccount(parsed *pdf.ParsedStatement, acct model.Account) {
	parsed.Account = acct
	stmtID := fmt.Sprintf("%s_%s", acct.Slug, parsed.StatementMonth)
	for i := range parsed.Transactions {
		tx := &parsed.Transactions[i]
		tx.AccountSlug = acct.Slug
		tx.StatementID = stmtID
		tx.ID = pdf.StableTxID(stmtID, tx.Date, tx.Description, tx.AmountCents, i)
	}
}

func (s *Service) parseWithWaterfall(ctx context.Context, acct model.Account, layoutText string) (*pdf.ParsedStatement, bool, error) {
	profileName := acct.ParserProfile
	if profileName == "" && s.cfg.LLM.FallbackParse {
		profileName = "llm"
	}
	profile, ok := s.registry.Get(profileName)
	if !ok {
		if s.cfg.LLM.Enabled() && s.cfg.LLM.FallbackParse {
			if llmProf, ok2 := s.registry.Get("llm"); ok2 {
				p, err := pdf.ParseWithContext(ctx, llmProf, acct, layoutText)
				return p, true, err
			}
		}
		return nil, false, fmt.Errorf("parser profile %q not registered", profileName)
	}

	parsed, err := pdf.ParseWithContext(ctx, profile, acct, layoutText)
	if err == nil && parsed.Reconciliation.Passed {
		return parsed, profileName == "llm", nil
	}
	if errors.Is(err, pdf.ErrParserUnavailable) {
		return nil, profileName == "llm", err
	}
	// Hybrid waterfall: if deterministic profile failed (or failed reconciliation) and fallback_parse is on, try local LLM.
	if s.cfg.LLM.FallbackParse && profileName != "llm" {
		if llmProf, ok := s.registry.Get("llm"); ok {
			llmParsed, llmErr := pdf.ParseWithContext(ctx, llmProf, acct, layoutText)
			if llmErr == nil {
				return llmParsed, true, nil
			}
			if errors.Is(llmErr, pdf.ErrParserUnavailable) {
				return nil, true, llmErr
			}
		}
	}
	return parsed, profileName == "llm", err
}

func (s *Service) autoCategorizeNewMerchants(ctx context.Context, txs []model.Transaction) {
	candidates := make(map[string]bool, len(txs))
	for _, tx := range txs {
		if tx.MerchantKey != "" && !model.IsCheckMerchant(tx.MerchantKey) {
			candidates[tx.MerchantKey] = true
		}
	}
	if len(candidates) == 0 {
		return
	}
	evaluated, added, err := s.runAutoCategorize(ctx, candidates)
	if err != nil {
		log.Printf("llm auto-categorize stopped after %d rule(s) (of %d unseen): %v", added, evaluated, err)
		return
	}
	if evaluated > 0 {
		log.Printf("llm auto-categorize: added %d rule(s) across %d unseen merchant(s)", added, evaluated)
	}
}

// AutoCategorizeUncategorized classifies all currently uncategorized non-check merchants across
// all stored statements using the configured local LLM classifier.
func (s *Service) AutoCategorizeUncategorized(ctx context.Context) (evaluated int, added int, err error) {
	if s.classifier == nil {
		return 0, 0, nil
	}
	return s.runAutoCategorize(ctx, nil)
}

func (s *Service) runAutoCategorize(ctx context.Context, candidateKeys map[string]bool) (int, int, error) {
	s.catMu.Lock()
	defer s.catMu.Unlock()

	acctTypeBySlug := make(map[string]model.AccountType)
	for _, a := range s.store.Accounts() {
		acctTypeBySlug[a.Slug] = a.Type
	}
	catByID := make(map[string]model.Category)
	for _, c := range s.store.Categories() {
		catByID[c.ID] = c
	}

	engine := categorizer.New()
	projected := engine.Apply(s.store.AllRawTransactions(), s.store.Rules(), s.store.Overrides())

	type groupKey struct {
		merchantKey string
		bankSign    string // "" for credit_card (purchases + returns stay together), "inflow"/"outflow" for checking/savings
	}
	type agg struct {
		merchantKey string
		acctType    model.AccountType
		negCnt      int
		posCnt      int
		sample      string
	}
	var order []groupKey
	byKey := make(map[groupKey]*agg)
	bankSignsSeen := make(map[string]map[string]bool)

	for _, tx := range projected {
		if tx.CategoryID != "" || tx.MerchantKey == "" || model.IsCheckMerchant(tx.MerchantKey) || tx.AmountCents == 0 {
			continue
		}
		if candidateKeys != nil && !candidateKeys[tx.MerchantKey] {
			continue
		}
		atype := acctTypeBySlug[tx.AccountSlug]
		bSign := ""
		if atype == model.AccountChecking || atype == model.AccountSavings {
			if tx.AmountCents > 0 {
				bSign = "inflow"
			} else {
				bSign = "outflow"
			}
			if bankSignsSeen[tx.MerchantKey] == nil {
				bankSignsSeen[tx.MerchantKey] = make(map[string]bool)
			}
			bankSignsSeen[tx.MerchantKey][bSign] = true
		}
		gk := groupKey{merchantKey: tx.MerchantKey, bankSign: bSign}
		g, ok := byKey[gk]
		if !ok {
			g = &agg{
				merchantKey: tx.MerchantKey,
				acctType:    atype,
				sample:      truncateRunes(tx.Description, 80),
			}
			byKey[gk] = g
			order = append(order, gk)
		}
		if tx.AmountCents < 0 {
			g.negCnt++
		} else if tx.AmountCents > 0 {
			g.posCnt++
		}
	}
	if len(order) == 0 {
		return 0, 0, nil
	}

	unseen := make([]categorizer.MerchantInput, 0, len(order))
	for _, gk := range order {
		g := byKey[gk]
		dir := "outflow"
		if g.posCnt > 0 && g.negCnt == 0 {
			dir = "inflow"
		} else if g.posCnt > 0 && g.negCnt > 0 {
			dir = "mixed"
		}
		unseen = append(unseen, categorizer.MerchantInput{
			MerchantKey:       g.merchantKey,
			AccountType:       g.acctType,
			Direction:         dir,
			TxCount:           g.negCnt + g.posCnt,
			SampleDescription: g.sample,
		})
	}

	// Partition into batches of up to 25 where no batch repeats the same MerchantKey
	// (so same-agency bank inflows and outflows are classified independently without colliding).
	const batchSize = 25
	var batches [][]categorizer.MerchantInput
	for _, item := range unseen {
		placed := false
		for bIdx := range batches {
			if len(batches[bIdx]) >= batchSize {
				continue
			}
			dup := false
			for _, existing := range batches[bIdx] {
				if existing.MerchantKey == item.MerchantKey {
					dup = true
					break
				}
			}
			if !dup {
				batches[bIdx] = append(batches[bIdx], item)
				placed = true
				break
			}
		}
		if !placed {
			batches = append(batches, []categorizer.MerchantInput{item})
		}
	}

	log.Printf("llm auto-categorize: classifying %d unseen merchant group(s)...", len(unseen))
	added := 0
	for _, chunk := range batches {
		if ctx.Err() != nil {
			return len(unseen), added, ctx.Err()
		}
		inputByKey := make(map[string]categorizer.MerchantInput, len(chunk))
		for _, it := range chunk {
			inputByKey[it.MerchantKey] = it
		}
		sugs, err := s.classifier.ClassifyBatch(ctx, chunk, s.store.Categories())
		if err != nil {
			return len(unseen), added, err
		}
		for _, sug := range sugs {
			if sug.Confidence < 0.75 || sug.CategoryID == "" || sug.MerchantKey == "" {
				continue
			}
			in := inputByKey[sug.MerchantKey]
			cat := catByID[sug.CategoryID]
			ruleDir := ""
			if cat.Kind == model.KindIncome && in.Direction == "inflow" {
				ruleDir = "inflow"
			} else if sug.CategoryID == "taxes" && in.Direction == "outflow" {
				ruleDir = "outflow"
			} else if len(bankSignsSeen[sug.MerchantKey]) > 1 && cat.Kind != model.KindTransfer {
				ruleDir = in.Direction
			}
			if err := s.store.AddRule(model.Rule{
				Pattern:    sug.MerchantKey,
				CategoryID: sug.CategoryID,
				Direction:  ruleDir,
				Source:     "llm",
			}); err == nil {
				added++
			}
		}
	}
	return len(unseen), added, nil
}

func truncateRunes(s string, max int) string {
	r := []rune(strings.TrimSpace(s))
	if len(r) <= max {
		return string(r)
	}
	return string(r[:max])
}

func (s *Service) sendToNeedsReview(path, origName, hash, acctSlug, stmtMonth, reason string, recon *model.ReconciliationResult) (string, error) {
	finalPath := path
	if s.cfg.AutoFile {
		dst := uniquePath(filepath.Join(s.cfg.SyncDir, "NeedsReview", origName), hash)
		if err := moveFile(path, dst); err != nil {
			return "skipped", fmt.Errorf("move to NeedsReview: %w", err)
		}
		finalPath = dst
	}
	item := model.NeedsReviewItem{
		SHA256:         hash,
		Filename:       origName,
		ReviewPath:     finalPath,
		AccountSlug:    acctSlug,
		StatementMonth: stmtMonth,
		Reason:         reason,
		Reconciliation: recon,
		DetectedAt:     time.Now().UTC(),
	}
	rec := model.IngestRecord{
		SHA256:         hash,
		OriginalName:   origName,
		Status:         "needs_review",
		AccountSlug:    acctSlug,
		StatementMonth: stmtMonth,
		FinalPath:      finalPath,
		ProcessedAt:    time.Now().UTC(),
		Error:          reason,
	}
	if err := s.store.SaveNeedsReview(item, rec); err != nil {
		return "skipped", err
	}
	return "needs_review", nil
}

// DryRun parses a single PDF without writing state or moving files (used by `spendbox dry-run`).
func (s *Service) DryRun(ctx context.Context, pdfPath string) (*pdf.ParsedStatement, error) {
	return s.DryRunWithProfile(ctx, pdfPath, "")
}

// DryRunWithProfile parses a single PDF using either a forced profile (e.g. "llm")
// or the fingerprinted account's profile (with LLM auto-detection when configured).
func (s *Service) DryRunWithProfile(ctx context.Context, pdfPath string, forceProfile string) (*pdf.ParsedStatement, error) {
	layoutText, err := s.extractor.ExtractLayout(ctx, pdfPath)
	if err != nil {
		return nil, err
	}
	acct, matched := pdf.Fingerprint(s.store.Accounts(), layoutText)

	if forceProfile != "" {
		profile, ok := s.registry.Get(forceProfile)
		if !ok {
			return nil, fmt.Errorf("parser profile %q not registered", forceProfile)
		}
		if !matched && forceProfile != "llm" {
			return nil, fmt.Errorf("no matching account in config/accounts.yaml")
		}
		return pdf.ParseWithContext(ctx, profile, acct, layoutText)
	}

	if !matched {
		if llmProf, ok := s.registry.Get("llm"); ok && s.cfg.LLM.Enabled() {
			return pdf.ParseWithContext(ctx, llmProf, model.Account{}, layoutText)
		}
		return nil, fmt.Errorf("no matching account in config/accounts.yaml")
	}
	parsed, _, err := s.parseWithWaterfall(ctx, acct, layoutText)
	return parsed, err
}

// LearnParserFromPDF extracts layout text from pdfPath, parses it via the local LLM,
// and synthesizes + penny-verifies a reusable declarative ParserConfig.
func (s *Service) LearnParserFromPDF(ctx context.Context, pdfPath string, save bool) (config.ParserConfig, *pdf.ParsedStatement, error) {
	layoutText, err := s.extractor.ExtractLayout(ctx, pdfPath)
	if err != nil {
		return config.ParserConfig{}, nil, err
	}
	acct, matched := pdf.Fingerprint(s.store.Accounts(), layoutText)
	llmProf, ok := s.registry.Get("llm")
	if !ok {
		return config.ParserConfig{}, nil, fmt.Errorf("local LLM is not configured (set llm.base_url and llm.model or -llm-url / -llm-model)")
	}
	var parsed *pdf.ParsedStatement
	if !matched {
		parsed, err = pdf.ParseWithContext(ctx, llmProf, model.Account{}, layoutText)
		if err != nil {
			return config.ParserConfig{}, nil, err
		}
		acct = parsed.Account
		if save {
			if regAcct, regErr := s.resolveOrRegisterAccount(parsed.Account, layoutText); regErr == nil {
				acct = regAcct
				rebindStatementAccount(parsed, acct)
			} else {
				return config.ParserConfig{}, parsed, regErr
			}
		}
	} else {
		parsed, err = pdf.ParseWithContext(ctx, llmProf, acct, layoutText)
		if err != nil {
			return config.ParserConfig{}, nil, err
		}
	}
	if !parsed.Reconciliation.Passed {
		return config.ParserConfig{}, parsed, fmt.Errorf("initial LLM parse failed penny reconciliation: %s", parsed.Reconciliation.Message)
	}
	pc, err := s.LearnParserProfile(ctx, acct, layoutText, parsed, save)
	return pc, parsed, err
}

func isIgnoredTempFile(name string) bool {
	if strings.HasPrefix(name, ".") || strings.HasPrefix(name, "~") {
		return true
	}
	lower := strings.ToLower(name)
	for _, suf := range []string{".tmp", ".part", ".partial", ".swp", ".crdownload"} {
		if strings.HasSuffix(lower, suf) {
			return true
		}
	}
	return false
}

// uniquePath returns dst, or a variant with a hash prefix / counter suffix that does not exist yet.
func uniquePath(dst, hash string) string {
	if _, err := os.Lstat(dst); os.IsNotExist(err) {
		return dst
	}
	ext := filepath.Ext(dst)
	base := strings.TrimSuffix(dst, ext)
	tag := hash
	if len(tag) > 8 {
		tag = tag[:8]
	}
	cand := fmt.Sprintf("%s_%s%s", base, tag, ext)
	for i := 2; ; i++ {
		if _, err := os.Lstat(cand); os.IsNotExist(err) {
			return cand
		}
		cand = fmt.Sprintf("%s_%s_%d%s", base, tag, i, ext)
	}
}

// shortHash returns a log-safe file identifier (never log filenames, which can reveal account types).
func shortHash(hash string) string {
	if len(hash) > 12 {
		return hash[:12]
	}
	return hash
}

func fileSHA256(path string) (string, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func copyFile(src, dst string) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return err
	}
	in, err := os.OpenFile(src, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return err
	}
	defer in.Close()
	if info, err := in.Stat(); err != nil {
		return err
	} else if !info.Mode().IsRegular() {
		return fmt.Errorf("refusing to copy non-regular file")
	}
	out, err := os.CreateTemp(filepath.Dir(dst), ".tmp-copy-*")
	if err != nil {
		return err
	}
	tmp := out.Name()
	if err := out.Chmod(0o600); err != nil {
		out.Close()
		os.Remove(tmp)
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		os.Remove(tmp)
		return err
	}
	if err := out.Sync(); err != nil {
		out.Close()
		os.Remove(tmp)
		return err
	}
	if err := out.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, dst)
}

func moveFile(src, dst string) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return err
	}
	if err := os.Rename(src, dst); err == nil {
		return nil
	}
	if err := copyFile(src, dst); err != nil {
		return err
	}
	return os.Remove(src)
}
