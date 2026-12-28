package store

import (
	"archive/tar"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"spendbox/internal/config"
	"spendbox/internal/model"
)

// Store manages all plain-file state under DataDir with atomic writes and thread safety.
type Store struct {
	mu         sync.RWMutex
	dataDir    string
	maxBackups int

	accounts    []model.Account
	categories  []model.Category
	rules       []model.Rule
	parsers     []config.ParserConfig
	statements  map[string]*model.Statement // key: statement.ID
	overrides   map[string]model.Override   // key: transaction.ID
	ingested    map[string]model.IngestRecord
	needsReview map[string]model.NeedsReviewItem
}

// Open initializes directory layout and loads all plain-file configs and state into memory.
func Open(dataDir string, maxBackups int) (*Store, error) {
	if maxBackups <= 0 {
		maxBackups = 10
	}
	dirs := []string{
		filepath.Join(dataDir, "config"),
		filepath.Join(dataDir, "parsed"),
		filepath.Join(dataDir, "state"),
		filepath.Join(dataDir, "raw"),
		filepath.Join(dataDir, "backups"),
	}
	for _, d := range dirs {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return nil, fmt.Errorf("mkdir %s: %w", d, err)
		}
	}
	if err := config.EnsureConfigFiles(dataDir); err != nil {
		return nil, err
	}

	s := &Store{
		dataDir:     dataDir,
		maxBackups:  maxBackups,
		statements:  make(map[string]*model.Statement),
		overrides:   make(map[string]model.Override),
		ingested:    make(map[string]model.IngestRecord),
		needsReview: make(map[string]model.NeedsReviewItem),
	}
	if err := s.Reload(); err != nil {
		return nil, err
	}
	return s, nil
}

// DataDir returns the root data directory.
func (s *Store) DataDir() string { return s.dataDir }

// Reload reads all YAML configs, parsed statements, and JSON state files from disk.
func (s *Store) Reload() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	var accounts []model.Account
	if err := config.LoadYAML(filepath.Join(s.dataDir, "config", "accounts.yaml"), &accounts); err != nil {
		return fmt.Errorf("load accounts.yaml: %w", err)
	}
	var categories []model.Category
	if err := config.LoadYAML(filepath.Join(s.dataDir, "config", "categories.yaml"), &categories); err != nil {
		return fmt.Errorf("load categories.yaml: %w", err)
	}
	var rules []model.Rule
	if err := config.LoadYAML(filepath.Join(s.dataDir, "config", "rules.yaml"), &rules); err != nil {
		return fmt.Errorf("load rules.yaml: %w", err)
	}

	var parsers []config.ParserConfig
	parsersPath := filepath.Join(s.dataDir, "config", "parsers.yaml")
	if err := config.LoadYAML(parsersPath, &parsers); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("load parsers.yaml: %w", err)
	}

	s.accounts = accounts
	s.categories = categories
	s.rules = rules
	s.parsers = parsers

	s.overrides = make(map[string]model.Override)
	if err := loadJSONOptional(filepath.Join(s.dataDir, "state", "overrides.json"), &s.overrides); err != nil {
		return fmt.Errorf("load overrides.json: %w", err)
	}
	s.ingested = make(map[string]model.IngestRecord)
	if err := loadJSONOptional(filepath.Join(s.dataDir, "state", "ingested.json"), &s.ingested); err != nil {
		return fmt.Errorf("load ingested.json: %w", err)
	}
	s.needsReview = make(map[string]model.NeedsReviewItem)
	if err := loadJSONOptional(filepath.Join(s.dataDir, "state", "needs_review.json"), &s.needsReview); err != nil {
		return fmt.Errorf("load needs_review.json: %w", err)
	}

	// Walk parsed/<account>/<YYYY-MM>.json
	s.statements = make(map[string]*model.Statement)
	parsedRoot := filepath.Join(s.dataDir, "parsed")
	err := filepath.WalkDir(parsedRoot, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || !strings.HasSuffix(d.Name(), ".json") {
			return nil
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		var st model.Statement
		if err := json.Unmarshal(raw, &st); err != nil {
			return fmt.Errorf("parse %s: %w", path, err)
		}
		for i := range st.Transactions {
			if strings.TrimSpace(st.Transactions[i].Description) != "" {
				st.Transactions[i].MerchantKey = model.NormalizeMerchant(st.Transactions[i].Description)
			}
		}
		s.statements[st.ID] = &st
		return nil
	})
	return err
}

func loadJSONOptional(path string, dst any) error {
	raw, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if len(strings.TrimSpace(string(raw))) == 0 {
		return nil
	}
	return json.Unmarshal(raw, dst)
}

func saveJSON(path string, v any) error {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	return config.WriteFileAtomic(path, data, 0o600)
}

// Accounts returns a copy of configured accounts.
func (s *Store) Accounts() []model.Account {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]model.Account, len(s.accounts))
	copy(out, s.accounts)
	return out
}

// SaveAccounts replaces accounts.yaml atomically.
func (s *Store) SaveAccounts(accounts []model.Account) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := config.SaveYAML(filepath.Join(s.dataDir, "config", "accounts.yaml"), accounts); err != nil {
		return err
	}
	s.accounts = append([]model.Account(nil), accounts...)
	return nil
}

// SetAccountParserProfile atomically binds an existing account to a parser profile name.
func (s *Store) SetAccountParserProfile(slug, profileName string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	next := append([]model.Account(nil), s.accounts...)
	found := false
	for i := range next {
		if next[i].Slug == slug {
			if next[i].ParserProfile == profileName {
				return nil
			}
			next[i].ParserProfile = profileName
			found = true
			break
		}
	}
	if !found {
		return fmt.Errorf("account %q not found", slug)
	}
	if err := config.SaveYAML(filepath.Join(s.dataDir, "config", "accounts.yaml"), next); err != nil {
		return err
	}
	s.accounts = next
	return nil
}

// Parsers returns a copy of locally learned declarative parser profiles (config/parsers.yaml).
func (s *Store) Parsers() []config.ParserConfig {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]config.ParserConfig, len(s.parsers))
	copy(out, s.parsers)
	return out
}

// SaveParser upserts a verified declarative parser profile into config/parsers.yaml atomically.
func (s *Store) SaveParser(pc config.ParserConfig) error {
	pc.Name = strings.TrimSpace(pc.Name)
	if pc.Name == "" {
		return fmt.Errorf("parser profile name is required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	next := append([]config.ParserConfig(nil), s.parsers...)
	updated := false
	for i := range next {
		if next[i].Name == pc.Name {
			next[i] = pc
			updated = true
			break
		}
	}
	if !updated {
		next = append(next, pc)
	}
	if err := config.SaveYAML(filepath.Join(s.dataDir, "config", "parsers.yaml"), next); err != nil {
		return err
	}
	s.parsers = next
	return nil
}

// Categories returns a copy of configured categories.
func (s *Store) Categories() []model.Category {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]model.Category, len(s.categories))
	copy(out, s.categories)
	return out
}

// ErrCategoryExists is returned when adding a category whose ID or Name collides with an existing one.
var ErrCategoryExists = errors.New("category already exists")

var (
	hexColorRe    = regexp.MustCompile(`^#[0-9a-fA-F]{6}$`)
	catSlugPartRe = regexp.MustCompile(`[^a-z0-9]+`)
	catPalette    = []string{
		"#3b82f6", "#a855f7", "#14b8a6", "#f43f5e", "#eab308", "#06b6d4",
		"#ec4899", "#84cc16", "#f97316", "#6366f1", "#10b981", "#64748b",
	}
	reservedCategoryIDs = map[string]bool{
		"all":           true,
		"uncategorized": true,
		"__new__":       true,
		"none":          true,
	}
)

// AddCategory validates, assigns a clean slug ID, and appends a new category to config/categories.yaml.
func (s *Store) AddCategory(cat model.Category) (model.Category, error) {
	name := strings.Join(strings.Fields(cat.Name), " ")
	if name == "" || utf8.RuneCountInString(name) > 60 {
		return model.Category{}, fmt.Errorf("category name must be 1–60 characters")
	}
	for _, r := range name {
		if unicode.IsControl(r) {
			return model.Category{}, fmt.Errorf("category name must not contain control characters")
		}
	}

	kind := cat.Kind
	if kind == "" {
		kind = model.KindExpense
	}
	switch kind {
	case model.KindExpense, model.KindIncome, model.KindTransfer:
	default:
		return model.Category{}, fmt.Errorf("invalid category kind %q", kind)
	}

	rawID := strings.TrimSpace(cat.ID)
	if rawID == "" {
		rawID = name
	}
	slug := strings.Trim(catSlugPartRe.ReplaceAllString(strings.ToLower(rawID), "-"), "-")
	if len(slug) > 40 {
		slug = strings.Trim(slug[:40], "-")
	}
	if slug == "" {
		sum := sha256.Sum256([]byte(strings.ToLower(name)))
		slug = "cat-" + hex.EncodeToString(sum[:4])
	}
	if reservedCategoryIDs[slug] {
		return model.Category{}, fmt.Errorf("category name %q uses a reserved identifier", name)
	}

	color := strings.TrimSpace(cat.Color)
	if color != "" {
		if !hexColorRe.MatchString(color) {
			return model.Category{}, fmt.Errorf("invalid color %q (expected #RRGGBB)", color)
		}
		color = strings.ToLower(color)
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	for _, existing := range s.categories {
		if strings.EqualFold(existing.ID, slug) || strings.EqualFold(existing.Name, name) {
			return model.Category{}, ErrCategoryExists
		}
	}
	if color == "" {
		used := make(map[string]bool, len(s.categories))
		for _, existing := range s.categories {
			used[strings.ToLower(existing.Color)] = true
		}
		for _, candidate := range catPalette {
			if !used[candidate] {
				color = candidate
				break
			}
		}
		if color == "" {
			color = catPalette[len(s.categories)%len(catPalette)]
		}
	}

	created := model.Category{
		ID:    slug,
		Name:  name,
		Kind:  kind,
		Color: color,
	}
	next := append(append([]model.Category(nil), s.categories...), created)
	if err := config.SaveYAML(filepath.Join(s.dataDir, "config", "categories.yaml"), next); err != nil {
		return model.Category{}, err
	}
	s.categories = next
	return created, nil
}

// Rules returns a copy of configured merchant rules.
func (s *Store) Rules() []model.Rule {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]model.Rule, len(s.rules))
	copy(out, s.rules)
	return out
}

// ErrBroadRulePattern is returned when a rule pattern is dangerously broad (e.g. bare "CHECK").
var ErrBroadRulePattern = errors.New(`rule pattern "CHECK" is too broad (matches CHECKING and all paper checks); label checks individually or specify CHECK #<number>`)

// ErrInvalidRulePattern is returned when the expression after "re:" is empty or does not compile.
var ErrInvalidRulePattern = errors.New(`the expression after "re:" is not a valid regular expression`)

// Undo restores the state from before one label or rule write.
type Undo func() error

func noUndo() error { return nil }

// AddRule appends or updates a merchant rule in config/rules.yaml.
// LLM-suggested rules (Source "llm") never modify an existing rule a human created or edited,
// and never create rules for paper checks.
func (s *Store) AddRule(rule model.Rule) error {
	_, err := s.SaveRule(rule)
	return err
}

// SaveRule does the same as AddRule and also returns the Undo for the write.
func (s *Store) SaveRule(rule model.Rule) (Undo, error) {
	pat := strings.TrimSpace(rule.Pattern)
	if pat == "" {
		return nil, fmt.Errorf("rule pattern is required")
	}
	if rule.Source == "llm" && model.IsCheckMerchant(pat) {
		return noUndo, nil
	}
	if strings.EqualFold(pat, "CHECK") {
		return nil, ErrBroadRulePattern
	}
	if expr, ok := strings.CutPrefix(pat, "re:"); ok {
		if _, err := regexp.Compile(expr); err != nil || strings.TrimSpace(expr) == "" {
			return nil, ErrInvalidRulePattern
		}
	}
	dir := strings.ToLower(strings.TrimSpace(rule.Direction))
	switch dir {
	case "", "inflow", "outflow":
	default:
		return nil, fmt.Errorf("invalid rule direction %q", rule.Direction)
	}
	rule.Pattern = pat
	rule.Direction = dir

	s.mu.Lock()
	defer s.mu.Unlock()
	if rule.CreatedAt.IsZero() {
		rule.CreatedAt = time.Now().UTC()
	}
	next := append([]model.Rule(nil), s.rules...)
	idx := indexSameRule(next, rule)
	var before *model.Rule
	if idx >= 0 {
		if rule.Source == "llm" && next[idx].Source != "llm" {
			return noUndo, nil
		}
		prev := next[idx]
		before = &prev
		next[idx].CategoryID = rule.CategoryID
		next[idx].Source = rule.Source
		next[idx].CreatedAt = rule.CreatedAt
	} else {
		if rule.ID == "" || s.ruleIDExistsLocked(rule.ID) {
			rule.ID = fmt.Sprintf("rule-%d", time.Now().UTC().UnixNano())
		}
		next = append(next, rule)
	}
	if err := s.saveRulesLocked(next); err != nil {
		return nil, err
	}

	return func() error {
		s.mu.Lock()
		defer s.mu.Unlock()
		cur := append([]model.Rule(nil), s.rules...)
		i := indexSameRule(cur, rule)
		switch {
		case i < 0:
			return nil // The rule is already gone.
		case before == nil:
			cur = append(cur[:i], cur[i+1:]...)
		default:
			cur[i] = *before
		}
		return s.saveRulesLocked(cur)
	}, nil
}

// indexSameRule finds the rule that has the same pattern, account, and direction (-1 = none).
func indexSameRule(rules []model.Rule, r model.Rule) int {
	for i := range rules {
		if strings.EqualFold(rules[i].Pattern, r.Pattern) && rules[i].Account == r.Account && rules[i].Direction == r.Direction {
			return i
		}
	}
	return -1
}

func (s *Store) saveRulesLocked(next []model.Rule) error {
	if err := config.SaveYAML(filepath.Join(s.dataDir, "config", "rules.yaml"), next); err != nil {
		return err
	}
	s.rules = next
	return nil
}

// ClearLLMRules removes all auto-generated rules (Source == "llm") while preserving user and default rules.
func (s *Store) ClearLLMRules() (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	kept := make([]model.Rule, 0, len(s.rules))
	removed := 0
	for _, r := range s.rules {
		if r.Source == "llm" {
			removed++
			continue
		}
		kept = append(kept, r)
	}
	if err := config.SaveYAML(filepath.Join(s.dataDir, "config", "rules.yaml"), kept); err != nil {
		return 0, err
	}
	s.rules = kept
	return removed, nil
}

func (s *Store) ruleIDExistsLocked(id string) bool {
	for _, r := range s.rules {
		if r.ID == id {
			return true
		}
	}
	return false
}

// DeleteRule removes a rule by ID. Undo puts the rule back at its earlier position,
// because the first matching rule wins.
func (s *Store) DeleteRule(id string) (Undo, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	type removedRule struct {
		index int
		rule  model.Rule
	}
	var removed []removedRule
	next := make([]model.Rule, 0, len(s.rules))
	for i, r := range s.rules {
		if r.ID == id {
			removed = append(removed, removedRule{i, r})
			continue
		}
		next = append(next, r)
	}
	if len(removed) == 0 {
		return noUndo, nil
	}
	if err := s.saveRulesLocked(next); err != nil {
		return nil, err
	}

	return func() error {
		s.mu.Lock()
		defer s.mu.Unlock()
		cur := append([]model.Rule(nil), s.rules...)
		for _, rm := range removed {
			if indexSameRule(cur, rm.rule) >= 0 {
				continue // The user made the same rule again after the delete.
			}
			i := min(rm.index, len(cur))
			cur = append(cur[:i], append([]model.Rule{rm.rule}, cur[i:]...)...)
		}
		return s.saveRulesLocked(cur)
	}, nil
}

// Overrides returns a copy of manual transaction overrides.
func (s *Store) Overrides() map[string]model.Override {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make(map[string]model.Override, len(s.overrides))
	for k, v := range s.overrides {
		out[k] = v
	}
	return out
}

// SetOverrides persists the same manual category and note for one or more transactions.
func (s *Store) SetOverrides(txIDs []string, categoryID, note string) (Undo, error) {
	now := time.Now().UTC()
	return s.changeOverrides(txIDs, func(m map[string]model.Override, id string) {
		m[id] = model.Override{TransactionID: id, CategoryID: categoryID, Note: note, UpdatedAt: now}
	})
}

// ClearOverride removes a manual label, so that rules and transfer pairing decide the category again.
func (s *Store) ClearOverride(txID string) (Undo, error) {
	return s.changeOverrides([]string{txID}, func(m map[string]model.Override, id string) {
		delete(m, id)
	})
}

func (s *Store) changeOverrides(txIDs []string, change func(map[string]model.Override, string)) (Undo, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	before := make(map[string]model.Override, len(txIDs))
	next := maps.Clone(s.overrides)
	for _, id := range txIDs {
		if ov, ok := s.overrides[id]; ok {
			before[id] = ov
		}
		change(next, id)
	}
	if err := s.saveOverridesLocked(next); err != nil {
		return nil, err
	}

	return func() error {
		s.mu.Lock()
		defer s.mu.Unlock()
		cur := maps.Clone(s.overrides)
		for _, id := range txIDs {
			if ov, ok := before[id]; ok {
				cur[id] = ov
			} else {
				delete(cur, id)
			}
		}
		return s.saveOverridesLocked(cur)
	}, nil
}

func (s *Store) saveOverridesLocked(next map[string]model.Override) error {
	if err := saveJSON(filepath.Join(s.dataDir, "state", "overrides.json"), next); err != nil {
		return err
	}
	s.overrides = next
	return nil
}

// IsIngested checks whether a file content hash has already been processed.
func (s *Store) IsIngested(sha256Hex string) (model.IngestRecord, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	rec, ok := s.ingested[sha256Hex]
	return rec, ok
}

// ErrStatementConflict is returned when a different PDF already produced a statement with the same ID
// (same account + statement month). Callers should route the new PDF to NeedsReview instead of overwriting.
var ErrStatementConflict = errors.New("a different statement with the same account and month is already ingested")

// StatementConflict reports whether saving statement id from sourceSHA256 would overwrite a different statement.
func (s *Store) StatementConflict(id, sourceSHA256 string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	prev, ok := s.statements[id]
	return ok && prev.SourceSHA256 != sourceSHA256
}

// SaveStatement persists a parsed statement and its ingestion record.
func (s *Store) SaveStatement(st *model.Statement, rec model.IngestRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if prev, ok := s.statements[st.ID]; ok && prev.SourceSHA256 != st.SourceSHA256 {
		return fmt.Errorf("%w: %s", ErrStatementConflict, st.ID)
	}
	outPath := filepath.Join(s.dataDir, "parsed", st.AccountSlug, st.StatementMonth+".json")
	if err := saveJSON(outPath, st); err != nil {
		return err
	}
	s.statements[st.ID] = st
	s.ingested[rec.SHA256] = rec
	delete(s.needsReview, rec.SHA256)
	if err := saveJSON(filepath.Join(s.dataDir, "state", "ingested.json"), s.ingested); err != nil {
		return err
	}
	return saveJSON(filepath.Join(s.dataDir, "state", "needs_review.json"), s.needsReview)
}

// SaveNeedsReview records a failed/unrecognized PDF for human review.
func (s *Store) SaveNeedsReview(item model.NeedsReviewItem, rec model.IngestRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.needsReview[item.SHA256] = item
	s.ingested[rec.SHA256] = rec
	if err := saveJSON(filepath.Join(s.dataDir, "state", "ingested.json"), s.ingested); err != nil {
		return err
	}
	return saveJSON(filepath.Join(s.dataDir, "state", "needs_review.json"), s.needsReview)
}

// DismissNeedsReview removes a NeedsReview entry and forgets its hash so a re-dropped file can be re-ingested.
func (s *Store) DismissNeedsReview(sha256Hex string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.needsReview, sha256Hex)
	if rec, ok := s.ingested[sha256Hex]; ok && rec.Status == "needs_review" {
		delete(s.ingested, sha256Hex)
	}
	if err := saveJSON(filepath.Join(s.dataDir, "state", "ingested.json"), s.ingested); err != nil {
		return err
	}
	return saveJSON(filepath.Join(s.dataDir, "state", "needs_review.json"), s.needsReview)
}

// NeedsReview returns all pending review items sorted newest first.
func (s *Store) NeedsReview() []model.NeedsReviewItem {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]model.NeedsReviewItem, 0, len(s.needsReview))
	for _, it := range s.needsReview {
		out = append(out, it)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].DetectedAt.After(out[j].DetectedAt) })
	return out
}

// Statements returns all parsed statements sorted by closing date descending.
func (s *Store) Statements() []*model.Statement {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]*model.Statement, 0, len(s.statements))
	for _, st := range s.statements {
		cp := *st
		cp.Transactions = append([]model.Transaction(nil), st.Transactions...)
		out = append(out, &cp)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].ClosingDate != out[j].ClosingDate {
			return out[i].ClosingDate > out[j].ClosingDate
		}
		return out[i].AccountSlug < out[j].AccountSlug
	})
	return out
}

// AllRawTransactions returns all parsed transactions across all statements before rule/override projection.
func (s *Store) AllRawTransactions() []model.Transaction {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var out []model.Transaction
	for _, st := range s.statements {
		out = append(out, st.Transactions...)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Date != out[j].Date {
			return out[i].Date > out[j].Date
		}
		return out[i].ID < out[j].ID
	})
	return out
}

// CreateBackup creates a rolling .tar.gz backup of config/, parsed/, and state/ under backups/.
func (s *Store) CreateBackup(reason string) (string, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	ts := time.Now().UTC().Format("20060102-150405")
	safeReason := strings.Map(func(r rune) rune {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' {
			return r
		}
		return '-'
	}, strings.ToLower(reason))
	if safeReason == "" {
		safeReason = "snapshot"
	}
	backupDir := filepath.Join(s.dataDir, "backups")
	if err := os.MkdirAll(backupDir, 0o700); err != nil {
		return "", err
	}
	dst := filepath.Join(backupDir, fmt.Sprintf("spendbox-%s-%s.tar.gz", ts, safeReason))
	// Random name + O_EXCL (via CreateTemp): never follows or reuses a pre-planted path.
	f, err := os.CreateTemp(backupDir, ".tmp-backup-*")
	if err != nil {
		return "", err
	}
	tmp := f.Name()
	if err := f.Chmod(0o600); err != nil {
		f.Close()
		os.Remove(tmp)
		return "", err
	}
	gw := gzip.NewWriter(f)
	tw := tar.NewWriter(gw)

	for _, sub := range []string{"config", "parsed", "state"} {
		root := filepath.Join(s.dataDir, sub)
		err = filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			// Security: refuse symlinks and non-regular files outright.
			if d.Type()&fs.ModeSymlink != 0 {
				return fmt.Errorf("refusing to archive symlink %s", path)
			}
			if d.IsDir() {
				return nil
			}
			rel, err := filepath.Rel(s.dataDir, path)
			if err != nil {
				return err
			}
			// Never archive active browser auth session tokens in backups.
			if rel == filepath.Join("state", "sessions.json") {
				return nil
			}
			// Open without following symlinks, then fstat the opened fd (no Lstat->Open race).
			in, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
			if err != nil {
				return err
			}
			defer in.Close()
			info, err := in.Stat()
			if err != nil {
				return err
			}
			if !info.Mode().IsRegular() {
				return fmt.Errorf("refusing to archive non-regular file %s", path)
			}
			hdr, err := tar.FileInfoHeader(info, "")
			if err != nil {
				return err
			}
			hdr.Name = rel
			if err := tw.WriteHeader(hdr); err != nil {
				return err
			}
			_, err = io.Copy(tw, io.LimitReader(in, info.Size()))
			return err
		})
		if err != nil {
			tw.Close()
			gw.Close()
			f.Close()
			os.Remove(tmp)
			return "", err
		}
	}
	if err := tw.Close(); err != nil {
		gw.Close()
		f.Close()
		os.Remove(tmp)
		return "", err
	}
	if err := gw.Close(); err != nil {
		f.Close()
		os.Remove(tmp)
		return "", err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		os.Remove(tmp)
		return "", err
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return "", err
	}
	if err := os.Rename(tmp, dst); err != nil {
		os.Remove(tmp)
		return "", err
	}
	// Backups are always created as the DataDir owner (the root updater delegates via
	// `spendbox internal-update-op backup`), so no chown is needed here.
	s.pruneBackups(backupDir)
	return dst, nil
}

// SyncStatus represents the latest outcome of the external sync service (spendbox-sync.service).
type SyncStatus struct {
	State     string    `json:"state"` // "", "ok", "warning", "failed"
	Message   string    `json:"message,omitempty"`
	UpdatedAt time.Time `json:"updated_at,omitempty"`
}

// ReadSyncStatus loads state/sync-status.json written by spendbox-sync.service (optional).
func (s *Store) ReadSyncStatus() SyncStatus {
	var st SyncStatus
	_ = loadJSONOptional(filepath.Join(s.dataDir, "state", "sync-status.json"), &st)
	return st
}

func (s *Store) pruneBackups(backupDir string) {
	entries, err := os.ReadDir(backupDir)
	if err != nil {
		return
	}
	var names []string
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".tar.gz") {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)
	for len(names) > s.maxBackups {
		_ = os.Remove(filepath.Join(backupDir, names[0]))
		names = names[1:]
	}
}
