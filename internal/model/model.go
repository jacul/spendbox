package model

import "time"

// AccountType classifies a financial account.
type AccountType string

const (
	AccountChecking   AccountType = "checking"
	AccountSavings    AccountType = "savings"
	AccountCreditCard AccountType = "credit_card"
)

// CategoryKind separates expenses, income, and inter-account transfers.
type CategoryKind string

const (
	KindExpense  CategoryKind = "expense"
	KindIncome   CategoryKind = "income"
	KindTransfer CategoryKind = "transfer"
)

// Account defines a bank account and how its PDF statements are identified & parsed.
type Account struct {
	Slug          string      `yaml:"slug" json:"slug"`
	Name          string      `yaml:"name" json:"name"`
	Institution   string      `yaml:"institution" json:"institution"`
	Type          AccountType `yaml:"type" json:"type"`
	Last4         string      `yaml:"last4" json:"last4"`
	ParserProfile string      `yaml:"parser_profile" json:"parser_profile"`
	// MatchKeywords are case-insensitive substrings that must all appear in the PDF text
	// alongside Last4 to fingerprint this account.
	MatchKeywords []string `yaml:"match_keywords,omitempty" json:"match_keywords,omitempty"`
}

// Category defines a spending, income, or transfer category.
type Category struct {
	ID    string       `yaml:"id" json:"id"`
	Name  string       `yaml:"name" json:"name"`
	Kind  CategoryKind `yaml:"kind" json:"kind"`
	Color string       `yaml:"color,omitempty" json:"color,omitempty"`
}

// Rule maps normalized or raw merchant descriptions to a category deterministically.
type Rule struct {
	ID         string    `yaml:"id" json:"id"`
	Pattern    string    `yaml:"pattern" json:"pattern"` // Case-insensitive substring or regex (prefix "re:")
	CategoryID string    `yaml:"category_id" json:"category_id"`
	Account    string    `yaml:"account,omitempty" json:"account,omitempty"`     // Optional account slug filter
	Direction  string    `yaml:"direction,omitempty" json:"direction,omitempty"` // Optional: "inflow" (>0) or "outflow" (<0)
	CreatedAt  time.Time `yaml:"created_at,omitempty" json:"created_at,omitempty"`
	Source     string    `yaml:"source,omitempty" json:"source,omitempty"` // "default", "user", "llm" (v2)
}

// ReceiptRef is the v2 extension hook for attaching scanned receipts from a separate Receipt Dropbox service.
type ReceiptRef struct {
	ReceiptID  string `json:"receipt_id"`
	FilePath   string `json:"file_path,omitempty"`
	Merchant   string `json:"merchant,omitempty"`
	TotalCents int64  `json:"total_cents,omitempty"`
}

// Transaction is a normalized financial line item extracted from a bank statement PDF.
// All amounts are stored in integer cents to guarantee exact arithmetic with zero float drift.
// Convention:
//   - AmountCents < 0 => outflow / spending / debit (e.g. -4599 = -$45.99 purchase)
//   - AmountCents > 0 => inflow / credit / refund / paycheck / payment received
type Transaction struct {
	ID             string      `json:"id"`
	StatementID    string      `json:"statement_id"`
	AccountSlug    string      `json:"account_slug"`
	Date           string      `json:"date"` // YYYY-MM-DD (transaction date)
	PostDate       string      `json:"post_date,omitempty"`
	Description    string      `json:"description"`
	MerchantKey    string      `json:"merchant_key"` // Normalized merchant key for rules/caching
	AmountCents    int64       `json:"amount_cents"`
	CategoryID     string      `json:"category_id,omitempty"`
	CategorySource string      `json:"category_source,omitempty"` // "override", "rule", "transfer", "llm", ""
	MatchedRuleID  string      `json:"matched_rule_id,omitempty"`
	TransferPairID string      `json:"transfer_pair_id,omitempty"`
	Note           string      `json:"note,omitempty"`
	Receipt        *ReceiptRef `json:"receipt,omitempty"` // v2 hook
}

// StatementTotals holds the summary control figures printed on a monthly bank statement PDF.
type StatementTotals struct {
	BeginningBalanceCents *int64 `json:"beginning_balance_cents,omitempty"`
	EndingBalanceCents    *int64 `json:"ending_balance_cents,omitempty"`
	TotalDebitsCents      *int64 `json:"total_debits_cents,omitempty"`  // Stored as positive magnitude
	TotalCreditsCents     *int64 `json:"total_credits_cents,omitempty"` // Stored as positive magnitude
}

// ReconciliationResult records the penny-exact checksum check for a statement.
type ReconciliationResult struct {
	Passed             bool   `json:"passed"`
	ParsedDebitsCents  int64  `json:"parsed_debits_cents"`
	ParsedCreditsCents int64  `json:"parsed_credits_cents"`
	DebitDiffCents     int64  `json:"debit_diff_cents"`
	CreditDiffCents    int64  `json:"credit_diff_cents"`
	BalanceDiffCents   int64  `json:"balance_diff_cents"`
	Message            string `json:"message"`
	Warning            string `json:"warning,omitempty"` // Passed, but something a human should double-check
}

// Statement is a parsed monthly bank statement stored at parsed/<account>/<YYYY-MM>.json.
type Statement struct {
	ID             string               `json:"id"`
	AccountSlug    string               `json:"account_slug"`
	StatementMonth string               `json:"statement_month"` // YYYY-MM (closing month)
	ClosingDate    string               `json:"closing_date"`    // YYYY-MM-DD
	SourceSHA256   string               `json:"source_sha256"`
	ArchivedPath   string               `json:"archived_path"`
	IngestedAt     time.Time            `json:"ingested_at"`
	Totals         StatementTotals      `json:"totals"`
	Reconciliation ReconciliationResult `json:"reconciliation"`
	Transactions   []Transaction        `json:"transactions"`
}

// Override stores a manual per-transaction label or note so re-parsing a PDF never loses human edits.
type Override struct {
	TransactionID string    `json:"transaction_id"`
	CategoryID    string    `json:"category_id"`
	Note          string    `json:"note,omitempty"`
	UpdatedAt     time.Time `json:"updated_at"`
}

// IngestRecord records a processed file hash so sync moves/renames never cause duplicate ingestion.
type IngestRecord struct {
	SHA256         string    `json:"sha256"`
	OriginalName   string    `json:"original_name"`
	Status         string    `json:"status"` // "ingested", "needs_review"
	AccountSlug    string    `json:"account_slug,omitempty"`
	StatementMonth string    `json:"statement_month,omitempty"`
	FinalPath      string    `json:"final_path"`
	ProcessedAt    time.Time `json:"processed_at"`
	Error          string    `json:"error,omitempty"`
}

// NeedsReviewItem tracks a PDF that failed fingerprinting, parsing, or penny reconciliation.
type NeedsReviewItem struct {
	SHA256         string                `json:"sha256"`
	Filename       string                `json:"filename"`
	ReviewPath     string                `json:"review_path"`
	AccountSlug    string                `json:"account_slug,omitempty"`
	StatementMonth string                `json:"statement_month,omitempty"`
	Reason         string                `json:"reason"`
	Reconciliation *ReconciliationResult `json:"reconciliation,omitempty"`
	DetectedAt     time.Time             `json:"detected_at"`
}
