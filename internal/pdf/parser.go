package pdf

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"

	"spendbox/internal/config"
	"spendbox/internal/model"
)

// ParsedStatement is the raw output of a bank PDF parser before ingestion persistence.
type ParsedStatement struct {
	Account        model.Account
	StatementMonth string // YYYY-MM
	ClosingDate    string // YYYY-MM-DD
	Totals         model.StatementTotals
	Reconciliation model.ReconciliationResult
	Transactions   []model.Transaction
}

// Profile parses extracted PDF layout text for a specific bank statement format.
type Profile interface {
	Name() string
	Parse(account model.Account, layoutText string) (*ParsedStatement, error)
}

// Registry holds built-in and YAML-configured declarative parser profiles.
type Registry struct {
	profiles map[string]Profile
}

// NewRegistry builds a Registry with built-in profiles plus any declarative profiles from config.yaml.
func NewRegistry(custom []config.ParserConfig) (*Registry, error) {
	r := &Registry{profiles: make(map[string]Profile)}
	// Built-in standard profiles (also serve as templates for declarative configs)
	builtins := []config.ParserConfig{
		{
			Name:                  "standard_cc",
			AccountType:           "credit_card",
			ClosingDateRegex:      `(?i)(?:Statement\s+Closing\s+Date|Closing\s+Date|Statement\s+Date)\s*[:\-]?\s*(\d{4}-\d{2}-\d{2}|\d{2}/\d{2}/\d{4})`,
			ClosingDateLayout:     "auto",
			RowRegex:              `^\s*(\d{4}-\d{2}-\d{2}|\d{2}/\d{2}/\d{4}|\d{2}/\d{2})\s{2,}(.+?)\s{2,}(-?\$?[\d,]+\.\d{2})\s*$`,
			DateLayout:            "auto",
			SignMode:              "cc_positive_is_spend",
			BeginningBalanceRegex: `(?i)(?:Previous\s+Balance|Beginning\s+Balance)\s*[:\-]?\s*\$?([\d,]+\.\d{2})`,
			EndingBalanceRegex:    `(?i)(?:New\s+Balance|Ending\s+Balance)\s*[:\-]?\s*\$?([\d,]+\.\d{2})`,
			TotalDebitsRegex:      `(?i)(?:Total\s+Purchases|Purchases|Total\s+Debits|New\s+Charges)\s*[:\-]?\s*\$?([\d,]+\.\d{2})`,
			TotalCreditsRegex:     `(?i)(?:Payments\s*(?:&|and)\s*Credits|Total\s+Credits|Payments/Credits)\s*[:\-]?\s*-?\$?([\d,]+\.\d{2})`,
		},
		{
			Name:                  "standard_checking",
			AccountType:           "checking",
			ClosingDateRegex:      `(?i)(?:Statement\s+Closing\s+Date|Statement\s+Period\s+End|Closing\s+Date|Statement\s+Date)\s*[:\-]?\s*(\d{4}-\d{2}-\d{2}|\d{2}/\d{2}/\d{4})`,
			ClosingDateLayout:     "auto",
			RowRegex:              `^\s*(\d{4}-\d{2}-\d{2}|\d{2}/\d{2}/\d{4}|\d{2}/\d{2})\s{2,}(.+?)\s{2,}([+\-]?\$?[\d,]+\.\d{2})\s*$`,
			DateLayout:            "auto",
			SignMode:              "signed",
			BeginningBalanceRegex: `(?i)(?:Beginning\s+Balance|Opening\s+Balance)\s*[:\-]?\s*\$?([\d,]+\.\d{2})`,
			EndingBalanceRegex:    `(?i)(?:Ending\s+Balance|Closing\s+Balance)\s*[:\-]?\s*\$?([\d,]+\.\d{2})`,
			TotalDebitsRegex:      `(?i)(?:Total\s+Withdrawals|Total\s+Debits|Withdrawals\s*(?:&|and)\s*Debits)\s*[:\-]?\s*-?\$?([\d,]+\.\d{2})`,
			TotalCreditsRegex:     `(?i)(?:Total\s+Deposits|Total\s+Credits|Deposits\s*(?:&|and)\s*Additions)\s*[:\-]?\s*\+?\$?([\d,]+\.\d{2})`,
		},
	}
	for _, b := range builtins {
		p, err := NewDeclarativeProfile(b)
		if err != nil {
			return nil, err
		}
		r.profiles[b.Name] = p
	}
	for _, c := range custom {
		p, err := NewDeclarativeProfile(c)
		if err != nil {
			return nil, fmt.Errorf("custom parser profile %q: %w", c.Name, err)
		}
		r.profiles[c.Name] = p
	}
	return r, nil
}

// Get returns a profile by name.
func (r *Registry) Get(name string) (Profile, bool) {
	p, ok := r.profiles[name]
	return p, ok
}

// Fingerprint matches layoutText against configured accounts using MatchKeywords + Last4.
func Fingerprint(accounts []model.Account, layoutText string) (model.Account, bool) {
	lower := strings.ToLower(layoutText)
	var best model.Account
	bestScore := 0
	for _, acct := range accounts {
		if acct.Last4 != "" && !strings.Contains(layoutText, acct.Last4) {
			continue
		}
		matchedAll := true
		score := 0
		if acct.Last4 != "" {
			score += 2
		}
		for _, kw := range acct.MatchKeywords {
			if kw == "" {
				continue
			}
			if !strings.Contains(lower, strings.ToLower(kw)) {
				matchedAll = false
				break
			}
			score++
		}
		if matchedAll && score > bestScore {
			bestScore = score
			best = acct
		}
	}
	return best, bestScore > 0
}

// DeclarativeProfile implements Profile from regex rules in config.yaml.
type DeclarativeProfile struct {
	cfg           config.ParserConfig
	closingDateRe *regexp.Regexp
	rowRe         *regexp.Regexp
	begBalRe      *regexp.Regexp
	endBalRe      *regexp.Regexp
	debitsRe      *regexp.Regexp
	creditsRe     *regexp.Regexp
}

// NewDeclarativeProfile compiles a ParserConfig.
func NewDeclarativeProfile(cfg config.ParserConfig) (*DeclarativeProfile, error) {
	var err error
	p := &DeclarativeProfile{cfg: cfg}
	if p.closingDateRe, err = regexp.Compile(cfg.ClosingDateRegex); err != nil {
		return nil, fmt.Errorf("closing_date_regex: %w", err)
	}
	if p.rowRe, err = regexp.Compile(cfg.RowRegex); err != nil {
		return nil, fmt.Errorf("row_regex: %w", err)
	}
	if cfg.BeginningBalanceRegex != "" {
		if p.begBalRe, err = regexp.Compile(cfg.BeginningBalanceRegex); err != nil {
			return nil, fmt.Errorf("beginning_balance_regex: %w", err)
		}
	}
	if cfg.EndingBalanceRegex != "" {
		if p.endBalRe, err = regexp.Compile(cfg.EndingBalanceRegex); err != nil {
			return nil, fmt.Errorf("ending_balance_regex: %w", err)
		}
	}
	if cfg.TotalDebitsRegex != "" {
		if p.debitsRe, err = regexp.Compile(cfg.TotalDebitsRegex); err != nil {
			return nil, fmt.Errorf("total_debits_regex: %w", err)
		}
	}
	if cfg.TotalCreditsRegex != "" {
		if p.creditsRe, err = regexp.Compile(cfg.TotalCreditsRegex); err != nil {
			return nil, fmt.Errorf("total_credits_regex: %w", err)
		}
	}
	return p, nil
}

func (p *DeclarativeProfile) Name() string { return p.cfg.Name }

func (p *DeclarativeProfile) Parse(account model.Account, layoutText string) (*ParsedStatement, error) {
	m := p.closingDateRe.FindStringSubmatch(layoutText)
	if len(m) < 2 {
		return nil, fmt.Errorf("closing date not found in statement for account %s", account.Slug)
	}
	closingTime, err := parseFlexibleDate(m[1], p.cfg.ClosingDateLayout, time.Now().UTC())
	if err != nil {
		return nil, fmt.Errorf("parse closing date %q: %w", m[1], err)
	}
	closingDate := closingTime.Format("2006-01-02")
	stmtMonth := closingTime.Format("2006-01")
	stmtID := fmt.Sprintf("%s_%s", account.Slug, stmtMonth)

	totals := model.StatementTotals{
		BeginningBalanceCents: matchOptionalCents(p.begBalRe, layoutText),
		EndingBalanceCents:    matchOptionalCents(p.endBalRe, layoutText),
		TotalDebitsCents:      matchOptionalCents(p.debitsRe, layoutText),
		TotalCreditsCents:     matchOptionalCents(p.creditsRe, layoutText),
	}

	var txs []model.Transaction
	lines := strings.Split(layoutText, "\n")
	for idx, line := range lines {
		rm := p.rowRe.FindStringSubmatch(line)
		if len(rm) < 4 {
			continue
		}
		rawDate := strings.TrimSpace(rm[1])
		desc := collapseSpaces(rm[2])
		rawAmt := strings.TrimSpace(rm[3])
		if isSummaryNoise(desc) {
			continue
		}
		txTime, err := parseFlexibleDate(rawDate, p.cfg.DateLayout, closingTime)
		if err != nil {
			continue
		}
		cents, err := parseAmountCents(rawAmt)
		if err != nil {
			continue
		}
		// Normalize sign convention: negative = outflow/spend, positive = inflow/credit/refund.
		switch p.cfg.SignMode {
		case "cc_positive_is_spend":
			cents = -cents
		case "signed":
			// already signed
		}

		txID := stableTxID(stmtID, txTime.Format("2006-01-02"), desc, cents, idx)
		txs = append(txs, model.Transaction{
			ID:          txID,
			StatementID: stmtID,
			AccountSlug: account.Slug,
			Date:        txTime.Format("2006-01-02"),
			Description: desc,
			MerchantKey: NormalizeMerchant(desc),
			AmountCents: cents,
		})
	}
	if len(txs) == 0 {
		return nil, fmt.Errorf("no transactions extracted for account %s", account.Slug)
	}

	recon := Reconcile(account.Type, txs, totals)
	return &ParsedStatement{
		Account:        account,
		StatementMonth: stmtMonth,
		ClosingDate:    closingDate,
		Totals:         totals,
		Reconciliation: recon,
		Transactions:   txs,
	}, nil
}

// Reconcile checks parsed transaction sums against printed statement control totals to the penny.
func Reconcile(acctType model.AccountType, txs []model.Transaction, totals model.StatementTotals) model.ReconciliationResult {
	var parsedDebits, parsedCredits int64
	for _, tx := range txs {
		if tx.AmountCents < 0 {
			parsedDebits += -tx.AmountCents
		} else {
			parsedCredits += tx.AmountCents
		}
	}
	res := model.ReconciliationResult{
		Passed:             true,
		ParsedDebitsCents:  parsedDebits,
		ParsedCreditsCents: parsedCredits,
	}

	var issues []string
	checkedAny := false
	if totals.TotalDebitsCents != nil {
		checkedAny = true
		res.DebitDiffCents = parsedDebits - *totals.TotalDebitsCents
		if res.DebitDiffCents != 0 {
			res.Passed = false
			issues = append(issues, fmt.Sprintf("debits mismatch: parsed %s vs statement %s (diff %s)",
				FormatCents(parsedDebits), FormatCents(*totals.TotalDebitsCents), FormatSignedCents(res.DebitDiffCents)))
		}
	}
	if totals.TotalCreditsCents != nil {
		checkedAny = true
		res.CreditDiffCents = parsedCredits - *totals.TotalCreditsCents
		if res.CreditDiffCents != 0 {
			res.Passed = false
			issues = append(issues, fmt.Sprintf("credits mismatch: parsed %s vs statement %s (diff %s)",
				FormatCents(parsedCredits), FormatCents(*totals.TotalCreditsCents), FormatSignedCents(res.CreditDiffCents)))
		}
	}
	if totals.BeginningBalanceCents != nil && totals.EndingBalanceCents != nil {
		checkedAny = true
		var expectedEnd int64
		if acctType == model.AccountCreditCard {
			// Credit card balance increases with purchases (debits) and decreases with payments/credits.
			expectedEnd = *totals.BeginningBalanceCents + parsedDebits - parsedCredits
		} else {
			// Checking/savings balance increases with deposits (credits) and decreases with withdrawals (debits).
			expectedEnd = *totals.BeginningBalanceCents + parsedCredits - parsedDebits
		}
		res.BalanceDiffCents = expectedEnd - *totals.EndingBalanceCents
		if res.BalanceDiffCents != 0 {
			res.Passed = false
			issues = append(issues, fmt.Sprintf("ending balance mismatch: expected %s vs statement %s (diff %s)",
				FormatCents(expectedEnd), FormatCents(*totals.EndingBalanceCents), FormatSignedCents(res.BalanceDiffCents)))
		}
	}

	if !checkedAny {
		res.Passed = false
		res.Message = "statement control totals not found; cannot verify reconciliation"
		return res
	}
	if res.Passed {
		res.Message = "Reconciled to the penny ($0.00 diff)"
	} else {
		res.Message = strings.Join(issues, "; ")
	}
	return res
}

func matchOptionalCents(re *regexp.Regexp, text string) *int64 {
	if re == nil {
		return nil
	}
	m := re.FindStringSubmatch(text)
	if len(m) < 2 {
		return nil
	}
	c, err := parseAmountCents(m[1])
	if err != nil {
		return nil
	}
	if c < 0 {
		c = -c
	}
	return &c
}

func parseAmountCents(s string) (int64, error) {
	clean := strings.TrimSpace(s)
	neg := false
	if strings.HasPrefix(clean, "-") {
		neg = true
		clean = strings.TrimPrefix(clean, "-")
	} else if strings.HasPrefix(clean, "+") {
		clean = strings.TrimPrefix(clean, "+")
	}
	clean = strings.ReplaceAll(clean, "$", "")
	clean = strings.ReplaceAll(clean, ",", "")
	clean = strings.TrimSpace(clean)
	f, err := strconv.ParseFloat(clean, 64)
	if err != nil {
		return 0, err
	}
	cents := int64(math.Round(f * 100))
	if neg {
		cents = -cents
	}
	return cents, nil
}

func parseFlexibleDate(s string, layout string, closingRef time.Time) (time.Time, error) {
	s = strings.TrimSpace(s)
	if layout != "" && layout != "auto" {
		return time.Parse(layout, s)
	}
	for _, l := range []string{"2006-01-02", "01/02/2006", "1/2/2006"} {
		if t, err := time.Parse(l, s); err == nil {
			return t, nil
		}
	}
	// MM/DD without year: infer year from statement closing date (handle Dec/Jan rollover).
	if t, err := time.Parse("01/02", s); err == nil {
		year := closingRef.Year()
		candidate := time.Date(year, t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
		if candidate.After(closingRef.AddDate(0, 0, 10)) {
			candidate = candidate.AddDate(-1, 0, 0)
		}
		return candidate, nil
	}
	return time.Time{}, fmt.Errorf("unrecognized date format: %s", s)
}

func collapseSpaces(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func isSummaryNoise(desc string) bool {
	u := strings.ToUpper(desc)
	for _, skip := range []string{"TOTAL ", "PREVIOUS BALANCE", "NEW BALANCE", "BEGINNING BALANCE", "ENDING BALANCE"} {
		if strings.HasPrefix(u, skip) {
			return true
		}
	}
	return false
}

var (
	trailingStoreRe = regexp.MustCompile(`\s+(?:#\d+|\*\d+|\d{3,})\b.*$`)
	trailingStateRe = regexp.MustCompile(`\s+[A-Z]{2}\s*$`)
	cardPrefixRe    = regexp.MustCompile(`^(?:SQ \*|TST\* |SP |POS DEBIT |DEBIT CARD PURCHASE - )`)
)

// NormalizeMerchant turns noisy bank descriptions into a clean merchant key for rule matching & grouping.
func NormalizeMerchant(desc string) string {
	s := strings.ToUpper(collapseSpaces(desc))
	s = cardPrefixRe.ReplaceAllString(s, "")
	s = trailingStoreRe.ReplaceAllString(s, "")
	s = trailingStateRe.ReplaceAllString(s, "")
	s = strings.TrimSpace(s)
	if s == "" {
		return strings.ToUpper(collapseSpaces(desc))
	}
	return s
}

func stableTxID(stmtID, date, desc string, amountCents int64, lineIdx int) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s|%s|%s|%d|%d", stmtID, date, desc, amountCents, lineIdx)))
	return "tx-" + hex.EncodeToString(sum[:8])
}

// FormatCents formats an absolute integer cents value as "$1,234.56".
func FormatCents(cents int64) string {
	neg := cents < 0
	if neg {
		cents = -cents
	}
	dollars := cents / 100
	rem := cents % 100
	dStr := fmt.Sprintf("%d", dollars)
	var b strings.Builder
	if neg {
		b.WriteByte('-')
	}
	b.WriteByte('$')
	for i, ch := range dStr {
		if i > 0 && (len(dStr)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteRune(ch)
	}
	fmt.Fprintf(&b, ".%02d", rem)
	return b.String()
}

// FormatSignedCents formats cents with an explicit +/- sign.
func FormatSignedCents(cents int64) string {
	if cents > 0 {
		return "+" + FormatCents(cents)
	}
	return FormatCents(cents)
}
