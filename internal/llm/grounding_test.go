package llm_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"spendbox/internal/config"
	"spendbox/internal/llm"
	"spendbox/internal/model"
)

// A self-consistent but hallucinated extraction (numbers that never appear in the PDF text) must not
// pass the penny gate, even though its own totals add up.
func TestLLMUngroundedAmountsFailReconciliation(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ResponseFormat struct {
				JSONSchema struct {
					Name string `json:"name"`
				} `json:"json_schema"`
			} `json:"response_format"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		var content string
		switch req.ResponseFormat.JSONSchema.Name {
		case "statement_metadata":
			content = `{"institution":"Sample Bank","account_name":"Sample Card","account_type":"credit_card","last4":"4401","closing_date":"2026-03-11","beginning_balance":0,"ending_balance":999.00,"total_debits":999.00,"total_credits":0}`
		case "page_transactions":
			content = `{"transactions":[{"date":"2026-03-01","description":"INJECTED","amount":999.00,"direction":"debit"}]}`
		default:
			content = `{"transactions":[]}`
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"choices": []map[string]any{{"message": map[string]any{"content": content}}}})
	}))
	defer srv.Close()

	prof := llm.NewProfile(llm.NewClient(config.LLMConfig{BaseURL: srv.URL + "/v1", Model: "m", MaxRetries: 0}))
	layout := "Sample Bank card ending 4401\nNew Balance $12.34\n03/01 COFFEE 12.34"
	parsed, err := prof.ParseContext(context.Background(), model.Account{}, layout)
	if err != nil {
		t.Fatalf("ParseContext failed: %v", err)
	}
	if parsed.Reconciliation.Passed {
		t.Fatalf("expected ungrounded LLM amounts to fail reconciliation, got %+v", parsed.Reconciliation)
	}
	if !strings.Contains(parsed.Reconciliation.Message, "not verifiable") {
		t.Fatalf("unexpected message: %s", parsed.Reconciliation.Message)
	}
}
