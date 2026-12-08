package pdf

import (
	"strings"
	"testing"
)

func TestRedactLayoutWithOptions(t *testing.T) {
	raw := strings.Join([]string{
		"Sample Bank - Monthly Statement",
		"JANE DOE",
		"742 EVERGREEN TERRACE APT 4B",
		"SPRINGFIELD, IL 62704",
		"Account Number: 1234 5678 9012",
		"Member ID: 987654321",
		"Statement Closing Date: 11/28/2026",
		"Previous Balance: $2,345.67",
		"New Balance: $1,234.56",
		"",
		"01/15  01/17  SECRET COFFEE SHOP #421              14.50",
		"Jan 18        PRIVATE GROCER MARKET               128.40   1,500.00",
		"01/19         ONLINE PAYMENT THANK YOU           -500.00",
		"01/20         ANOTHER MERCHANT A                   25.00",
		"01/21         ANOTHER MERCHANT B                   35.00",
	}, "\n")

	out := RedactLayoutWithOptions(raw, RedactOptions{
		ScrubTerms:      []string{"Jane Doe", "742 Evergreen Terrace", "Apt 4B", "Springfield, IL 62704"},
		MaxTxPerSection: 2,
	})

	for _, forbidden := range []string{
		"JANE", "DOE", "EVERGREEN", "SPRINGFIELD", "62704",
		"1234 5678 9012", "987654321",
		"2,345.67", "1,234.56", "14.50", "128.40", "1,500.00", "500.00",
		"SECRET COFFEE", "PRIVATE GROCER", "ANOTHER MERCHANT",
	} {
		if strings.Contains(strings.ToUpper(out), strings.ToUpper(forbidden)) {
			t.Errorf("redacted output still contains %q:\n%s", forbidden, out)
		}
	}

	for _, required := range []string{
		"Sample Bank - Monthly Statement",
		"Account Number: XXXX-1234",
		"Statement Closing Date: 11/28/2026",
		"Previous Balance: $100.00",
		"MERCHANT_001",
		"MERCHANT_002",
		"(3 more transaction rows omitted)",
	} {
		if !strings.Contains(out, required) {
			t.Errorf("redacted output missing expected %q:\n%s", required, out)
		}
	}
}
