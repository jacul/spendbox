package pdf

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
)

// RedactOptions controls privacy scrubbing and optional skeleton compaction.
type RedactOptions struct {
	// ScrubTerms are literal user-provided strings (name, street address, city, ZIP,
	// account numbers, etc.) replaced case-insensitively before structural redaction.
	ScrubTerms []string
	// MaxTxPerSection, when > 0, collapses long runs of redacted transaction rows
	// after N rows per section to keep the structural skeleton compact.
	MaxTxPerSection int
}

const (
	dateTokenPat = `(?:\d{4}-\d{2}-\d{2}|\d{1,2}/\d{1,2}(?:/\d{2,4})?|(?:Jan|Feb|Mar|Apr|May|Jun|Jul|Aug|Sep|Sept|Oct|Nov|Dec)\.?\s+\d{1,2}(?:,?\s+\d{2,4})?|\d{1,2}\s+(?:Jan|Feb|Mar|Apr|May|Jun|Jul|Aug|Sep|Sept|Oct|Nov|Dec)\.?(?:\s+\d{2,4})?)`
	amtTokenPat  = `[+\-]?\$?(?:[\d,]+)?\.\d{2}(?:-|\s*CR)?`
)

var (
	// Card / account numbers: 12-19 digits grouped with spaces/dashes, or labeled Account/Acct lines,
	// or masked patterns like XXXX-XXXX-1234 / ****1234, or standalone 7+ digit sequences.
	cardGroupedRe = regexp.MustCompile(`\b\d{4}(?:[\s\-]\d{4}){2,3}\b|\b\d{4}[\s\-]\d{6}[\s\-]\d{5}\b`)
	acctLabeledRe = regexp.MustCompile(`(?i)\b((?:account|acct|card|member|routing|aba)(?:\s+(?:ending\s+in|number|no\.?|id))?\s*#?\s*[:\-]?\s*)([0-9Xx\*\-\s]{4,28}[0-9Xx\*])`)
	maskedAcctRe  = regexp.MustCompile(`\b(?:[Xx\*]{3,}[\s\-]?){1,4}\d{3,5}\b`)
	longDigitsRe  = regexp.MustCompile(`\b\d{7,}\b`)
	emailRe       = regexp.MustCompile(`(?i)\b[a-z0-9._%+\-]+@[a-z0-9.\-]+\.[a-z]{2,}\b`)
	phoneRe       = regexp.MustCompile(`\b(?:\+?1[\s\-\.]?)?\(?\d{3}\)?[\s\-\.]\d{3}[\s\-\.]\d{4}\b`)
	moneyRe       = regexp.MustCompile(`([+\-]?\$?)([\d,]*\.\d{2})(-|\s*CR)?`)

	// Transaction line detector covering single or dual dates (numeric or month-name)
	// followed by description and 1+ trailing dollar columns (amount, debit/credit, or running balance).
	txLineHintRe = regexp.MustCompile(`(?i)^(\s*` + dateTokenPat + `(?:\s+` + dateTokenPat + `)?\s+)(.+?)(\s+` + amtTokenPat + `(?:\s+` + amtTokenPat + `)*\s*)$`)
)

// RedactLayout scrubs account numbers, real merchant names, and dollar amounts from
// pdftotext -layout output while preserving bank headers, section titles, and column geometry
// so parser fixtures can be shared safely without exposing real financial data.
func RedactLayout(layoutText string) string {
	return RedactLayoutWithOptions(layoutText, RedactOptions{})
}

// RedactLayoutWithOptions applies user-provided literal scrub terms plus structural PII
// and transaction redaction, optionally compacting long transaction runs.
func RedactLayoutWithOptions(layoutText string, opts RedactOptions) string {
	scrubRes := compileScrubRegexes(opts.ScrubTerms)

	lines := strings.Split(layoutText, "\n")
	out := make([]string, 0, len(lines))
	merchantIdx := 1
	txRun := 0
	omittedInRun := 0

	flushOmitted := func() {
		if omittedInRun > 0 {
			out = append(out, fmt.Sprintf("... (%d more transaction rows omitted) ...", omittedInRun))
			omittedInRun = 0
		}
		txRun = 0
	}

	for _, line := range lines {
		redacted := line

		// 1. User-provided literal scrub terms (name, address, account numbers, etc.).
		for _, re := range scrubRes {
			redacted = re.ReplaceAllString(redacted, "[REDACTED]")
		}

		// 2. Contact PII (emails, phone numbers).
		redacted = emailRe.ReplaceAllString(redacted, "user@example.com")
		redacted = phoneRe.ReplaceAllString(redacted, "000-000-0000")

		// 3. Card & account numbers (preserve label prefix so parser fingerprinting stays visible).
		redacted = acctLabeledRe.ReplaceAllStringFunc(redacted, func(m string) string {
			parts := acctLabeledRe.FindStringSubmatch(m)
			if len(parts) < 3 {
				return m
			}
			// Only redact if the captured value contains digits or mask chars.
			if !strings.ContainsAny(parts[2], "0123456789Xx*") {
				return m
			}
			return parts[1] + "XXXX-XXXX-1234"
		})
		redacted = cardGroupedRe.ReplaceAllString(redacted, "XXXX-XXXX-XXXX-1234")
		redacted = maskedAcctRe.ReplaceAllString(redacted, "XXXX-1234")
		redacted = longDigitsRe.ReplaceAllString(redacted, "00000000")

		// 4. Detect transaction rows and replace merchant description with width-preserving placeholder.
		isTxRow := false
		if m := txLineHintRe.FindStringSubmatch(redacted); len(m) == 4 {
			prefix, desc, suffix := m[1], m[2], m[3]
			if !isSummaryNoise(collapseSpaces(desc)) {
				isTxRow = true
				placeholder := fmt.Sprintf("MERCHANT_%03d", merchantIdx)
				merchantIdx++
				if len(placeholder) < len(desc) {
					placeholder += strings.Repeat(" ", len(desc)-len(placeholder))
				}
				redacted = prefix + placeholder + suffix
			}
		}

		// 5. Replace dollar figures with synthetic fixed-width numbers preserving sign/prefix/suffix.
		redacted = moneyRe.ReplaceAllStringFunc(redacted, func(m string) string {
			parts := moneyRe.FindStringSubmatch(m)
			if len(parts) < 4 {
				return m
			}
			return parts[1] + "100.00" + parts[3]
		})

		if isTxRow {
			txRun++
			if opts.MaxTxPerSection > 0 && txRun > opts.MaxTxPerSection {
				omittedInRun++
				continue
			}
		} else {
			flushOmitted()
		}

		out = append(out, redacted)
	}
	flushOmitted()
	return strings.Join(out, "\n")
}

func compileScrubRegexes(terms []string) []*regexp.Regexp {
	seen := make(map[string]bool)
	cleaned := make([]string, 0, len(terms))
	for _, raw := range terms {
		t := strings.TrimSpace(raw)
		if len(t) < 2 {
			continue
		}
		key := strings.ToLower(t)
		if seen[key] {
			continue
		}
		seen[key] = true
		cleaned = append(cleaned, t)
	}
	// Longest terms first so full addresses/names match before shorter substrings.
	sort.Slice(cleaned, func(i, j int) bool {
		return len(cleaned[i]) > len(cleaned[j])
	})
	res := make([]*regexp.Regexp, 0, len(cleaned))
	for _, t := range cleaned {
		// Allow flexible internal whitespace (pdftotext sometimes inserts extra spaces).
		words := strings.Fields(t)
		escaped := make([]string, len(words))
		for i, w := range words {
			escaped[i] = regexp.QuoteMeta(w)
		}
		pat := `(?i)` + strings.Join(escaped, `\s+`)
		if re, err := regexp.Compile(pat); err == nil {
			res = append(res, re)
		}
	}
	return res
}
