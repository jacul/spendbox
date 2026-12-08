package config

import (
	"fmt"
	"os"
	"path/filepath"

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
	LLM             LLMConfig      `yaml:"llm,omitempty"`
	ParserProfiles  []ParserConfig `yaml:"parser_profiles,omitempty"`
}

// LLMConfig configures an optional local OpenAI-compatible LLM endpoint (e.g. Ollama, llama-server, mlx-lm)
// used for universal PDF statement parsing (with penny-exact reconciliation) and merchant auto-categorization.
type LLMConfig struct {
	BaseURL        string `yaml:"base_url,omitempty"`        // e.g. "http://127.0.0.1:11434/v1"
	Model          string `yaml:"model,omitempty"`           // e.g. "qwen3.5:9b" or "qwen3.5:4b"
	APIKeyEnv      string `yaml:"api_key_env,omitempty"`     // Optional env var holding Bearer token
	TimeoutSec     int    `yaml:"timeout_sec,omitempty"`     // Per-request timeout in seconds (default 180)
	Think          bool   `yaml:"think,omitempty"`           // Enable model reasoning on first pass (default false)
	ThinkOnRetry   *bool  `yaml:"think_on_retry,omitempty"`  // Enable reasoning on reconciliation retry (default true)
	FallbackParse  bool   `yaml:"fallback_parse,omitempty"`  // Fall back to LLM if deterministic profile fails
	AutoCategorize bool   `yaml:"auto_categorize,omitempty"` // Auto-classify unseen merchants into llm rules after ingest
	MaxRetries     int    `yaml:"max_retries,omitempty"`     // Reconciliation repair retries (default 1)
}

// Enabled reports whether a local LLM endpoint and model are configured.
func (c LLMConfig) Enabled() bool {
	return c.BaseURL != "" && c.Model != ""
}

// ShouldThinkOnRetry reports whether reasoning should be enabled on reconciliation repair retries.
func (c LLMConfig) ShouldThinkOnRetry() bool {
	if c.ThinkOnRetry == nil {
		return true
	}
	return *c.ThinkOnRetry
}

// UpdateConfig controls GitHub Releases checking and human-triggered self-updates.
type UpdateConfig struct {
	GitHubRepo    string `yaml:"github_repo"`      // e.g. "owner/spendbox"
	TokenEnv      string `yaml:"token_env"`        // env var holding read-only PAT (for private repo)
	CheckInterval int    `yaml:"check_interval_m"` // minutes between passive update checks
	BinaryPath    string `yaml:"binary_path"`      // default /usr/local/bin/spendbox
	ServiceName   string `yaml:"service_name"`     // default spendbox.service
	HealthURL     string `yaml:"health_url"`       // default http://127.0.0.1:8766/healthz
}

// ParserSection defines a section-scoped row extractor inside a statement (e.g. Deposits, Checks Paid, Withdrawals).
type ParserSection struct {
	Name       string `yaml:"name"`
	StartRegex string `yaml:"start_regex"`
	EndRegex   string `yaml:"end_regex,omitempty"`
	RowRegex   string `yaml:"row_regex,omitempty"`   // Falls back to parent ParserConfig.RowRegex
	SignMode   string `yaml:"sign_mode,omitempty"`   // "debit", "credit", "signed", "cc_positive_is_spend"
	DescPrefix string `yaml:"desc_prefix,omitempty"` // Optional prefix prepended to description (e.g. "Check #")
}

// ParserConfig allows declarative YAML bank statement parsers without writing Go code.
// Each bank account can either reference a built-in Go parser profile or define a declarative profile here.
type ParserConfig struct {
	Name                  string          `yaml:"name"`
	AccountType           string          `yaml:"account_type"` // "credit_card", "checking", "savings"
	BlockStartRegex       string          `yaml:"block_start_regex,omitempty"`
	BlockEndRegex         string          `yaml:"block_end_regex,omitempty"`
	ClosingDateRegex      string          `yaml:"closing_date_regex"`
	ClosingDateLayout     string          `yaml:"closing_date_layout"`
	RowRegex              string          `yaml:"row_regex,omitempty"` // Named (?P<date>, ?P<desc>, ?P<amount>) or positional 1,2,3
	DateLayout            string          `yaml:"date_layout"`
	SignMode              string          `yaml:"sign_mode"` // "cc_positive_is_spend", "signed", "debit", "credit"
	BeginningBalanceRegex string          `yaml:"beginning_balance_regex,omitempty"`
	EndingBalanceRegex    string          `yaml:"ending_balance_regex,omitempty"`
	TotalDebitsRegex      string          `yaml:"total_debits_regex,omitempty"`
	TotalCreditsRegex     string          `yaml:"total_credits_regex,omitempty"`
	TotalDebitsRegexes    []string        `yaml:"total_debits_regexes,omitempty"`
	TotalCreditsRegexes   []string        `yaml:"total_credits_regexes,omitempty"`
	Sections              []ParserSection `yaml:"sections,omitempty"`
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
	if v := os.Getenv("SPENDBOX_LLM_URL"); v != "" {
		cfg.LLM.BaseURL = v
	}
	if v := os.Getenv("SPENDBOX_LLM_MODEL"); v != "" {
		cfg.LLM.Model = v
	}
	if cfg.LLM.TimeoutSec <= 0 {
		cfg.LLM.TimeoutSec = 180
	}
	if cfg.LLM.MaxRetries < 0 {
		cfg.LLM.MaxRetries = 0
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
		{ID: "taxes", Name: "Taxes", Kind: model.KindExpense, Color: "#e11d48"},
		{ID: "misc", Name: "Miscellaneous", Kind: model.KindExpense, Color: "#94a3b8"},
		{ID: "income", Name: "Income & Salary", Kind: model.KindIncome, Color: "#10b981"},
		{ID: "interest", Name: "Interest & Dividends", Kind: model.KindIncome, Color: "#34d399"},
		{ID: "transfer", Name: "Transfer / CC Payment", Kind: model.KindTransfer, Color: "#64748b"},
	}
}

// DefaultRules is defined in default_rules.go.

// EnsureConfigFiles writes starter accounts.yaml, categories.yaml, and rules.yaml if missing.
func EnsureConfigFiles(dataDir string) error {
	cfgDir := filepath.Join(dataDir, "config")
	if err := os.MkdirAll(cfgDir, 0o700); err != nil {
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

// SaveYAML writes v atomically to path (owner-only: these files hold personal financial config).
func SaveYAML(path string, v any) error {
	data, err := yaml.Marshal(v)
	if err != nil {
		return err
	}
	return WriteFileAtomic(path, data, 0o600)
}

// WriteFileAtomic durably writes bytes via a temp file in the same directory, fsync, and rename.
func WriteFileAtomic(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	fail := func(err error) error {
		tmp.Close()
		os.Remove(tmpName)
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		return fail(err)
	}
	if err := tmp.Chmod(perm); err != nil {
		return fail(err)
	}
	if err := tmp.Sync(); err != nil {
		return fail(err)
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		os.Remove(tmpName)
		return err
	}
	// Persist the rename itself so a crash cannot leave an empty or missing file.
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		d.Close()
	}
	return nil
}
