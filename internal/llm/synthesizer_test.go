package llm_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"spendbox/internal/config"
	"spendbox/internal/llm"
	"spendbox/internal/model"
	"spendbox/internal/pdf"
)

func TestSynthesizerRejectsOverfitAndVerifiesRepairRetry(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		var content string
		if n == 1 {
			// Attempt 1 intentionally hardcodes a specific year ("2026") to verify anti-overfitting rejection.
			content = `{
				"block_start_regex": "",
				"block_end_regex": "",
				"closing_date_regex": "(?i)Closing Date:\\s*(2026-\\d{2}-\\d{2})",
				"closing_date_layout": "auto",
				"date_layout": "auto",
				"sign_mode": "cc_positive_is_spend",
				"beginning_balance_regex": "(?im)^\\s*Previous Balance:\\s*(-?\\$?[\\d,]*\\.\\d{2})\\s*$",
				"ending_balance_regex": "(?im)^\\s*New Balance:\\s*(-?\\$?[\\d,]*\\.\\d{2})\\s*$",
				"total_debits_regexes": ["(?im)^\\s*Total Purchases:\\s*\\$?([\\d,]*\\.\\d{2})\\s*$"],
				"total_credits_regexes": ["(?im)^\\s*Payments & Credits:\\s*-?\\$?([\\d,]*\\.\\d{2})\\s*$"],
				"row_regex": "^\\s*(?P<date>\\d{4}-\\d{2}-\\d{2})\\s{2,}(?P<desc>.+?)\\s{2,}(?P<amount>-?\\$?[\\d,]*\\.\\d{2})\\s*$",
				"sections": []
			}`
		} else {
			// Attempt 2 fixes the closing_date_regex to be general across all years.
			content = `{
				"block_start_regex": "",
				"block_end_regex": "",
				"closing_date_regex": "(?i)Closing Date:\\s*(\\d{4}-\\d{2}-\\d{2})",
				"closing_date_layout": "auto",
				"date_layout": "auto",
				"sign_mode": "cc_positive_is_spend",
				"beginning_balance_regex": "(?im)^\\s*Previous Balance:\\s*(-?\\$?[\\d,]*\\.\\d{2})\\s*$",
				"ending_balance_regex": "(?im)^\\s*New Balance:\\s*(-?\\$?[\\d,]*\\.\\d{2})\\s*$",
				"total_debits_regexes": ["(?im)^\\s*Total Purchases:\\s*\\$?([\\d,]*\\.\\d{2})\\s*$"],
				"total_credits_regexes": ["(?im)^\\s*Payments & Credits:\\s*-?\\$?([\\d,]*\\.\\d{2})\\s*$"],
				"row_regex": "^\\s*(?P<date>\\d{4}-\\d{2}-\\d{2})\\s{2,}(?P<desc>.+?)\\s{2,}(?P<amount>-?\\$?[\\d,]*\\.\\d{2})\\s*$",
				"sections": []
			}`
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{"message": map[string]any{"content": content}}},
		})
	}))
	defer srv.Close()

	layout := strings.Join([]string{
		"Nebula Rewards Visa Statement",
		"Account Ending In: 7742",
		"Statement Closing Date: 2026-09-28",
		"Previous Balance: $500.00",
		"Payments & Credits: $500.00",
		"Total Purchases: $125.50",
		"New Balance: $125.50",
		"",
		"2026-09-04   LOCAL COFFEE ROASTERS       25.50",
		"2026-09-12   CORNER MARKET              100.00",
		"2026-09-20   PAYMENT THANK YOU         -500.00",
	}, "\n")

	acct := model.Account{Slug: "nebula-card", Name: "Nebula Card", Type: model.AccountCreditCard, Last4: "7742"}
	beg, end, deb, cred := int64(50000), int64(12550), int64(12550), int64(50000)
	verified := &pdf.ParsedStatement{
		Account:        acct,
		StatementMonth: "2026-09",
		ClosingDate:    "2026-09-28",
		Totals: model.StatementTotals{
			BeginningBalanceCents: &beg,
			EndingBalanceCents:    &end,
			TotalDebitsCents:      &deb,
			TotalCreditsCents:     &cred,
		},
		Reconciliation: model.ReconciliationResult{
			Passed:             true,
			ParsedDebitsCents:  12550,
			ParsedCreditsCents: 50000,
		},
		Transactions: []model.Transaction{
			{Date: "2026-09-04", Description: "LOCAL COFFEE ROASTERS", AmountCents: -2550},
			{Date: "2026-09-12", Description: "CORNER MARKET", AmountCents: -10000},
			{Date: "2026-09-20", Description: "PAYMENT THANK YOU", AmountCents: 50000},
		},
	}

	syn := llm.NewSynthesizer(llm.NewClient(config.LLMConfig{
		BaseURL:    srv.URL + "/v1",
		Model:      "qwen4:latest",
		MaxRetries: 1,
	}))
	pc, err := syn.SynthesizeProfile(context.Background(), acct, layout, verified)
	if err != nil {
		t.Fatalf("SynthesizeProfile failed: %v", err)
	}
	if calls.Load() != 2 {
		t.Fatalf("expected 2 LLM attempts (1 overfit rejected + 1 repair succeeded), got %d", calls.Load())
	}
	if pc.Name != "auto_nebula_card" {
		t.Fatalf("unexpected learned profile name: %q", pc.Name)
	}
}
