package model

import (
	"regexp"
	"strings"
)

var (
	checkDescRe     = regexp.MustCompile(`^CHECK(?:\s*#\s*|\s+NO\.?\s*|\s+)0*(\d+)\b`)
	checkKeyRe      = regexp.MustCompile(`(?i)^CHECK(?:\s*#?\s*\d+)?$`)
	cardPrefixRe    = regexp.MustCompile(`^(?:APLPAY\s+|APPLE\s+PAY\s+|SQ\s*\*\s*|TST\*\s*|SP\s*\*\s*|SP\s+|PY\s*\*\s*|DD\s*\*\s*|UEP\*\s*|GOOGLE\s*\*\s*|PAYPAL\s*\*\s*|POS\s+DEBIT\s+|DEBIT\s+CARD\s+PURCHASE\s*-\s*)`)
	amazonRetailRe  = regexp.MustCompile(`^(?:AMZN\s+MKTP\b|AMAZON\s+MKTPL?\b|AMAZON\.COM\b|AMAZON\s+RETA\b|AMZN\.COM/BILL\b).*$`)
	orderTokenRe    = regexp.MustCompile(`^(.{3,}?)\*\s*[A-Z0-9]*\d[A-Z0-9]*\b.*$`)
	trailingStoreRe = regexp.MustCompile(`\s+(?:#\d+|\*\d+|\d{3,})\b.*$`)
	trailingStateRe = regexp.MustCompile(`\s+[A-Z]{2}\s*$`)
)

// NormalizeMerchant turns noisy bank descriptions into a clean merchant key for rule matching & grouping.
//   - Paper checks preserve their check number ("CHECK #1042") so distinct payees never collapse into "CHECK".
//   - Payment wrappers (APLPAY, TST*, SQ *, DD *, PY *, PAYPAL *) and alphanumeric order suffixes (*9A2B1)
//     are stripped while keeping pure-letter product qualifiers (like "UBER *EATS" vs "UBER *TRIP") intact.
func NormalizeMerchant(desc string) string {
	collapsed := strings.ToUpper(strings.Join(strings.Fields(desc), " "))
	if m := checkDescRe.FindStringSubmatch(collapsed); m != nil {
		num := m[1]
		if num == "" {
			num = "0"
		}
		return "CHECK #" + num
	}
	s := cardPrefixRe.ReplaceAllString(collapsed, "")
	if amazonRetailRe.MatchString(s) {
		return "AMAZON"
	}
	if m := orderTokenRe.FindStringSubmatch(s); m != nil {
		s = strings.TrimSpace(m[1])
	}
	s = trailingStoreRe.ReplaceAllString(s, "")
	s = trailingStateRe.ReplaceAllString(s, "")
	s = strings.TrimSpace(s)
	if s == "" {
		return collapsed
	}
	return s
}

// IsCheckMerchant reports whether key represents a paper check ("CHECK" or "CHECK #1234").
func IsCheckMerchant(key string) bool {
	return checkKeyRe.MatchString(strings.TrimSpace(key))
}
