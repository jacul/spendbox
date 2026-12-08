package llm

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"regexp"
	"strings"
	"time"

	"spendbox/internal/model"
	"spendbox/internal/pdf"
)

// Profile implements pdf.ContextProfile using a local OpenAI-compatible LLM
// with page-by-page extraction, strict JSON schema, deterministic penny-exact
// reconciliation, and automatic diff-guided retry.
type Profile struct {
	client   *Client
	progress io.Writer // Optional progress stream (e.g. os.Stderr); nil disables logs
}

// NewProfile constructs the built-in "llm" statement parser profile.
func NewProfile(client *Client) *Profile {
	return &Profile{client: client}
}

// SetProgressWriter enables live non-sensitive progress lines (page X/N, row counts, timings).
func (p *Profile) SetProgressWriter(w io.Writer) {
	p.progress = w
}

func (p *Profile) logf(format string, args ...any) {
	if p.progress == nil {
		return
	}
	fmt.Fprintf(p.progress, "[llm] "+format+"\n", args...)
}

func (p *Profile) Name() string { return "llm" }

func (p *Profile) Parse(account model.Account, layoutText string) (*pdf.ParsedStatement, error) {
	return p.ParseContext(context.Background(), account, layoutText)
}

type metaPayload struct {
	Institution      string   `json:"institution"`
	AccountName      string   `json:"account_name"`
	AccountType      string   `json:"account_type"`
	Last4            string   `json:"last4"`
	ClosingDate      string   `json:"closing_date"`
	BeginningBalance *float64 `json:"beginning_balance"`
	EndingBalance    *float64 `json:"ending_balance"`
	TotalDebits      *float64 `json:"total_debits"`
	TotalCredits     *float64 `json:"total_credits"`
}

type txItem struct {
	Date        string  `json:"date"`
	Description string  `json:"description"`
	Amount      float64 `json:"amount"`
	Direction   string  `json:"direction"` // "debit" or "credit"
}

type pageTxPayload struct {
	Transactions []txItem `json:"transactions"`
}

type repairPayload struct {
	BeginningBalance *float64 `json:"beginning_balance"`
	EndingBalance    *float64 `json:"ending_balance"`
	TotalDebits      *float64 `json:"total_debits"`
	TotalCredits     *float64 `json:"total_credits"`
	Transactions     []txItem `json:"transactions"`
}

var (
	hasMoneyRe  = regexp.MustCompile(`\d+\.\d{2}`)
	slugCleanRe = regexp.MustCompile(`[^a-z0-9]+`)
)

// ParseContext extracts statement metadata/totals, parses transactions page-by-page,
// verifies penny-exact reconciliation in Go, and performs a diff-guided retry if off.
func (p *Profile) ParseContext(ctx context.Context, account model.Account, layoutText string) (*pdf.ParsedStatement, error) {
	pages := splitPages(layoutText)
	if len(pages) == 0 {
		return nil, fmt.Errorf("empty PDF layout text")
	}

	// Phase 1: Extract metadata and statement summary control totals from opening page(s).
	summaryText := pages[0]
	if len(pages) > 1 && len(summaryText) < 4500 {
		summaryText = pages[0] + "\n\n--- PAGE 2 ---\n\n" + pages[1]
	}
	p.logf("Extracting metadata & totals (%s, %d page(s))...", p.client.cfg.Model, len(pages))
	tMeta := time.Now()
	meta, err := p.extractMetadata(ctx, account, summaryText)
	if err != nil {
		return nil, fmt.Errorf("llm metadata extraction: %w", err)
	}
	p.logf("Metadata ready in %s (closing=%s, type=%s)", time.Since(tMeta).Round(10*time.Millisecond), meta.ClosingDate, meta.AccountType)

	// Fill in account fields when running auto-detected dry-run (unconfigured account).
	if account.Slug == "" {
		account = buildDetectedAccount(meta)
	}
	if account.Type == "" {
		account.Type = normalizeAccountType(meta.AccountType)
	}

	closingTime, err := pdf.ParseFlexibleDate(meta.ClosingDate, "auto", time.Now().UTC())
	if err != nil {
		return nil, fmt.Errorf("llm returned invalid closing_date %q: %w", meta.ClosingDate, err)
	}
	closingDate := closingTime.Format("2006-01-02")
	stmtMonth := closingTime.Format("2006-01")
	stmtID := fmt.Sprintf("%s_%s", account.Slug, stmtMonth)

	totals := model.StatementTotals{
		BeginningBalanceCents: optSignedCents(meta.BeginningBalance),
		EndingBalanceCents:    optSignedCents(meta.EndingBalance),
		TotalDebitsCents:      optPositiveCents(meta.TotalDebits),
		TotalCreditsCents:     optPositiveCents(meta.TotalCredits),
	}

	// Phase 2: Page-by-page transaction extraction (skips disclosure pages with no dollar figures).
	var rawItems []txItem
	var activePages []string
	for i, page := range pages {
		if !hasMoneyRe.MatchString(page) {
			p.logf("Page %d/%d: skipped (no dollar amounts)", i+1, len(pages))
			continue
		}
		p.logf("Page %d/%d: extracting transactions...", i+1, len(pages))
		tPage := time.Now()
		activePages = append(activePages, fmt.Sprintf("=== PAGE %d ===\n%s", i+1, page))
		pageResp, err := p.extractPageTransactions(ctx, account, closingDate, i+1, len(pages), page)
		if err != nil {
			return nil, fmt.Errorf("llm page %d extraction: %w", i+1, err)
		}
		p.logf("Page %d/%d: extracted %d row(s) in %s", i+1, len(pages), len(pageResp.Transactions), time.Since(tPage).Round(10*time.Millisecond))
		rawItems = append(rawItems, pageResp.Transactions...)
	}

	txs := materializeTransactions(stmtID, account.Slug, closingTime, rawItems)
	recon := pdf.Reconcile(account.Type, txs, totals)

	// Phase 3: If penny reconciliation failed, run diff-guided repair retry (up to MaxRetries).
	maxRetries := p.client.cfg.MaxRetries
	if maxRetries == 0 && p.client.cfg.Enabled() {
		maxRetries = 1
	}
	for attempt := 0; !recon.Passed && attempt < maxRetries; attempt++ {
		p.logf("Reconciliation mismatch (%s) — running repair retry %d/%d (think=%v)...", recon.Message, attempt+1, maxRetries, p.client.cfg.ShouldThinkOnRetry())
		tRep := time.Now()
		repaired, err := p.repairReconciliation(ctx, account, closingDate, totals, rawItems, recon.Message, strings.Join(activePages, "\n\n"))
		if err != nil {
			// If LLM went offline mid-retry, surface unavailability; otherwise keep original recon failure.
			if isUnavailableErr(err) {
				return nil, err
			}
			p.logf("Repair retry %d/%d error: %v", attempt+1, maxRetries, err)
			break
		}
		newTotals := totals
		if repaired.BeginningBalance != nil {
			newTotals.BeginningBalanceCents = optSignedCents(repaired.BeginningBalance)
		}
		if repaired.EndingBalance != nil {
			newTotals.EndingBalanceCents = optSignedCents(repaired.EndingBalance)
		}
		if repaired.TotalDebits != nil {
			newTotals.TotalDebitsCents = optPositiveCents(repaired.TotalDebits)
		}
		if repaired.TotalCredits != nil {
			newTotals.TotalCreditsCents = optPositiveCents(repaired.TotalCredits)
		}
		newTxs := materializeTransactions(stmtID, account.Slug, closingTime, repaired.Transactions)
		newRecon := pdf.Reconcile(account.Type, newTxs, newTotals)
		p.logf("Repair retry %d/%d finished in %s (passed=%v)", attempt+1, maxRetries, time.Since(tRep).Round(10*time.Millisecond), newRecon.Passed)
		if newRecon.Passed || absDiffSum(newRecon) < absDiffSum(recon) {
			totals = newTotals
			rawItems = repaired.Transactions
			txs = newTxs
			recon = newRecon
		}
	}

	if len(txs) == 0 {
		return nil, fmt.Errorf("llm extracted zero transactions for account %s", account.Slug)
	}

	// The control totals above came from the LLM too, so "reconciled" alone only proves the model is
	// self-consistent. Require every control total and transaction amount to appear verbatim in the
	// statement text, so hallucinated or prompt-injected numbers cannot pass the penny gate.
	if recon.Passed {
		if missing := ungroundedAmounts(layoutText, totals, txs); len(missing) > 0 {
			recon.Passed = false
			recon.Message = "LLM output not verifiable against statement text: " + strings.Join(missing, "; ")
		}
	}

	return &pdf.ParsedStatement{
		Account:        account,
		StatementMonth: stmtMonth,
		ClosingDate:    closingDate,
		Totals:         totals,
		Reconciliation: recon,
		Transactions:   txs,
	}, nil
}

const (
	// MetadataSystemPrompt is shared between runtime LLM parsing and training-data export.
	MetadataSystemPrompt = `You are a precision bank statement metadata extractor. Return ONLY valid JSON matching the schema.
Rules:
- institution: the bank or card issuer name (e.g. Chase, American Express, Citibank). NEVER use the customer/cardholder's personal name.
- account_name: the bank product or card name (e.g. "Total Checking", "Gold Card", "Cash Rewards Visa"). NEVER use the customer/cardholder's personal name or mailing address.
- closing_date: statement closing/ending date in YYYY-MM-DD format.
- account_type: one of "checking", "savings", or "credit_card".
- beginning_balance / ending_balance: exact printed opening/previous and ending/new balances as positive dollar numbers (or null if absent).
- total_debits: exact positive sum of all outflows/withdrawals/purchases/checks/fees printed in the target account's summary block (e.g., for checking sum Checks Paid + ATM/Debit Withdrawals + Electronic Withdrawals + Fees; for credit cards sum Purchases + Fees + Interest + Cash Advances; null if absent).
- total_credits: exact positive sum of all inflows/deposits/payments/credits printed in the target account's summary block (null if absent).
- Copy numbers verbatim from the statement; never invent values.`

	// PageTxSystemPrompt is shared between runtime page extraction and training-data export.
	PageTxSystemPrompt = `You are a precision bank statement transaction extractor. Return ONLY valid JSON matching the schema.
Rules:
- Extract EVERY individual transaction row belonging to the target account on this page, in order, across ALL transaction sections (including Payments, Payments and Credits, Credits/Refunds, Purchases/New Charges, Deposits, Checks Paid, ATM/Debit Withdrawals, Electronic Withdrawals, Fees, and Interest Charged).
- Do NOT skip the Payments or Payments and Credits section on credit card statements: every payment or statement credit row must be extracted with direction "credit".
- NEVER include Beginning Balance, Ending Balance, Previous Balance, New Balance, Credit Limit, Available Credit, Total/Subtotal summary lines, or running balance columns as transactions.
- NEVER include transactions belonging to a DIFFERENT account on a consolidated statement (for example, ignore a separate Savings section when extracting Checking).
- date: ALWAYS ISO format YYYY-MM-DD (never MM-DD-YY). Infer the year from the statement closing date (handle Dec/Jan year rollover properly).
- description: clean merchant/payee description. For Checks Paid rows, format as "Check #<number>" (plus payee if shown).
- amount: exact positive dollar number copied verbatim (e.g. 45.99). Never negative.
- direction:
  - "debit" for any outflow/spending: purchases, new charges, withdrawals, ATM/debit withdrawals, electronic withdrawals, checks paid, fees, interest charges, cash advances.
  - "credit" for any inflow/reduction: deposits, direct deposits, payroll, interest earned, refunds, returns, credit card payments ("Payment Thank You", "Autopay Payment", "Online Payment"), statement credits.
- Even if a statement page has only 1 to 3 transactions, inspect carefully and extract them. Only return {"transactions": []} if the page genuinely has zero individual transaction rows for the target account.`
)

func buildMetadataUserPrompt(account model.Account, text string) string {
	targetHint := "Identify the PRIMARY bank account on this statement (if consolidated, pick the primary Checking or Credit Card account, ignoring secondary Savings accounts)."
	if account.Name != "" {
		targetHint = fmt.Sprintf("Focus STRICTLY on account %q (type: %s, last4: %s). If this is a consolidated statement with multiple accounts (e.g. Checking + Savings), extract summary totals ONLY for %q and ignore all other accounts.",
			account.Name, account.Type, account.Last4, account.Name)
	}
	return fmt.Sprintf("%s\n\nStatement text:\n%s", targetHint, text)
}

func buildPageTxUserPrompt(account model.Account, closingDate string, pageNum, totalPages int, pageText string) string {
	return fmt.Sprintf("Target account: %s (type: %s, last4: %s)\nStatement closing date: %s\nPage %d of %d:\n\n%s",
		account.Name, account.Type, account.Last4, closingDate, pageNum, totalPages, pageText)
}

func (p *Profile) extractMetadata(ctx context.Context, account model.Account, text string) (metaPayload, error) {
	userPrompt := buildMetadataUserPrompt(account, text)

	var out metaPayload
	err := p.client.ChatJSON(ctx, MetadataSystemPrompt, userPrompt, "statement_metadata", metaJSONSchema, p.client.cfg.Think, &out)
	return out, err
}

func (p *Profile) extractPageTransactions(ctx context.Context, account model.Account, closingDate string, pageNum, totalPages int, pageText string) (pageTxPayload, error) {
	userPrompt := buildPageTxUserPrompt(account, closingDate, pageNum, totalPages, pageText)

	var out pageTxPayload
	err := p.client.ChatJSON(ctx, PageTxSystemPrompt, userPrompt, "page_transactions", pageTxJSONSchema, p.client.cfg.Think, &out)
	return out, err
}

func (p *Profile) repairReconciliation(ctx context.Context, account model.Account, closingDate string, totals model.StatementTotals, prevItems []txItem, reconMsg, fullActiveText string) (repairPayload, error) {
	prevJSON, _ := json.Marshal(prevItems)
	sysPrompt := `You are fixing a bank statement extraction that failed penny-exact reconciliation. Return ONLY valid JSON matching the schema.
Carefully compare the printed statement control totals and transaction rows against the previous extraction to find:
1. Any missed or duplicated transaction row,
2. Any transaction with the wrong direction ("debit" vs "credit"),
3. Any typo in an extracted amount, OR
4. Any misread summary total (beginning_balance, ending_balance, total_debits, total_credits).
Return the COMPLETE corrected totals and COMPLETE corrected transactions list for the target account so that:
- sum(debit amounts) == total_debits
- sum(credit amounts) == total_credits
- For checking/savings: beginning_balance + total_credits - total_debits == ending_balance
- For credit_card: beginning_balance + total_debits - total_credits == ending_balance`

	userPrompt := fmt.Sprintf(`Target account: %s (type: %s, last4: %s)
Statement closing date: %s
Reconciliation discrepancy: %s
Previous totals (in dollars): beginning=%v ending=%v total_debits=%v total_credits=%v
Previous extracted transactions (%d items):
%s

Relevant statement pages:
%s`,
		account.Name, account.Type, account.Last4, closingDate, reconMsg,
		centsPtrToStr(totals.BeginningBalanceCents),
		centsPtrToStr(totals.EndingBalanceCents),
		centsPtrToStr(totals.TotalDebitsCents),
		centsPtrToStr(totals.TotalCreditsCents),
		len(prevItems), string(prevJSON), fullActiveText)

	var out repairPayload
	err := p.client.ChatJSON(ctx, sysPrompt, userPrompt, "reconciled_statement", repairJSONSchema, p.client.cfg.ShouldThinkOnRetry(), &out)
	return out, err
}

func splitPages(layoutText string) []string {
	rawPages := strings.Split(layoutText, "\f")
	out := make([]string, 0, len(rawPages))
	for _, p := range rawPages {
		if strings.TrimSpace(p) != "" {
			out = append(out, p)
		}
	}
	return out
}

func materializeTransactions(stmtID, acctSlug string, closingTime time.Time, items []txItem) []model.Transaction {
	txs := make([]model.Transaction, 0, len(items))
	for idx, it := range items {
		desc := strings.Join(strings.Fields(it.Description), " ")
		if desc == "" || it.Amount == 0 {
			continue
		}
		txTime, err := pdf.ParseFlexibleDate(it.Date, "auto", closingTime)
		if err != nil {
			continue
		}
		if !validAmount(it.Amount) {
			continue
		}
		cents := int64(math.Round(math.Abs(it.Amount) * 100))
		if cents == 0 {
			continue
		}
		dir := strings.ToLower(strings.TrimSpace(it.Direction))
		switch dir {
		case "debit", "outflow", "expense", "withdrawal", "purchase", "charge":
			cents = -cents
		case "credit", "inflow", "deposit", "refund", "payment":
			// positive
		default:
			if it.Amount < 0 {
				cents = -cents
			}
		}
		dateStr := txTime.Format("2006-01-02")
		txs = append(txs, model.Transaction{
			ID:          pdf.StableTxID(stmtID, dateStr, desc, cents, idx),
			StatementID: stmtID,
			AccountSlug: acctSlug,
			Date:        dateStr,
			Description: desc,
			MerchantKey: pdf.NormalizeMerchant(desc),
			AmountCents: cents,
		})
	}
	return txs
}

func optSignedCents(v *float64) *int64 {
	if v == nil || !validAmount(*v) {
		return nil
	}
	c := int64(math.Round(*v * 100))
	return &c
}

func optPositiveCents(v *float64) *int64 {
	if v == nil || !validAmount(*v) {
		return nil
	}
	c := int64(math.Round(math.Abs(*v) * 100))
	return &c
}

// validAmount rejects NaN/Inf and absurd magnitudes from untrusted LLM output.
func validAmount(v float64) bool {
	return !math.IsNaN(v) && !math.IsInf(v, 0) && math.Abs(v) < 1e9
}

// amountInText reports whether an absolute cents value appears in text as a standalone money token,
// in any common print form ("1,234.56", "1234.56", and ".75" for sub-dollar amounts).
func amountInText(text string, cents int64) bool {
	if cents < 0 {
		cents = -cents
	}
	withCommas := strings.TrimPrefix(pdf.FormatCents(cents), "$")
	plain := fmt.Sprintf("%d.%02d", cents/100, cents%100)
	forms := []string{withCommas, plain}
	if cents < 100 {
		forms = append(forms, fmt.Sprintf(".%02d", cents))
	}
	for _, f := range forms {
		for start := 0; ; {
			i := strings.Index(text[start:], f)
			if i < 0 {
				break
			}
			i += start
			end := i + len(f)
			beforeOK := i == 0 || !isAmountChar(text[i-1])
			afterOK := end == len(text) || !(text[end] >= '0' && text[end] <= '9')
			if beforeOK && afterOK {
				return true
			}
			start = i + 1
		}
	}
	return false
}

func isAmountChar(c byte) bool {
	return (c >= '0' && c <= '9') || c == ',' || c == '.'
}

// ungroundedAmounts lists control totals / transaction amounts that do not appear in the statement text.
// Zero totals are exempt (statements often print "-0-" or omit empty sections).
func ungroundedAmounts(text string, totals model.StatementTotals, txs []model.Transaction) []string {
	var missing []string
	check := func(label string, p *int64) {
		if p != nil && *p != 0 && !amountInText(text, *p) {
			missing = append(missing, label+" not found in text")
		}
	}
	check("beginning balance", totals.BeginningBalanceCents)
	check("ending balance", totals.EndingBalanceCents)
	check("total debits", totals.TotalDebitsCents)
	check("total credits", totals.TotalCreditsCents)
	bad := 0
	for _, tx := range txs {
		if !amountInText(text, tx.AmountCents) {
			bad++
		}
	}
	if bad > 0 {
		missing = append(missing, fmt.Sprintf("%d transaction amount(s) not found in text", bad))
	}
	return missing
}

func centsPtrToStr(p *int64) string {
	if p == nil {
		return "null"
	}
	return pdf.FormatCents(*p)
}

func absDiffSum(r model.ReconciliationResult) int64 {
	abs := func(v int64) int64 {
		if v < 0 {
			return -v
		}
		return v
	}
	return abs(r.DebitDiffCents) + abs(r.CreditDiffCents) + abs(r.BalanceDiffCents)
}

func normalizeAccountType(t string) model.AccountType {
	switch strings.ToLower(strings.TrimSpace(t)) {
	case "credit_card", "credit", "cc", "card":
		return model.AccountCreditCard
	case "savings", "saving":
		return model.AccountSavings
	default:
		return model.AccountChecking
	}
}

func buildDetectedAccount(m metaPayload) model.Account {
	name := strings.TrimSpace(m.AccountName)
	if name == "" {
		name = strings.TrimSpace(m.Institution)
	}
	if name == "" {
		name = "Detected Account"
	}
	slug := strings.Trim(slugCleanRe.ReplaceAllString(strings.ToLower(name), "-"), "-")
	if slug == "" {
		slug = "detected-account"
	}
	return model.Account{
		Slug:          slug,
		Name:          name,
		Institution:   strings.TrimSpace(m.Institution),
		Type:          normalizeAccountType(m.AccountType),
		Last4:         strings.TrimSpace(m.Last4),
		ParserProfile: "llm",
	}
}

var metaJSONSchema = map[string]any{
	"type": "object",
	"properties": map[string]any{
		"institution":       map[string]any{"type": "string"},
		"account_name":      map[string]any{"type": "string"},
		"account_type":      map[string]any{"type": "string", "enum": []string{"checking", "savings", "credit_card"}},
		"last4":             map[string]any{"type": "string"},
		"closing_date":      map[string]any{"type": "string"},
		"beginning_balance": map[string]any{"type": []string{"number", "null"}},
		"ending_balance":    map[string]any{"type": []string{"number", "null"}},
		"total_debits":      map[string]any{"type": []string{"number", "null"}},
		"total_credits":     map[string]any{"type": []string{"number", "null"}},
	},
	"required":             []string{"institution", "account_name", "account_type", "last4", "closing_date", "beginning_balance", "ending_balance", "total_debits", "total_credits"},
	"additionalProperties": false,
}

var txItemSchema = map[string]any{
	"type": "object",
	"properties": map[string]any{
		"date":        map[string]any{"type": "string"},
		"description": map[string]any{"type": "string"},
		"amount":      map[string]any{"type": "number"},
		"direction":   map[string]any{"type": "string", "enum": []string{"debit", "credit"}},
	},
	"required":             []string{"date", "description", "amount", "direction"},
	"additionalProperties": false,
}

var pageTxJSONSchema = map[string]any{
	"type": "object",
	"properties": map[string]any{
		"transactions": map[string]any{
			"type":  "array",
			"items": txItemSchema,
		},
	},
	"required":             []string{"transactions"},
	"additionalProperties": false,
}

var repairJSONSchema = map[string]any{
	"type": "object",
	"properties": map[string]any{
		"beginning_balance": map[string]any{"type": []string{"number", "null"}},
		"ending_balance":    map[string]any{"type": []string{"number", "null"}},
		"total_debits":      map[string]any{"type": []string{"number", "null"}},
		"total_credits":     map[string]any{"type": []string{"number", "null"}},
		"transactions": map[string]any{
			"type":  "array",
			"items": txItemSchema,
		},
	},
	"required":             []string{"beginning_balance", "ending_balance", "total_debits", "total_credits", "transactions"},
	"additionalProperties": false,
}
