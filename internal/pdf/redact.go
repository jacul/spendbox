package pdf

import (
	"fmt"
	"regexp"
	"strings"
)

var (
	acctNumRe    = regexp.MustCompile(`\b\d{4}[\s\-]?\d{4}[\s\-]?\d{4}[\s\-]?\d{4}\b|\b(?i)(?:account|acct)(?:\s+(?:ending\s+in|number|no\.?))?\s*#?\s*[:\-]?\s*[\dX\*\-]{4,}\b`)
	moneyRe      = regexp.MustCompile(`([+\-]?\$?)([\d,]+\.\d{2})`)
	txLineHintRe = regexp.MustCompile(`^(\s*(?:\d{4}-\d{2}-\d{2}|\d{2}/\d{2}/\d{4}|\d{2}/\d{2})\s{2,})(.+?)(\s{2,}[+\-]?\$?[\d,]+\.\d{2}\s*)$`)
)

// RedactLayout scrubs account numbers, real merchant names, and dollar amounts from
// pdftotext -layout output while preserving bank headers, section titles, and column geometry
// so parser fixtures can be shared safely without exposing real financial data.
func RedactLayout(layoutText string) string {
	lines := strings.Split(layoutText, "\n")
	out := make([]string, 0, len(lines))
	merchantIdx := 1
	for _, line := range lines {
		// Mask long account numbers while leaving last-4 pattern visible as XXXX.
		redacted := acctNumRe.ReplaceAllStringFunc(line, func(m string) string {
			if idx := strings.IndexAny(m, ":#"); idx != -1 {
				return m[:idx+1] + " XXXX-XXXX-1234"
			}
			return "XXXX-XXXX-XXXX-1234"
		})

		// If this looks like a transaction row, replace description with MERCHANT_NNN padded to original width.
		if m := txLineHintRe.FindStringSubmatch(redacted); len(m) == 4 {
			prefix, desc, suffix := m[1], m[2], m[3]
			placeholder := fmt.Sprintf("MERCHANT_%03d", merchantIdx)
			merchantIdx++
			if len(placeholder) < len(desc) {
				placeholder += strings.Repeat(" ", len(desc)-len(placeholder))
			}
			redacted = prefix + placeholder + suffix
		}

		// Replace dollar figures with synthetic fixed-width numbers preserving sign/prefix.
		redacted = moneyRe.ReplaceAllStringFunc(redacted, func(m string) string {
			parts := moneyRe.FindStringSubmatch(m)
			if len(parts) < 3 {
				return m
			}
			return parts[1] + "100.00"
		})

		out = append(out, redacted)
	}
	return strings.Join(out, "\n")
}
