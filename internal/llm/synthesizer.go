package llm

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"

	"spendbox/internal/config"
	"spendbox/internal/model"
	"spendbox/internal/pdf"
)

// Synthesizer generates and penny-verifies reusable declarative YAML parser profiles
// (config.ParserConfig) from a statement that was just parsed & verified by the local LLM.
type Synthesizer struct {
	client *Client
}

// NewSynthesizer creates a local-LLM declarative parser profile synthesizer.
func NewSynthesizer(client *Client) *Synthesizer {
	return &Synthesizer{client: client}
}

// SynthesizeProfileSystemPrompt instructs the local LLM to emit a general, Go-RE2-compatible
// declarative ParserConfig that works across all future months of the same bank template.
const SynthesizeProfileSystemPrompt = `You synthesize a reusable declarative bank-statement parser (Go RE2 regex rules) from extracted "pdftotext -layout" text and a verified target parse.
Return ONLY valid JSON matching the schema.

STRICT RULES:
1. Go RE2 syntax ONLY: NEVER use lookaheads (?=...), (?!...), lookbehinds (?<=...), (?<!...), or backreferences (\1).
2. Generalize for ALL future months of this bank: NEVER hardcode a specific year (like 2026), specific dollar amount, merchant name, or account number in any regex. Use general patterns like \d{2}/\d{2}, [\d,]*\.\d{2}, 20\d\d.
3. ALWAYS leave block_start_regex and block_end_regex as empty strings "" (only set them if a single PDF combines multiple different bank accounts on different pages).
4. closing_date_regex MUST contain exactly one capturing group (...) capturing the statement closing date (e.g. 2026-03-31, 03/31/2026, 03/31/26, or March 31, 2026). Set closing_date_layout and date_layout to "auto".
5. pdftotext -layout indents lines with leading spaces: ALWAYS put \s* right after ^ in every anchored regex (start_regex, end_regex, row_regex, and balance/total regexes).
6. Balance and section-total regexes (beginning_balance_regex, ending_balance_regex, total_debits_regexes, total_credits_regexes) MUST use (?im) and capture the dollar number (including optional leading - and $) in group 1, e.g. (?im)^\s*New\s+Balance\s+(-?\$?[\d,]*\.\d{2})\s*$.
7. Every row_regex MUST capture date, description, and amount using named groups (?P<date>...), (?P<desc>...), (?P<amount>...) — e.g. ^\s*(?P<date>\d{2}/\d{2})\s{2,}(?P<desc>.+?)\s{2,}(?P<amount>-?\$?[\d,]*\.\d{2})\s*$.
8. sign_mode options:
   - "cc_positive_is_spend": credit card where purchases are printed positive (45.00) and payments/credits are negative (-45.00).
   - "signed": checking/savings where deposits are positive (+100.00) and withdrawals are negative (-100.00).
   - "debit": section where every row is an outflow (even if printed without a minus sign).
   - "credit": section where every row is an inflow/deposit.
9. If the statement has separate sections (e.g. Deposits, Checks, Withdrawals, Payments, Purchases), define "sections" with start_regex, end_regex, row_regex, and per-section sign_mode. Otherwise leave "sections" empty and provide top-level "row_regex". Leave desc_prefix as empty string "" for normal merchant sections (ONLY set desc_prefix such as "Check #" when the row's desc capture group is a bare check number like "1042").`

type synthSection struct {
	Name       string `json:"name"`
	StartRegex string `json:"start_regex"`
	EndRegex   string `json:"end_regex"`
	RowRegex   string `json:"row_regex"`
	SignMode   string `json:"sign_mode"`
	DescPrefix string `json:"desc_prefix"`
}

type synthPayload struct {
	BlockStartRegex       string         `json:"block_start_regex"`
	BlockEndRegex         string         `json:"block_end_regex"`
	ClosingDateRegex      string         `json:"closing_date_regex"`
	ClosingDateLayout     string         `json:"closing_date_layout"`
	DateLayout            string         `json:"date_layout"`
	SignMode              string         `json:"sign_mode"`
	BeginningBalanceRegex string         `json:"beginning_balance_regex"`
	EndingBalanceRegex    string         `json:"ending_balance_regex"`
	TotalDebitsRegexes    []string       `json:"total_debits_regexes"`
	TotalCreditsRegexes   []string       `json:"total_credits_regexes"`
	RowRegex              string         `json:"row_regex"`
	Sections              []synthSection `json:"sections"`
}

// SynthesizeProfile asks the local LLM to generate a reusable config.ParserConfig for acct,
// then compiles and verifies it against the full layoutText to the exact penny (and exact
// transaction Date+Amount multiset), with a repair retry on mismatch.
func (s *Synthesizer) SynthesizeProfile(ctx context.Context, acct model.Account, layoutText string, verified *pdf.ParsedStatement) (config.ParserConfig, error) {
	if verified == nil || !verified.Reconciliation.Passed {
		return config.ParserConfig{}, fmt.Errorf("cannot synthesize profile from unverified statement")
	}
	profileName := LearnedProfileName(acct.Slug)
	sample := buildLayoutSample(layoutText, 7500)
	basePrompt := buildSynthUserPrompt(acct, verified, sample)

	maxAttempts := 1 + s.client.cfg.MaxRetries
	if maxAttempts < 2 {
		maxAttempts = 2
	}

	var lastErr error
	var lastJSON string
	for attempt := 0; attempt < maxAttempts; attempt++ {
		if ctx.Err() != nil {
			return config.ParserConfig{}, ctx.Err()
		}
		think := s.client.cfg.Think
		prompt := basePrompt
		if attempt > 0 {
			prompt = fmt.Sprintf("%s\n\nPREVIOUS ATTEMPT FAILED VERIFICATION:\nError: %s\nPrevious JSON:\n%s\n\nFix the regexes/sections so the compiled Go RE2 profile extracts the EXACT closing date, control totals, and every transaction row on the full statement.",
				basePrompt, lastErr.Error(), truncate(lastJSON, 2000))
		}

		var payload synthPayload
		if err := s.client.ChatJSON(ctx, SynthesizeProfileSystemPrompt, prompt, "parser_profile_synthesis", synthJSONSchema, think, &payload); err != nil {
			return config.ParserConfig{}, err
		}
		rawBytes, _ := json.Marshal(payload)
		lastJSON = string(rawBytes)

		pc := payloadToParserConfig(profileName, acct.Type, payload)
		if err := VerifySynthesizedProfile(pc, acct, layoutText, verified); err != nil {
			lastErr = err
			continue
		}
		return pc, nil
	}
	return config.ParserConfig{}, fmt.Errorf("synthesized parser failed verification after %d attempt(s): %w", maxAttempts, lastErr)
}

// LearnedProfileName derives the deterministic profile name saved in config/parsers.yaml for an account slug.
func LearnedProfileName(acctSlug string) string {
	clean := strings.Map(func(r rune) rune {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '_' {
			return r
		}
		return '_'
	}, strings.ToLower(strings.TrimSpace(acctSlug)))
	clean = strings.Trim(clean, "_")
	if clean == "" {
		clean = "account"
	}
	return "auto_" + clean
}

var (
	hardcodedYearRe   = regexp.MustCompile(`\b20[12]\d\b`)
	hardcodedAmountRe = regexp.MustCompile(`\d+\.\d{2}`)
)

// VerifySynthesizedProfile validates regex safety/generality, compiles pc in Go RE2, parses
// the FULL layoutText deterministically, and requires penny-exact reconciliation plus exact
// ClosingDate, StatementMonth, and (Date, AmountCents) multiset equality with verified.
func VerifySynthesizedProfile(pc config.ParserConfig, acct model.Account, layoutText string, verified *pdf.ParsedStatement) error {
	if err := validateSynthesizedRegexes(pc, acct.Last4); err != nil {
		return err
	}
	prof, err := pdf.NewDeclarativeProfile(pc)
	if err != nil {
		return fmt.Errorf("compile regex profile: %w", err)
	}
	got, err := prof.Parse(acct, layoutText)
	if err != nil {
		return fmt.Errorf("parse full statement: %w", err)
	}
	if got.ClosingDate != verified.ClosingDate || got.StatementMonth != verified.StatementMonth {
		return fmt.Errorf("closing date mismatch: got %s (%s), expected %s (%s)",
			got.ClosingDate, got.StatementMonth, verified.ClosingDate, verified.StatementMonth)
	}
	if !got.Reconciliation.Passed {
		return fmt.Errorf("reconciliation failed (extracted %d rows vs expected %d): %s",
			len(got.Transactions), len(verified.Transactions), got.Reconciliation.Message)
	}
	if got.Reconciliation.ParsedDebitsCents != verified.Reconciliation.ParsedDebitsCents ||
		got.Reconciliation.ParsedCreditsCents != verified.Reconciliation.ParsedCreditsCents {
		return fmt.Errorf("totals mismatch: got debits=%s credits=%s, expected debits=%s credits=%s",
			pdf.FormatCents(got.Reconciliation.ParsedDebitsCents),
			pdf.FormatCents(got.Reconciliation.ParsedCreditsCents),
			pdf.FormatCents(verified.Reconciliation.ParsedDebitsCents),
			pdf.FormatCents(verified.Reconciliation.ParsedCreditsCents))
	}
	if len(got.Transactions) != len(verified.Transactions) {
		return fmt.Errorf("transaction count mismatch: got %d rows, expected %d rows",
			len(got.Transactions), len(verified.Transactions))
	}
	if !sameTxMultiset(got.Transactions, verified.Transactions) {
		return fmt.Errorf("extracted (date, amount) rows do not match verified statement multiset")
	}
	return nil
}

func validateSynthesizedRegexes(pc config.ParserConfig, last4 string) error {
	if strings.TrimSpace(pc.ClosingDateRegex) == "" {
		return fmt.Errorf("closing_date_regex is required")
	}
	if strings.TrimSpace(pc.RowRegex) == "" && len(pc.Sections) == 0 {
		return fmt.Errorf("either row_regex or at least one section is required")
	}
	if len(pc.Sections) > 12 {
		return fmt.Errorf("too many sections (%d > 12)", len(pc.Sections))
	}
	checkField := func(name, pat string, checkOverfit bool) error {
		if pat == "" {
			return nil
		}
		if len(pat) > 512 {
			return fmt.Errorf("%s exceeds max length (512 bytes)", name)
		}
		if checkOverfit {
			if hardcodedYearRe.MatchString(pat) {
				return fmt.Errorf("%s hardcodes a specific 4-digit year (use 20\\d\\d instead)", name)
			}
			if hardcodedAmountRe.MatchString(pat) {
				return fmt.Errorf("%s hardcodes a specific dollar amount", name)
			}
			if len(last4) == 4 && strings.Contains(pat, last4) {
				return fmt.Errorf("%s hardcodes account last4 digits", name)
			}
		}
		return nil
	}
	for _, f := range []struct {
		name, pat string
		overfit   bool
	}{
		{"block_start_regex", pc.BlockStartRegex, false},
		{"block_end_regex", pc.BlockEndRegex, false},
		{"closing_date_regex", pc.ClosingDateRegex, true},
		{"row_regex", pc.RowRegex, true},
		{"beginning_balance_regex", pc.BeginningBalanceRegex, true},
		{"ending_balance_regex", pc.EndingBalanceRegex, true},
	} {
		if err := checkField(f.name, f.pat, f.overfit); err != nil {
			return err
		}
	}
	for i, pat := range pc.TotalDebitsRegexes {
		if err := checkField(fmt.Sprintf("total_debits_regexes[%d]", i), pat, true); err != nil {
			return err
		}
	}
	for i, pat := range pc.TotalCreditsRegexes {
		if err := checkField(fmt.Sprintf("total_credits_regexes[%d]", i), pat, true); err != nil {
			return err
		}
	}
	for i, sec := range pc.Sections {
		if err := checkField(fmt.Sprintf("sections[%d].start_regex", i), sec.StartRegex, true); err != nil {
			return err
		}
		if err := checkField(fmt.Sprintf("sections[%d].end_regex", i), sec.EndRegex, true); err != nil {
			return err
		}
		if err := checkField(fmt.Sprintf("sections[%d].row_regex", i), sec.RowRegex, true); err != nil {
			return err
		}
	}
	return nil
}

func sameTxMultiset(a, b []model.Transaction) bool {
	if len(a) != len(b) {
		return false
	}
	key := func(tx model.Transaction) string {
		return fmt.Sprintf("%s|%d", tx.Date, tx.AmountCents)
	}
	ka := make([]string, len(a))
	kb := make([]string, len(b))
	for i := range a {
		ka[i] = key(a[i])
		kb[i] = key(b[i])
	}
	sort.Strings(ka)
	sort.Strings(kb)
	for i := range ka {
		if ka[i] != kb[i] {
			return false
		}
	}
	return true
}

func payloadToParserConfig(name string, acctType model.AccountType, p synthPayload) config.ParserConfig {
	at := string(acctType)
	if at == "" {
		at = "credit_card"
	}
	sm := strings.TrimSpace(p.SignMode)
	if sm == "" {
		if acctType == model.AccountCreditCard {
			sm = "cc_positive_is_spend"
		} else {
			sm = "signed"
		}
	}
	cdl := strings.TrimSpace(p.ClosingDateLayout)
	if cdl == "" {
		cdl = "auto"
	}
	dl := strings.TrimSpace(p.DateLayout)
	if dl == "" {
		dl = "auto"
	}
	var sections []config.ParserSection
	for _, sec := range p.Sections {
		if strings.TrimSpace(sec.StartRegex) == "" {
			continue
		}
		sections = append(sections, config.ParserSection{
			Name:       strings.TrimSpace(sec.Name),
			StartRegex: strings.TrimSpace(sec.StartRegex),
			EndRegex:   strings.TrimSpace(sec.EndRegex),
			RowRegex:   strings.TrimSpace(sec.RowRegex),
			SignMode:   strings.TrimSpace(sec.SignMode),
			DescPrefix: sec.DescPrefix,
		})
	}
	filterNonEmpty := func(in []string) []string {
		var out []string
		for _, s := range in {
			if t := strings.TrimSpace(s); t != "" {
				out = append(out, t)
			}
		}
		return out
	}
	return config.ParserConfig{
		Name:                  name,
		AccountType:           at,
		BlockStartRegex:       strings.TrimSpace(p.BlockStartRegex),
		BlockEndRegex:         strings.TrimSpace(p.BlockEndRegex),
		ClosingDateRegex:      strings.TrimSpace(p.ClosingDateRegex),
		ClosingDateLayout:     cdl,
		DateLayout:            dl,
		SignMode:              sm,
		RowRegex:              strings.TrimSpace(p.RowRegex),
		BeginningBalanceRegex: strings.TrimSpace(p.BeginningBalanceRegex),
		EndingBalanceRegex:    strings.TrimSpace(p.EndingBalanceRegex),
		TotalDebitsRegexes:    filterNonEmpty(p.TotalDebitsRegexes),
		TotalCreditsRegexes:   filterNonEmpty(p.TotalCreditsRegexes),
		Sections:              sections,
	}
}

var sampleTxRowHintRe = regexp.MustCompile(`^\s*(?:\d{4}-\d{2}-\d{2}|\d{1,2}/\d{1,2}(?:/\d{2,4})?|(?:Jan|Feb|Mar|Apr|May|Jun|Jul|Aug|Sep|Oct|Nov|Dec)\s+\d{1,2})\b`)

// buildLayoutSample compacts multi-page pdftotext -layout output to fit comfortably inside
// small local context windows while preserving exact column spacing, headers, totals, and
// representative first/last transaction rows of every section.
func buildLayoutSample(layoutText string, maxChars int) string {
	if len(layoutText) <= maxChars {
		return layoutText
	}
	pages := splitPages(layoutText)
	var b strings.Builder
	for pIdx, page := range pages {
		if pIdx > 0 && !hasMoneyRe.MatchString(page) {
			continue
		}
		if b.Len() > 0 {
			b.WriteString("\n--- PAGE BREAK ---\n")
		}
		lines := strings.Split(page, "\n")
		txRun := 0
		omitted := 0
		for _, line := range lines {
			if strings.TrimSpace(line) == "" {
				continue
			}
			if sampleTxRowHintRe.MatchString(line) {
				txRun++
				if txRun <= 5 {
					b.WriteString(line)
					b.WriteByte('\n')
				} else {
					omitted++
				}
			} else {
				if omitted > 0 {
					fmt.Fprintf(&b, "... (%d more similar transaction rows omitted) ...\n", omitted)
					omitted = 0
				}
				txRun = 0
				b.WriteString(line)
				b.WriteByte('\n')
			}
			if b.Len() >= maxChars {
				break
			}
		}
		if omitted > 0 && b.Len() < maxChars {
			fmt.Fprintf(&b, "... (%d more similar transaction rows omitted) ...\n", omitted)
		}
		if b.Len() >= maxChars {
			break
		}
	}
	out := b.String()
	if len(out) > maxChars {
		return out[:maxChars]
	}
	return out
}

func buildSynthUserPrompt(acct model.Account, verified *pdf.ParsedStatement, sample string) string {
	type sampleTx struct {
		Date        string `json:"date"`
		Description string `json:"description"`
		AmountCents int64  `json:"amount_cents"`
	}
	var ex []sampleTx
	var negAdded, posAdded int
	for _, tx := range verified.Transactions {
		if tx.AmountCents < 0 && negAdded < 4 {
			ex = append(ex, sampleTx{Date: tx.Date, Description: tx.Description, AmountCents: tx.AmountCents})
			negAdded++
		} else if tx.AmountCents > 0 && posAdded < 3 {
			ex = append(ex, sampleTx{Date: tx.Date, Description: tx.Description, AmountCents: tx.AmountCents})
			posAdded++
		}
		if len(ex) >= 6 {
			break
		}
	}
	target := map[string]any{
		"account_type":          string(acct.Type),
		"closing_date":          verified.ClosingDate,
		"statement_month":       verified.StatementMonth,
		"beginning_balance":     centsPtrToDollars(verified.Totals.BeginningBalanceCents),
		"ending_balance":        centsPtrToDollars(verified.Totals.EndingBalanceCents),
		"total_debits":          centsPtrToDollars(verified.Totals.TotalDebitsCents),
		"total_credits":         centsPtrToDollars(verified.Totals.TotalCreditsCents),
		"parsed_debits_cents":   verified.Reconciliation.ParsedDebitsCents,
		"parsed_credits_cents":  verified.Reconciliation.ParsedCreditsCents,
		"transaction_count":     len(verified.Transactions),
		"sample_verified_txs":   ex,
	}
	targetJSON, _ := json.MarshalIndent(target, "", "  ")
	return fmt.Sprintf("Target verified parse summary:\n%s\n\nStatement pdftotext -layout excerpt (exact column spacing):\n```\n%s\n```",
		string(targetJSON), sample)
}

var synthJSONSchema = map[string]any{
	"type": "object",
	"properties": map[string]any{
		"block_start_regex":       map[string]any{"type": "string"},
		"block_end_regex":         map[string]any{"type": "string"},
		"closing_date_regex":      map[string]any{"type": "string"},
		"closing_date_layout":     map[string]any{"type": "string"},
		"date_layout":             map[string]any{"type": "string"},
		"sign_mode":               map[string]any{"type": "string", "enum": []string{"cc_positive_is_spend", "signed", "debit", "credit"}},
		"beginning_balance_regex": map[string]any{"type": "string"},
		"ending_balance_regex":    map[string]any{"type": "string"},
		"total_debits_regexes":    map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
		"total_credits_regexes":   map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
		"row_regex":               map[string]any{"type": "string"},
		"sections": map[string]any{
			"type": "array",
			"items": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"name":        map[string]any{"type": "string"},
					"start_regex": map[string]any{"type": "string"},
					"end_regex":   map[string]any{"type": "string"},
					"row_regex":   map[string]any{"type": "string"},
					"sign_mode":   map[string]any{"type": "string", "enum": []string{"", "cc_positive_is_spend", "signed", "debit", "credit"}},
					"desc_prefix": map[string]any{"type": "string"},
				},
				"required":             []string{"name", "start_regex", "end_regex", "row_regex", "sign_mode", "desc_prefix"},
				"additionalProperties": false,
			},
		},
	},
	"required": []string{
		"block_start_regex", "block_end_regex", "closing_date_regex",
		"closing_date_layout", "date_layout", "sign_mode",
		"beginning_balance_regex", "ending_balance_regex",
		"total_debits_regexes", "total_credits_regexes",
		"row_regex", "sections",
	},
	"additionalProperties": false,
}
