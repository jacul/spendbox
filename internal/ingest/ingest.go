package ingest

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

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
	mu        sync.Mutex
	cfg       *config.Config
	store     *store.Store
	extractor *pdf.Extractor
	registry  *pdf.Registry
}

// New creates an ingestion Service and ensures SyncDir/{Inbox,NeedsReview,Archive} exist.
func New(cfg *config.Config, st *store.Store, reg *pdf.Registry) (*Service, error) {
	for _, sub := range []string{"Inbox", "NeedsReview", "Archive"} {
		if err := os.MkdirAll(filepath.Join(cfg.SyncDir, sub), 0o755); err != nil {
			return nil, fmt.Errorf("mkdir sync/%s: %w", sub, err)
		}
	}
	return &Service{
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
	s.mu.Lock()
	defer s.mu.Unlock()

	var sum ScanSummary
	lockPath := filepath.Join(s.store.DataDir(), "state", "sync.lock")
	lockFile, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o644)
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
	_ = filepath.WalkDir(inboxDir, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			sum.Errors = append(sum.Errors, err.Error())
			return nil
		}
		if d.IsDir() {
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
			st, pErr := s.sendToNeedsReview(path, name, fmt.Sprintf("oversize-%d", info.Size()), "", "",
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
		status, procErr := s.processFile(ctx, path, name)
		switch status {
		case "ingested":
			sum.Ingested++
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

func (s *Service) processFile(ctx context.Context, path string, origName string) (string, error) {
	hash, err := fileSHA256(path)
	if err != nil {
		return "skipped", err
	}
	if rec, exists := s.store.IsIngested(hash); exists {
		// Already processed previously. If auto-filing is on and file is still sitting in Inbox, move to final destination.
		if s.cfg.AutoFile && rec.Status == "ingested" && rec.FinalPath != "" && rec.FinalPath != path {
			_ = moveFile(path, rec.FinalPath)
		}
		return "skipped", nil
	}

	// Copy raw PDF into immutable local archive BEFORE moving anything in SyncDir.
	rawBackup := filepath.Join(s.store.DataDir(), "raw", hash+".pdf")
	if err := copyFile(path, rawBackup); err != nil {
		return "skipped", fmt.Errorf("backup raw pdf: %w", err)
	}

	layoutText, err := s.extractor.ExtractLayout(ctx, rawBackup)
	if err != nil {
		return s.sendToNeedsReview(path, origName, hash, "", "", fmt.Sprintf("pdftotext failed: %v", err), nil)
	}

	acct, ok := pdf.Fingerprint(s.store.Accounts(), layoutText)
	if !ok {
		return s.sendToNeedsReview(path, origName, hash, "", "", "unrecognized bank/account (no match in config/accounts.yaml)", nil)
	}

	profile, ok := s.registry.Get(acct.ParserProfile)
	if !ok {
		return s.sendToNeedsReview(path, origName, hash, acct.Slug, "", fmt.Sprintf("parser profile %q not registered", acct.ParserProfile), nil)
	}

	parsed, err := profile.Parse(acct, layoutText)
	if err != nil {
		return s.sendToNeedsReview(path, origName, hash, acct.Slug, "", fmt.Sprintf("parse failed: %v", err), nil)
	}

	// Penny-exact reconciliation gate.
	if !parsed.Reconciliation.Passed {
		return s.sendToNeedsReview(path, origName, hash, acct.Slug, parsed.StatementMonth,
			"reconciliation failed: "+parsed.Reconciliation.Message, &parsed.Reconciliation)
	}

	year := parsed.StatementMonth[:4]
	finalName := fmt.Sprintf("%s_%s.pdf", parsed.StatementMonth, acct.Slug)
	finalPath := path
	if s.cfg.AutoFile {
		dst := filepath.Join(s.cfg.SyncDir, "Archive", acct.Slug, year, finalName)
		if err := moveFile(path, dst); err != nil {
			return "skipped", fmt.Errorf("archive move: %w", err)
		}
		finalPath = dst
	}

	st := &model.Statement{
		ID:             fmt.Sprintf("%s_%s", acct.Slug, parsed.StatementMonth),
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
		return "skipped", err
	}
	return "ingested", nil
}

func (s *Service) sendToNeedsReview(path, origName, hash, acctSlug, stmtMonth, reason string, recon *model.ReconciliationResult) (string, error) {
	finalPath := path
	if s.cfg.AutoFile {
		dst := filepath.Join(s.cfg.SyncDir, "NeedsReview", origName)
		if _, err := os.Stat(dst); err == nil {
			ext := filepath.Ext(origName)
			base := strings.TrimSuffix(origName, ext)
			dst = filepath.Join(s.cfg.SyncDir, "NeedsReview", fmt.Sprintf("%s_%s%s", base, hash[:8], ext))
		}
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
	layoutText, err := s.extractor.ExtractLayout(ctx, pdfPath)
	if err != nil {
		return nil, err
	}
	acct, ok := pdf.Fingerprint(s.store.Accounts(), layoutText)
	if !ok {
		return nil, fmt.Errorf("no matching account in config/accounts.yaml")
	}
	profile, ok := s.registry.Get(acct.ParserProfile)
	if !ok {
		return nil, fmt.Errorf("parser profile %q not registered", acct.ParserProfile)
	}
	return profile.Parse(acct, layoutText)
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

func fileSHA256(path string) (string, error) {
	f, err := os.Open(path)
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
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	tmp := dst + ".tmp"
	out, err := os.Create(tmp)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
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
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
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
