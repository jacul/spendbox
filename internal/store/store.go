package store

import (
	"archive/tar"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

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
		if err := os.MkdirAll(d, 0o755); err != nil {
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

	s.accounts = accounts
	s.categories = categories
	s.rules = rules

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
	return config.WriteFileAtomic(path, data, 0o644)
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

// Categories returns a copy of configured categories.
func (s *Store) Categories() []model.Category {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]model.Category, len(s.categories))
	copy(out, s.categories)
	return out
}

// Rules returns a copy of configured merchant rules.
func (s *Store) Rules() []model.Rule {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]model.Rule, len(s.rules))
	copy(out, s.rules)
	return out
}

// AddRule appends or updates a merchant rule in config/rules.yaml.
func (s *Store) AddRule(rule model.Rule) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if rule.ID == "" {
		rule.ID = fmt.Sprintf("rule-%d", time.Now().UTC().UnixNano())
	}
	if rule.CreatedAt.IsZero() {
		rule.CreatedAt = time.Now().UTC()
	}
	updated := false
	for i := range s.rules {
		if strings.EqualFold(s.rules[i].Pattern, rule.Pattern) && s.rules[i].Account == rule.Account {
			s.rules[i].CategoryID = rule.CategoryID
			s.rules[i].Source = rule.Source
			s.rules[i].CreatedAt = rule.CreatedAt
			updated = true
			break
		}
	}
	if !updated {
		s.rules = append(s.rules, rule)
	}
	return config.SaveYAML(filepath.Join(s.dataDir, "config", "rules.yaml"), s.rules)
}

// DeleteRule removes a rule by ID.
func (s *Store) DeleteRule(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]model.Rule, 0, len(s.rules))
	for _, r := range s.rules {
		if r.ID != id {
			out = append(out, r)
		}
	}
	s.rules = out
	return config.SaveYAML(filepath.Join(s.dataDir, "config", "rules.yaml"), s.rules)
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

// SetOverride persists a manual per-transaction category/note override.
func (s *Store) SetOverride(ov model.Override) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	ov.UpdatedAt = time.Now().UTC()
	s.overrides[ov.TransactionID] = ov
	return saveJSON(filepath.Join(s.dataDir, "state", "overrides.json"), s.overrides)
}

// IsIngested checks whether a file content hash has already been processed.
func (s *Store) IsIngested(sha256Hex string) (model.IngestRecord, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	rec, ok := s.ingested[sha256Hex]
	return rec, ok
}

// SaveStatement persists a parsed statement and its ingestion record.
func (s *Store) SaveStatement(st *model.Statement, rec model.IngestRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()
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
	if err := os.MkdirAll(backupDir, 0o755); err != nil {
		return "", err
	}
	dst := filepath.Join(backupDir, fmt.Sprintf("spendbox-%s-%s.tar.gz", ts, safeReason))
	tmp := dst + ".tmp"
	f, err := os.Create(tmp)
	if err != nil {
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
			// Security: strictly refuse symlinks so a root-run pre-update backup can never
			// follow a symlink planted by an unprivileged user outside DataDir.
			if d.Type()&fs.ModeSymlink != 0 {
				return fmt.Errorf("refusing to archive symlink %s", path)
			}
			if d.IsDir() {
				return nil
			}
			info, err := os.Lstat(path)
			if err != nil {
				return err
			}
			if info.Mode()&fs.ModeSymlink != 0 || !info.Mode().IsRegular() {
				return fmt.Errorf("refusing to archive non-regular file %s", path)
			}
			rel, err := filepath.Rel(s.dataDir, path)
			if err != nil {
				return err
			}
			// Never archive active browser auth session tokens in backups.
			if rel == filepath.Join("state", "sessions.json") {
				return nil
			}
			hdr, err := tar.FileInfoHeader(info, "")
			if err != nil {
				return err
			}
			hdr.Name = rel
			if err := tw.WriteHeader(hdr); err != nil {
				return err
			}
			in, err := os.Open(path)
			if err != nil {
				return err
			}
			defer in.Close()
			_, err = io.Copy(tw, in)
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
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return "", err
	}
	if err := os.Rename(tmp, dst); err != nil {
		return "", err
	}
	// Preserve DataDir ownership if CreateBackup was invoked by root (e.g. spendbox-updater.service).
	if di, err := os.Stat(s.dataDir); err == nil {
		if st, ok := di.Sys().(*syscall.Stat_t); ok && os.Geteuid() == 0 {
			_ = os.Chown(dst, int(st.Uid), int(st.Gid))
		}
	}
	s.pruneBackups(backupDir)
	return dst, nil
}

// SyncStatus represents the latest outcome of the external sync service (e.g. rclone bisync).
type SyncStatus struct {
	State     string    `json:"state"` // "", "ok", "failed"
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
