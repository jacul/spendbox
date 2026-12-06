package config

import (
	"fmt"
	"os"
	"path/filepath"
	"time"

	"gopkg.in/yaml.v3"
	"spendbox/internal/model"
)

// Config holds the runtime configuration loaded from config.yaml and environment variables.
type Config struct {
	ListenAddr      string         `yaml:"listen_addr"`
	DataDir         string         `yaml:"data_dir"`
	SyncDir         string         `yaml:"sync_dir"` // Contains Inbox/, NeedsReview/, Archive/
	AutoFile        bool           `yaml:"auto_file"`
	ScanIntervalSec int            `yaml:"scan_interval_sec"`
	StableWaitSec   int            `yaml:"stable_wait_sec"`
	MaxBackups      int            `yaml:"max_backups"`
	PDFToTextBin    string         `yaml:"pdftotext_bin"`
	Update          UpdateConfig   `yaml:"update"`
	ParserProfiles  []ParserConfig `yaml:"parser_profiles,omitempty"`
}

// UpdateConfig controls GitHub Releases checking and human-triggered self-updates.
type UpdateConfig struct {
	GitHubRepo    string `yaml:"github_repo"`     // e.g. "owner/spendbox"
	TokenEnv      string `yaml:"token_env"`       // env var holding read-only PAT (for private repo)
	CheckInterval int    `yaml:"check_interval_m"`// minutes between passive update checks
	BinaryPath    string `yaml:"binary_path"`     // default /usr/local/bin/spendbox
	ServiceName   string `yaml:"service_name"`    // default spendbox.service
	HealthURL     string `yaml:"health_url"`      // default http://127.0.0.1:8766/healthz
}

// ParserConfig allows declarative YAML bank statement parsers without writing Go code.
// Each bank account can either reference a built-in Go parser profile or define a declarative profile here.
type ParserConfig struct {
	Name                   string `yaml:"name"`
	AccountType            string `yaml:"account_type"` // "credit_card", "checking", "savings"
	ClosingDateRegex       string `yaml:"closing_date_regex"`
	ClosingDateLayout      string `yaml:"closing_date_layout"`
	RowRegex               string `yaml:"row_regex"` // Named or positional groups: date, desc, amount (or debit/credit)
	DateLayout             string `yaml:"date_layout"`
	SignMode               string `yaml:"sign_mode"` // "cc_positive_is_spend", "signed", "debit_credit_cols"
	BeginningBalanceRegex  string `yaml:"beginning_balance_regex,omitempty"`
	EndingBalanceRegex     string `yaml:"ending_balance_regex,omitempty"`
	TotalDebitsRegex       string `yaml:"total_debits_regex,omitempty"`
	TotalCreditsRegex      string `yaml:"total_credits_regex,omitempty"`
}

// DefaultConfig returns sensible defaults rooted at dataDir.
func DefaultConfig(dataDir string) *Config {
	return &Config{
		ListenAddr:      "127.0.0.1:8766",
		DataDir:         dataDir,
		SyncDir:         filepath.Join(dataDir, "sync"),
		AutoFile:        true,
		ScanIntervalSec: 30,
		StableWaitSec:   2,
		MaxBackups:      10,
		PDFToTextBin:    "pdftotext",
		Update: UpdateConfig{
			TokenEnv:      "SPENDBOX_GITHUB_TOKEN",
			CheckInterval: 240,
			BinaryPath:    "/usr/local/bin/spendbox",
			ServiceName:   "spendbox.service",
			HealthURL:     "http://127.0.0.1:8766/healthz",
		},
	}
}

// Load reads config.yaml (creating defaults if absent) and applies env overrides.
func Load(path string, fallbackDataDir string) (*Config, error) {
	cfg := DefaultConfig(fallbackDataDir)
	if path != "" {
		raw, err := os.ReadFile(path)
		if err == nil {
			if err := yaml.Unmarshal(raw, cfg); err != nil {
				return nil, fmt.Errorf("parse config %s: %w", path, err)
			}
		} else if !os.IsNotExist(err) {
			return nil, fmt.Errorf("read config %s: %w", path, err)
		}
	}
	if v := os.Getenv("SPENDBOX_LISTEN"); v != "" {
		cfg.ListenAddr = v
	}
	if v := os.Getenv("SPENDBOX_DATA_DIR"); v != "" {
		cfg.DataDir = v
	}
	if v := os.Getenv("SPENDBOX_SYNC_DIR"); v != "" {
		cfg.SyncDir = v
	}
	if v := os.Getenv("SPENDBOX_GITHUB_REPO"); v != "" {
		cfg.Update.GitHubRepo = v
	}
	if cfg.SyncDir == "" {
		cfg.SyncDir = filepath.Join(cfg.DataDir, "sync")
	}
	if cfg.PDFToTextBin == "" {
		cfg.PDFToTextBin = "pdftotext"
	}
	if cfg.MaxBackups <= 0 {
		cfg.MaxBackups = 10
	}
	return cfg, nil
}

// DefaultCategories provides a practical starting taxonomy.
func DefaultCategories() []model.Category {
	return []model.Category{
		{ID: "groceries", Name: "Groceries", Kind: model.KindExpense, Color: "#22c55e"},
		{ID: "dining", Name: "Dining & Coffee", Kind: model.KindExpense, Color: "#f97316"},
		{ID: "housing", Name: "Housing & Rent", Kind: model.KindExpense, Color: "#6366f1"},
		{ID: "utilities", Name: "Utilities & Internet", Kind: model.KindExpense, Color: "#06b6d4"},
		{ID: "transport", Name: "Transport & Gas", Kind: model.KindExpense, Color: "#eab308"},
		{ID: "shopping", Name: "Shopping", Kind: model.KindExpense, Color: "#ec4899"},
		{ID: "travel", Name: "Travel", Kind: model.KindExpense, Color: "#8b5cf6"},
		{ID: "subscriptions", Name: "Subscriptions", Kind: model.KindExpense, Color: "#14b8a6"},
		{ID: "health", Name: "Health & Fitness", Kind: model.KindExpense, Color: "#ef4444"},
		{ID: "entertainment", Name: "Entertainment", Kind: model.KindExpense, Color: "#f59e0b"},
		{ID: "misc", Name: "Miscellaneous", Kind: model.KindExpense, Color: "#94a3b8"},
		{ID: "income", Name: "Income & Salary", Kind: model.KindIncome, Color: "#10b981"},
		{ID: "interest", Name: "Interest & Dividends", Kind: model.KindIncome, Color: "#34d399"},
		{ID: "transfer", Name: "Transfer / CC Payment", Kind: model.KindTransfer, Color: "#64748b"},
	}
}

// DefaultRules provides safe starter rules for common transfers and paychecks.
func DefaultRules() []model.Rule {
	now := time.Now().UTC()
	return []model.Rule{
		{ID: "rule-autopay", Pattern: "AUTOPAY", CategoryID: "transfer", Source: "default", CreatedAt: now},
		{ID: "rule-payment-ty", Pattern: "PAYMENT THANK YOU", CategoryID: "transfer", Source: "default", CreatedAt: now},
		{ID: "rule-online-transfer", Pattern: "ONLINE TRANSFER", CategoryID: "transfer", Source: "default", CreatedAt: now},
		{ID: "rule-direct-dep", Pattern: "DIRECT DEPOSIT", CategoryID: "income", Source: "default", CreatedAt: now},
		{ID: "rule-payroll", Pattern: "PAYROLL", CategoryID: "income", Source: "default", CreatedAt: now},
		{ID: "rule-interest", Pattern: "INTEREST PAID", CategoryID: "interest", Source: "default", CreatedAt: now},
	}
}

// EnsureConfigFiles writes starter accounts.yaml, categories.yaml, and rules.yaml if missing.
func EnsureConfigFiles(dataDir string) error {
	cfgDir := filepath.Join(dataDir, "config")
	if err := os.MkdirAll(cfgDir, 0o755); err != nil {
		return err
	}
	if err := writeYAMLIfMissing(filepath.Join(cfgDir, "categories.yaml"), DefaultCategories()); err != nil {
		return err
	}
	if err := writeYAMLIfMissing(filepath.Join(cfgDir, "rules.yaml"), DefaultRules()); err != nil {
		return err
	}
	if err := writeYAMLIfMissing(filepath.Join(cfgDir, "accounts.yaml"), []model.Account{}); err != nil {
		return err
	}
	return nil
}

func writeYAMLIfMissing(path string, v any) error {
	if _, err := os.Stat(path); err == nil {
		return nil
	}
	return SaveYAML(path, v)
}

// LoadYAML reads a YAML file into dst.
func LoadYAML(path string, dst any) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return yaml.Unmarshal(raw, dst)
}

// SaveYAML writes v atomically to path.
func SaveYAML(path string, v any) error {
	data, err := yaml.Marshal(v)
	if err != nil {
		return err
	}
	return WriteFileAtomic(path, data, 0o644)
}

// WriteFileAtomic writes bytes via a temp file in the same directory + rename.
func WriteFileAtomic(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		os.Remove(tmpName)
		return err
	}
	if err := tmp.Chmod(perm); err != nil {
		tmp.Close()
		os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		return err
	}
	return os.Rename(tmpName, path)
}
