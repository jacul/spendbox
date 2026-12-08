package llm_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"spendbox/internal/categorizer"
	"spendbox/internal/config"
	"spendbox/internal/llm"
	"spendbox/internal/model"
	"spendbox/internal/pdf"
)

func TestLLMProfilePageChunkedAndReconciliationRetry(t *testing.T) {
	var calls atomic.Int32
	var sawReasoningNone atomic.Bool
	var sawReasoningMedium atomic.Bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ReasoningEffort string `json:"reasoning_effort"`
			ResponseFormat  struct {
				JSONSchema struct {
					Name string `json:"name"`
				} `json:"json_schema"`
			} `json:"response_format"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.ReasoningEffort == "none" {
			sawReasoningNone.Store(true)
		}
		if req.ReasoningEffort == "medium" {
			sawReasoningMedium.Store(true)
		}

		n := calls.Add(1)
		var content string
		switch req.ResponseFormat.JSONSchema.Name {
		case "statement_metadata":
			content = `<think>checking totals</think>{"institution":"Sample Bank","account_name":"Sample Checking","account_type":"checking","last4":"4401","closing_date":"2026-03-11","beginning_balance":1000.00,"ending_balance":1250.00,"total_debits":250.00,"total_credits":500.00}`
		case "page_transactions":
			// First pass intentionally misses one $100 debit row to exercise reconciliation retry!
			if n == 2 {
				content = `{"transactions":[{"date":"2026-02-13","description":"ACME PAYROLL","amount":500.00,"direction":"credit"}]}`
			} else {
				content = `{"transactions":[{"date":"2026-02-27","description":"Check #1001","amount":150.00,"direction":"debit"}]}`
			}
		case "reconciled_statement":
			content = `{"beginning_balance":1000.00,"ending_balance":1250.00,"total_debits":250.00,"total_credits":500.00,"transactions":[{"date":"2026-02-13","description":"ACME PAYROLL","amount":500.00,"direction":"credit"},{"date":"2026-02-27","description":"Check #1001","amount":150.00,"direction":"debit"},{"date":"2026-03-06","description":"UTILITY AUTOPAY","amount":100.00,"direction":"debit"}]}`
		default:
			t.Errorf("unexpected schema name: %s", req.ResponseFormat.JSONSchema.Name)
		}

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{
				{"message": map[string]any{"content": content}},
			},
		})
	}))
	defer srv.Close()

	client := llm.NewClient(config.LLMConfig{
		BaseURL:    srv.URL + "/v1",
		Model:      "qwen3.5:9b",
		MaxRetries: 1,
	})
	prof := llm.NewProfile(client)

	// 3 pages: page 1 & 2 have dollar amounts, page 3 is disclosure boilerplate (should be skipped!)
	layout := strings.Join([]string{
		"Sample Bank\nBeginning Balance $1,000.00\nEnding Balance $1,250.00\nTotal Debits 250.00  Total Credits 500.00\n02/13 ACME PAYROLL 500.00",
		"02/27 Check #1001 150.00\n03/06 UTILITY AUTOPAY 100.00",
		"IN CASE OF ERRORS OR QUESTIONS ABOUT YOUR ELECTRONIC FUNDS TRANSFERS\nCall 1-800-555-0100",
	}, "\f")

	parsed, err := prof.ParseContext(context.Background(), model.Account{}, layout)
	if err != nil {
		t.Fatalf("ParseContext failed: %v", err)
	}
	if !parsed.Reconciliation.Passed {
		t.Fatalf("expected penny reconciliation pass after retry, got: %+v", parsed.Reconciliation)
	}
	if len(parsed.Transactions) != 3 {
		t.Fatalf("expected 3 transactions, got %d", len(parsed.Transactions))
	}
	if parsed.Account.Slug != "sample-checking" || parsed.StatementMonth != "2026-03" {
		t.Fatalf("unexpected detected account/month: %+v %s", parsed.Account, parsed.StatementMonth)
	}
	if calls.Load() != 4 {
		// 1 metadata + 2 active pages (page 3 skipped!) + 1 repair retry = 4
		t.Fatalf("expected 4 LLM calls (skipping boilerplate page 3), got %d", calls.Load())
	}
	if !sawReasoningNone.Load() || !sawReasoningMedium.Load() {
		t.Fatalf("expected reasoning_effort=none on first pass and medium on retry")
	}
}

func TestLLMClientUnavailableErrorAndClassifier(t *testing.T) {
	// Closed server simulates sleeping Mac-Studio
	closedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	closedURL := closedSrv.URL
	closedSrv.Close()

	deadClient := llm.NewClient(config.LLMConfig{
		BaseURL:    closedURL + "/v1",
		Model:      "qwen3.5:4b",
		TimeoutSec: 5,
	})
	prof := llm.NewProfile(deadClient)
	_, err := prof.ParseContext(context.Background(), model.Account{Slug: "chk", Name: "Checking"}, "Page 1 $100.00")
	if !errors.Is(err, pdf.ErrParserUnavailable) {
		t.Fatalf("expected ErrParserUnavailable when host offline, got: %v", err)
	}

	// Test merchant batch classifier + sign/account/brokerage/check accounting guards
	catSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{
				{"message": map[string]any{
					"content": `{"suggestions":[
						{"merchant_key":"BLUE BOTTLE COFFEE","category_id":"dining","confidence":0.95,"clean_name":"Blue Bottle Coffee"},
						{"merchant_key":"UNKNOWN","category_id":"nonexistent","confidence":0.9},
						{"merchant_key":"IRS TREAS TAX REF","category_id":"misc","confidence":0.95},
						{"merchant_key":"STATE TAX REFUND","category_id":"income","confidence":0.94},
						{"merchant_key":"IRS USATAXPYMT","category_id":"taxes","confidence":0.93},
						{"merchant_key":"FID BKG SVC MONEYLINE","category_id":"health","confidence":0.92},
						{"merchant_key":"VANGUARD BUY","category_id":"transfer","confidence":0.96},
						{"merchant_key":"CHECK #1042","category_id":"housing","confidence":0.95}
					]}`,
				}},
			},
		})
	}))
	defer catSrv.Close()

	cls := llm.NewClassifier(llm.NewClient(config.LLMConfig{BaseURL: catSrv.URL + "/v1", Model: "qwen3.5:4b"}))
	inputs := []categorizer.MerchantInput{
		{MerchantKey: "BLUE BOTTLE COFFEE", AccountType: model.AccountCreditCard, Direction: "outflow", TxCount: 3, SampleDescription: "SQ *BLUE BOTTLE COFFEE"},
		{MerchantKey: "UNKNOWN", AccountType: model.AccountCreditCard, Direction: "outflow", TxCount: 1},
		{MerchantKey: "IRS TREAS TAX REF", AccountType: model.AccountChecking, Direction: "inflow", TxCount: 1, SampleDescription: "IRS TREAS 310 TAX REF"},
		{MerchantKey: "STATE TAX REFUND", AccountType: model.AccountChecking, Direction: "inflow", TxCount: 1, SampleDescription: "STATE TAX REFUND"},
		{MerchantKey: "IRS USATAXPYMT", AccountType: model.AccountChecking, Direction: "outflow", TxCount: 1, SampleDescription: "IRS USATAXPYMT"},
		{MerchantKey: "FID BKG SVC MONEYLINE", AccountType: model.AccountChecking, Direction: "outflow", TxCount: 11, SampleDescription: "FID BKG SVC LLC MONEYLINE"},
		{MerchantKey: "VANGUARD BUY", AccountType: model.AccountChecking, Direction: "outflow", TxCount: 5, SampleDescription: "VANGUARD BUY INVESTMENT"},
		{MerchantKey: "CHECK #1042", AccountType: model.AccountChecking, Direction: "outflow", TxCount: 1, SampleDescription: "Check #1042"},
	}
	sugs, err := cls.ClassifyBatch(context.Background(), inputs, config.DefaultCategories())
	if err != nil {
		t.Fatalf("ClassifyBatch failed: %v", err)
	}
	if len(sugs) != 4 || sugs[0].CategoryID != "dining" || sugs[1].CategoryID != "income" || sugs[2].CategoryID != "taxes" || sugs[3].CategoryID != "transfer" {
		t.Fatalf("expected dining + income(tax refund) + taxes(tax payment) + transfer suggestions, got %+v", sugs)
	}
}
