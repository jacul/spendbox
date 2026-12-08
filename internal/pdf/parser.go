package pdf

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"spendbox/internal/config"
	"spendbox/internal/model"
)

// ErrParserUnavailable indicates a transient parser backend outage (e.g., local LLM host asleep).
// Callers should defer the PDF in Inbox rather than moving it to NeedsReview.
var ErrParserUnavailable = errors.New("parser backend temporarily unavailable")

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

// ContextProfile is an optional extension of Profile that accepts a context (e.g. for local LLM calls).
type ContextProfile interface {
	Profile
	ParseContext(ctx context.Context, account model.Account, layoutText string) (*ParsedStatement, error)
}

// ProfileSynthesizer asks a local LLM to synthesize a reusable declarative ParserConfig
// from a verified statement so future PDFs from the same bank parse deterministically (~40ms)
// without calling the LLM again.
type ProfileSynthesizer interface {
	SynthesizeProfile(ctx context.Context, account model.Account, layoutText string, verified *ParsedStatement) (config.ParserConfig, error)
}

// ParseWithContext invokes ParseContext if supported by p, otherwise falls back to Parse.
func ParseWithContext(ctx context.Context, p Profile, account model.Account, layoutText string) (*ParsedStatement, error) {
	if cp, ok := p.(ContextProfile); ok {
		return cp.ParseContext(ctx, account, layoutText)
	}
	return p.Parse(account, layoutText)
}

// Registry holds built-in, auto-learned, and YAML-configured declarative parser profiles.
// It is safe for concurrent use by background parser synthesis and Inbox scanning.
type Registry struct {
	mu       sync.RWMutex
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
			RowRegex:              `^\s*(\d{4}-\d{2}-\d{2}|\d{2}/\d{2}/\d{4}|\d{2}/\d{2})\s{2,}(.+?)\s{2,}(-?\$?[\d,]*\.\d{2})\s*$`,
			DateLayout:            "auto",
			SignMode:              "cc_positive_is_spend",
			BeginningBalanceRegex: `(?i)(?:Previous\s+Balance|Beginning\s+Balance)\s*[:\-]?\s*(-?\$?[\d,]*\.\d{2})`,
			EndingBalanceRegex:    `(?i)(?:New\s+Balance|Ending\s+Balance)\s*[:\-]?\s*(-?\$?[\d,]*\.\d{2})`,
			TotalDebitsRegex:      `(?i)(?:Total\s+Purchases|Purchases|Total\s+Debits|New\s+Charges)\s*[:\-]?\s*\$?([\d,]+\.\d{2})`,
			TotalCreditsRegex:     `(?i)(?:Payments\s*(?:&|and)\s*Credits|Total\s+Credits|Payments/Credits)\s*[:\-]?\s*-?\$?([\d,]+\.\d{2})`,
		},
		{
			Name:                  "standard_checking",
			AccountType:           "checking",
			ClosingDateRegex:      `(?i)(?:Statement\s+Closing\s+Date|Statement\s+Period\s+End|Closing\s+Date|Statement\s+Date)\s*[:\-]?\s*(\d{4}-\d{2}-\d{2}|\d{2}/\d{2}/\d{4})`,
			ClosingDateLayout:     "auto",
			RowRegex:              `^\s*(\d{4}-\d{2}-\d{2}|\d{2}/\d{2}/\d{4}|\d{2}/\d{2})\s{2,}(.+?)\s{2,}([+\-]?\$?[\d,]*\.\d{2})\s*$`,
			DateLayout:            "auto",
			SignMode:              "signed",
			BeginningBalanceRegex: `(?i)(?:Beginning\s+Balance|Opening\s+Balance)\s*[:\-]?\s*(-?\$?[\d,]*\.\d{2})`,
			EndingBalanceRegex:    `(?i)(?:Ending\s+Balance|Closing\s+Balance)\s*[:\-]?\s*(-?\$?[\d,]*\.\d{2})`,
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
	r.mu.RLock()
	defer r.mu.RUnlock()
	p, ok := r.profiles[name]
	return p, ok
}

// Register adds or replaces a named parser profile in the registry.
func (r *Registry) Register(p Profile) {
	if p == nil || p.Name() == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.profiles[p.Name()] = p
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

type compiledSection struct {
	cfg     config.ParserSection
	startRe *regexp.Regexp
	endRe   *regexp.Regexp
	rowRe   *regexp.Regexp
}

// DeclarativeProfile implements Profile from regex rules in config.yaml.
type DeclarativeProfile struct {
	cfg           config.ParserConfig
	blockStartRe  *regexp.Regexp
	blockEndRe    *regexp.Regexp
	closingDateRe *regexp.Regexp
	rowRe         *regexp.Regexp
	begBalRe      *regexp.Regexp
	endBalRe      *regexp.Regexp
	debitsRes     []*regexp.Regexp
	creditsRes    []*regexp.Regexp
	sections      []compiledSection
}

// NewDeclarativeProfile compiles a ParserConfig.
func NewDeclarativeProfile(cfg config.ParserConfig) (*DeclarativeProfile, error) {
	var err error
	p := &DeclarativeProfile{cfg: cfg}
	if cfg.BlockStartRegex != "" {
		if p.blockStartRe, err = regexp.Compile(cfg.BlockStartRegex); err != nil {
			return nil, fmt.Errorf("block_start_regex: %w", err)
		}
	}
	if cfg.BlockEndRegex != "" {
		if p.blockEndRe, err = regexp.Compile(cfg.BlockEndRegex); err != nil {
			return nil, fmt.Errorf("block_end_regex: %w", err)
		}
	}
	if p.closingDateRe, err = regexp.Compile(cfg.ClosingDateRegex); err != nil {
		return nil, fmt.Errorf("closing_date_regex: %w", err)
	}
	if cfg.RowRegex != "" {
		if p.rowRe, err = regexp.Compile(cfg.RowRegex); err != nil {
			return nil, fmt.Errorf("row_regex: %w", err)
		}
	} else if len(cfg.Sections) == 0 {
		return nil, fmt.Errorf("row_regex is required when sections is empty")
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
		re, err := regexp.Compile(cfg.TotalDebitsRegex)
		if err != nil {
			return nil, fmt.Errorf("total_debits_regex: %w", err)
		}
		p.debitsRes = append(p.debitsRes, re)
	}
	for i, pat := range cfg.TotalDebitsRegexes {
		re, err := regexp.Compile(pat)
		if err != nil {
			return nil, fmt.Errorf("total_debits_regexes[%d]: %w", i, err)
		}
		p.debitsRes = append(p.debitsRes, re)
	}
	if cfg.TotalCreditsRegex != "" {
		re, err := regexp.Compile(cfg.TotalCreditsRegex)
		if err != nil {
			return nil, fmt.Errorf("total_credits_regex: %w", err)
		}
		p.creditsRes = append(p.creditsRes, re)
	}
	for i, pat := range cfg.TotalCreditsRegexes {
		re, err := regexp.Compile(pat)
		if err != nil {
			return nil, fmt.Errorf("total_credits_regexes[%d]: %w", i, err)
		}
		p.creditsRes = append(p.creditsRes, re)
	}
	for i, sec := range cfg.Sections {
		cs := compiledSection{cfg: sec}
		if cs.startRe, err = regexp.Compile(sec.StartRegex); err != nil {
			return nil, fmt.Errorf("sections[%d] (%s) start_regex: %w", i, sec.Name, err)
		}
		if sec.EndRegex != "" {
			if cs.endRe, err = regexp.Compile(sec.EndRegex); err != nil {
				return nil, fmt.Errorf("sections[%d] (%s) end_regex: %w", i, sec.Name, err)
			}
		}
		if sec.RowRegex != "" {
			if cs.rowRe, err = regexp.Compile(sec.RowRegex); err != nil {
				return nil, fmt.Errorf("sections[%d] (%s) row_regex: %w", i, sec.Name, err)
			}
		} else if p.rowRe != nil {
			cs.rowRe = p.rowRe
		} else {
			return nil, fmt.Errorf("sections[%d] (%s) missing row_regex", i, sec.Name)
		}
		p.sections = append(p.sections, cs)
	}
	return p, nil
}

func (p *DeclarativeProfile) Name() string { return p.cfg.Name }

func (p *DeclarativeProfile) sliceBlock(layoutText string) string {
	text := layoutText
	if p.blockStartRe != nil {
		if loc := p.blockStartRe.FindStringIndex(text); loc != nil {
			text = text[loc[0]:]
		}
	}
	if p.blockEndRe != nil {
		if loc := p.blockEndRe.FindStringIndex(text); loc != nil {
			text = text[:loc[0]]
		}
	}
	return text
}

func (p *DeclarativeProfile) Parse(account model.Account, layoutText string) (*ParsedStatement, error) {
	// Closing date often appears in page 1 document header (before account block).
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

	scopedText := p.sliceBlock(layoutText)

	totals := model.StatementTotals{
		BeginningBalanceCents: matchSignedOptionalCents(p.begBalRe, scopedText),
		EndingBalanceCents:    matchSignedOptionalCents(p.endBalRe, scopedText),
		TotalDebitsCents:      matchSumOptionalCents(p.debitsRes, scopedText),
		TotalCreditsCents:     matchSumOptionalCents(p.creditsRes, scopedText),
	}

	var txs []model.Transaction
	lines := strings.Split(scopedText, "\n")
	if len(p.sections) > 0 {
		var active *compiledSection
		pendingDate := ""
		pendingTTL := 0
		for idx, line := range lines {
			// Check section end first; do not skip startRe check so a section whose end_regex
			// matches the next section's header line seamlessly transitions into the next section.
			if active != nil && active.endRe != nil && active.endRe.MatchString(line) {
				active = nil
				pendingDate = ""
				pendingTTL = 0
			}
			// Check if a new (or continued) section starts on this line.
			matchedStart := false
			for i := range p.sections {
				if p.sections[i].startRe.MatchString(line) {
					active = &p.sections[i]
					pendingDate = ""
					pendingTTL = 0
					matchedStart = true
					break
				}
			}
			if matchedStart || active == nil {
				continue
			}
			signMode := active.cfg.SignMode
			if signMode == "" {
				signMode = p.cfg.SignMode
			}
			if tx, ok := extractRowTx(active.rowRe, line, idx, stmtID, account.Slug, p.cfg.DateLayout, signMode, active.cfg.DescPrefix, closingTime); ok {
				txs = append(txs, tx)
				pendingDate = ""
				pendingTTL = 0
				continue
			}
			// Handle pdftotext -layout splitting a row's date onto its own line before a page break
			// (sometimes separated by an invisible *end*... PDF marker line).
			trimmed := strings.TrimSpace(line)
			if trimmed == "" || layoutMarkerRe.MatchString(trimmed) {
				continue
			}
			if bareDateLineRe.MatchString(trimmed) {
				pendingDate = trimmed
				pendingTTL = 3
				continue
			}
			if pendingDate != "" {
				joined := pendingDate + "  " + strings.TrimLeft(line, " \t")
				if tx, ok := extractRowTx(active.rowRe, joined, idx, stmtID, account.Slug, p.cfg.DateLayout, signMode, active.cfg.DescPrefix, closingTime); ok {
					txs = append(txs, tx)
					pendingDate = ""
					pendingTTL = 0
					continue
				}
				pendingTTL--
				if pendingTTL <= 0 {
					pendingDate = ""
				}
			}
		}
	} else {
		pendingDate := ""
		pendingTTL := 0
		for idx, line := range lines {
			if tx, ok := extractRowTx(p.rowRe, line, idx, stmtID, account.Slug, p.cfg.DateLayout, p.cfg.SignMode, "", closingTime); ok {
				txs = append(txs, tx)
				pendingDate = ""
				pendingTTL = 0
				continue
			}
			trimmed := strings.TrimSpace(line)
			if trimmed == "" || layoutMarkerRe.MatchString(trimmed) {
				continue
			}
			if bareDateLineRe.MatchString(trimmed) {
				pendingDate = trimmed
				pendingTTL = 3
				continue
			}
			if pendingDate != "" {
				joined := pendingDate + "  " + strings.TrimLeft(line, " \t")
				if tx, ok := extractRowTx(p.rowRe, joined, idx, stmtID, account.Slug, p.cfg.DateLayout, p.cfg.SignMode, "", closingTime); ok {
					txs = append(txs, tx)
					pendingDate = ""
					pendingTTL = 0
					continue
				}
				pendingTTL--
				if pendingTTL <= 0 {
					pendingDate = ""
				}
			}
		}
	}

	recon := Reconcile(account.Type, txs, totals)
	if len(txs) == 0 && !recon.Passed {
		return nil, fmt.Errorf("no transactions extracted for account %s", account.Slug)
	}
	return &ParsedStatement{
		Account:        account,
		StatementMonth: stmtMonth,
		ClosingDate:    closingDate,
		Totals:         totals,
		Reconciliation: recon,
		Transactions:   txs,
	}, nil
}

func extractRowTx(re *regexp.Regexp, line string, idx int, stmtID, acctSlug, dateLayout, signMode, descPrefix string, closingTime time.Time) (model.Transaction, bool) {
	rm := re.FindStringSubmatch(line)
	if len(rm) < 4 {
		return model.Transaction{}, false
	}
	rawDate, rawDesc, rawAmt := rm[1], rm[2], rm[3]
	if i := re.SubexpIndex("date"); i > 0 && i < len(rm) {
		rawDate = rm[i]
	}
	if i := re.SubexpIndex("desc"); i > 0 && i < len(rm) {
		rawDesc = rm[i]
	}
	if i := re.SubexpIndex("amount"); i > 0 && i < len(rm) {
		rawAmt = rm[i]
	}
	rawDate = strings.TrimSpace(rawDate)
	desc := collapseSpaces(rawDesc)
	if descPrefix != "" {
		desc = collapseSpaces(descPrefix + desc)
	}
	rawAmt = strings.TrimSpace(rawAmt)
	if desc == "" || isSummaryNoise(desc) {
		return model.Transaction{}, false
	}
	txTime, err := parseFlexibleDate(rawDate, dateLayout, closingTime)
	if err != nil {
		return model.Transaction{}, false
	}
	cents, err := parseAmountCents(rawAmt)
	if err != nil {
		return model.Transaction{}, false
	}
	// Normalize sign convention: negative = outflow/spend, positive = inflow/credit/refund.
	switch signMode {
	case "cc_positive_is_spend":
		cents = -cents
	case "debit":
		if cents > 0 {
			cents = -cents
		}
	case "credit":
		if cents < 0 {
			cents = -cents
		}
	case "signed":
		// already signed
	}
	txID := stableTxID(stmtID, txTime.Format("2006-01-02"), desc, cents, idx)
	return model.Transaction{
		ID:          txID,
		StatementID: stmtID,
		AccountSlug: acctSlug,
		Date:        txTime.Format("2006-01-02"),
		Description: desc,
		MerchantKey: NormalizeMerchant(desc),
		AmountCents: cents,
	}, true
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
	if totals.TotalDebitsCents != nil {
		res.DebitDiffCents = parsedDebits - *totals.TotalDebitsCents
	}
	if totals.TotalCreditsCents != nil {
		res.CreditDiffCents = parsedCredits - *totals.TotalCreditsCents
	}
	hasBalances := totals.BeginningBalanceCents != nil && totals.EndingBalanceCents != nil
	hasSectionTotals := totals.TotalDebitsCents != nil && totals.TotalCreditsCents != nil
	if hasBalances {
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

	// Some issuers net a credit-section reversal (e.g. a positive clawback inside Payments & Credits)
	// or a debit-section refund into printed section subtotals. When every gross row is extracted
	// accurately, both parsedDebits and parsedCredits exceed printed section totals by the exact same
	// positive netted amount while the ending balance reconciles to $0.00. Only accept this when a
	// specific transaction of exactly that amount exists, and flag it with a warning.
	nettedReversal := hasBalances && hasSectionTotals &&
		res.BalanceDiffCents == 0 &&
		res.DebitDiffCents > 0 &&
		res.DebitDiffCents == res.CreditDiffCents &&
		hasTxWithAbsAmount(txs, res.DebitDiffCents)

	if !nettedReversal {
		if totals.TotalDebitsCents != nil && res.DebitDiffCents != 0 {
			res.Passed = false
			issues = append(issues, fmt.Sprintf("debits mismatch: parsed %s vs statement %s (diff %s)",
				FormatCents(parsedDebits), FormatCents(*totals.TotalDebitsCents), FormatSignedCents(res.DebitDiffCents)))
		}
		if totals.TotalCreditsCents != nil && res.CreditDiffCents != 0 {
			res.Passed = false
			issues = append(issues, fmt.Sprintf("credits mismatch: parsed %s vs statement %s (diff %s)",
				FormatCents(parsedCredits), FormatCents(*totals.TotalCreditsCents), FormatSignedCents(res.CreditDiffCents)))
		}
	}

	// A single control (e.g. only a debits subtotal) leaves the other side unverified.
	if !hasBalances && !hasSectionTotals {
		res.Passed = false
		res.Message = "insufficient statement control totals (need beginning+ending balance or both debit and credit totals)"
		return res
	}
	if res.Passed {
		if nettedReversal {
			res.Warning = fmt.Sprintf("section subtotals net a %s reversal/refund; verify it on the statement", FormatCents(res.DebitDiffCents))
			res.Message = fmt.Sprintf("Reconciled to the penny ($0.00 balance diff; %s netted reversal/refund)", FormatCents(res.DebitDiffCents))
		} else {
			res.Message = "Reconciled to the penny ($0.00 diff)"
		}
	} else {
		res.Message = strings.Join(issues, "; ")
	}
	return res
}

func hasTxWithAbsAmount(txs []model.Transaction, cents int64) bool {
	for _, tx := range txs {
		if tx.AmountCents == cents || tx.AmountCents == -cents {
			return true
		}
	}
	return false
}

func matchSignedOptionalCents(re *regexp.Regexp, text string) *int64 {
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
	return &c
}

func matchOptionalCents(re *regexp.Regexp, text string) *int64 {
	v := matchSignedOptionalCents(re, text)
	if v == nil {
		return nil
	}
	c := *v
	if c < 0 {
		c = -c
	}
	return &c
}

func matchSumOptionalCents(res []*regexp.Regexp, text string) *int64 {
	var sum int64
	matched := false
	for _, re := range res {
		if v := matchOptionalCents(re, text); v != nil {
			sum += *v
			matched = true
		}
	}
	if !matched {
		return nil
	}
	return &sum
}

func parseAmountCents(s string) (int64, error) {
	clean := strings.TrimSpace(s)
	neg := false
	if strings.HasSuffix(strings.ToUpper(clean), "CR") {
		neg = true
		clean = strings.TrimSpace(clean[:len(clean)-2])
	}
	if strings.HasSuffix(clean, "-") {
		neg = true
		clean = strings.TrimSuffix(clean, "-")
	}
	if strings.HasPrefix(clean, "-") {
		neg = true
		clean = strings.TrimPrefix(clean, "-")
	} else if strings.HasPrefix(clean, "+") {
		clean = strings.TrimPrefix(clean, "+")
	}
	clean = strings.ReplaceAll(clean, "$", "")
	clean = strings.TrimSpace(clean)
	if strings.HasPrefix(clean, "-") { // e.g. "$-5.00"
		neg = true
		clean = strings.TrimSpace(strings.TrimPrefix(clean, "-"))
	}
	// Strict integer parse (no floats): rejects NaN/Inf/exponents and absurd magnitudes.
	m := amountTokenRe.FindStringSubmatch(clean)
	if m == nil {
		return 0, fmt.Errorf("invalid amount %q", s)
	}
	intPart := strings.ReplaceAll(m[1], ",", "")
	frac := m[2]
	if intPart == "" && frac == "" {
		return 0, fmt.Errorf("invalid amount %q", s)
	}
	if len(intPart) > 11 {
		return 0, fmt.Errorf("amount out of range %q", s)
	}
	var dollars int64
	if intPart != "" {
		v, err := strconv.ParseInt(intPart, 10, 64)
		if err != nil {
			return 0, err
		}
		dollars = v
	}
	var cents int64
	switch len(frac) {
	case 1:
		cents = int64(frac[0]-'0') * 10
	case 2:
		cents = int64(frac[0]-'0')*10 + int64(frac[1]-'0')
	}
	total := dollars*100 + cents
	if neg {
		total = -total
	}
	return total, nil
}

var amountTokenRe = regexp.MustCompile(`^([\d,]*)(?:\.(\d{1,2}))?$`)

func parseFlexibleDate(s string, layout string, closingRef time.Time) (time.Time, error) {
	s = strings.TrimSpace(s)
	if layout != "" && layout != "auto" {
		return time.Parse(layout, s)
	}
	for _, l := range []string{
		"2006-01-02",
		"01/02/2006",
		"1/2/2006",
		"01/02/06",
		"1/2/06",
		"01-02-2006",
		"1-2-2006",
		"01-02-06",
		"1-2-06",
		"January 2, 2006",
		"Jan 2, 2006",
	} {
		if t, err := time.Parse(l, s); err == nil {
			return t, nil
		}
	}
	// Month/Day without year: infer year from statement closing date (handle Dec/Jan rollover).
	for _, l := range []string{"01/02", "1/2", "Jan 2", "Jan 02"} {
		if t, err := time.Parse(l, s); err == nil {
			year := closingRef.Year()
			candidate := time.Date(year, t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
			if candidate.After(closingRef.AddDate(0, 0, 10)) {
				candidate = candidate.AddDate(-1, 0, 0)
			}
			return candidate, nil
		}
	}
	return time.Time{}, fmt.Errorf("unrecognized date format: %s", s)
}

func collapseSpaces(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

var (
	bareDateLineRe = regexp.MustCompile(`^(?:\d{4}-\d{2}-\d{2}|\d{1,2}/\d{1,2}(?:/\d{2,4})?)$`)
	layoutMarkerRe = regexp.MustCompile(`(?i)^\*(?:start|end)\*`)
)

func isSummaryNoise(desc string) bool {
	u := strings.ToUpper(desc)
	for _, skip := range []string{
		"TOTAL PURCHASES", "TOTAL PAYMENTS", "TOTAL CREDITS", "TOTAL DEBITS",
		"TOTAL DEPOSITS", "TOTAL WITHDRAWALS", "TOTAL FEES", "TOTAL INTEREST",
		"TOTAL CHECKS", "TOTAL NEW CHARGES", "TOTAL ELECTRONIC", "TOTAL ATM",
		"TOTAL OTHER", "TOTAL ACTIVITY", "TOTAL FOR THIS PERIOD",
		"PREVIOUS BALANCE", "NEW BALANCE", "BEGINNING BALANCE", "ENDING BALANCE",
	} {
		if strings.HasPrefix(u, skip) {
			return true
		}
	}
	return false
}

// NormalizeMerchant turns noisy bank descriptions into a clean merchant key for rule matching & grouping.
func NormalizeMerchant(desc string) string {
	return model.NormalizeMerchant(desc)
}

// ParseFlexibleDate parses common bank date formats, inferring year from closingRef when absent.
func ParseFlexibleDate(s string, layout string, closingRef time.Time) (time.Time, error) {
	return parseFlexibleDate(s, layout, closingRef)
}

// StableTxID produces a deterministic transaction ID for a statement row.
func StableTxID(stmtID, date, desc string, amountCents int64, lineIdx int) string {
	return stableTxID(stmtID, date, desc, amountCents, lineIdx)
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
