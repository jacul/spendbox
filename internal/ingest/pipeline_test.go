package ingest_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"spendbox/internal/analytics"
	"spendbox/internal/categorizer"
	"spendbox/internal/config"
	"spendbox/internal/ingest"
	"spendbox/internal/model"
	"spendbox/internal/pdf"
	"spendbox/internal/store"
)

func TestEndToEndPDFPipelineAndAutoFiling(t *testing.T) {
	tmp := t.TempDir()
	cfg := config.DefaultConfig(tmp)
	cfg.StableWaitSec = 0

	st, err := store.Open(cfg.DataDir, 5)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	err = st.SaveAccounts([]model.Account{
		{
			Slug: "horizon-checking", Name: "Horizon Checking", Institution: "Horizon Bank",
			Type: model.AccountChecking, Last4: "4401", ParserProfile: "standard_checking",
			MatchKeywords: []string{"Horizon Bank", "Checking Statement"},
		},
		{
			Slug: "summit-card", Name: "Summit Rewards", Institution: "Summit Card",
			Type: model.AccountCreditCard, Last4: "8821", ParserProfile: "standard_cc",
			MatchKeywords: []string{"Summit Card", "Credit Card Statement"},
		},
	})
	if err != nil {
		t.Fatalf("save accounts: %v", err)
	}
	if err := st.AddRule(model.Rule{Pattern: "TRADER JOE", CategoryID: "groceries", Source: "user"}); err != nil {
		t.Fatalf("add rule: %v", err)
	}
	if err := st.AddRule(model.Rule{Pattern: "TARGET", CategoryID: "shopping", Source: "user"}); err != nil {
		t.Fatalf("add rule: %v", err)
	}

	reg, err := pdf.NewRegistry(nil)
	if err != nil {
		t.Fatalf("registry: %v", err)
	}
	ing, err := ingest.New(cfg, st, reg)
	if err != nil {
		t.Fatalf("ingester: %v", err)
	}

	inbox := filepath.Join(cfg.SyncDir, "Inbox")

	// 1. Valid Checking PDF (Q3 2026)
	if err := pdf.WriteSyntheticPDF(filepath.Join(inbox, "chk_sep.pdf"), []string{
		"Horizon Bank - Monthly Checking Statement",
		"Account Number: 1234-5678-4401",
		"Statement Closing Date: 2026-09-30",
		"Beginning Balance: $5,000.00",
		"Total Deposits: $4,000.00",
		"Total Withdrawals: $1,000.00",
		"Ending Balance: $8,000.00",
		"",
		"2026-09-01   ACME DIRECT DEPOSIT            +4,000.00",
		"2026-09-25   SUMMIT CARD AUTOPAY            -1,000.00",
	}); err != nil {
		t.Fatalf("write checking pdf: %v", err)
	}

	// 2. Valid Credit Card PDF (with refund + transfer payment)
	if err := pdf.WriteSyntheticPDF(filepath.Join(inbox, "cc_sep.pdf"), []string{
		"Summit Card - Monthly Credit Card Statement",
		"Account Ending In: 8821",
		"Statement Closing Date: 2026-09-28",
		"Previous Balance: $1,000.00",
		"Payments & Credits: $1,050.00",
		"Total Purchases: $350.00",
		"New Balance: $300.00",
		"",
		"2026-09-05   TRADER JOE'S #114                150.00",
		"2026-09-10   TARGET 0002491                   200.00",
		"2026-09-12   TARGET 0002491 RETURN            -50.00",
		"2026-09-26   PAYMENT THANK YOU             -1,000.00",
	}); err != nil {
		t.Fatalf("write cc pdf: %v", err)
	}

	// 3. Mismatched checksum PDF (should go to NeedsReview/)
	if err := pdf.WriteSyntheticPDF(filepath.Join(inbox, "bad_oct.pdf"), []string{
		"Summit Card - Monthly Credit Card Statement",
		"Account Ending In: 8821",
		"Statement Closing Date: 2026-10-28",
		"Previous Balance: $300.00",
		"Payments & Credits: $0.00",
		"Total Purchases: $500.00",
		"New Balance: $800.00",
		"",
		"2026-10-05   TRADER JOE'S #114                120.00",
	}); err != nil {
		t.Fatalf("write bad pdf: %v", err)
	}

	sum := ing.ScanOnce(context.Background())
	if sum.Ingested != 2 || sum.NeedsReview != 1 {
		t.Fatalf("expected ingested=2 needs_review=1, got %+v", sum)
	}

	// Verify auto-filing paths in Archive/<account>/<YYYY>/<YYYY-MM>_<account>.pdf
	chkArch := filepath.Join(cfg.SyncDir, "Archive", "horizon-checking", "2026", "2026-09_horizon-checking.pdf")
	ccArch := filepath.Join(cfg.SyncDir, "Archive", "summit-card", "2026", "2026-09_summit-card.pdf")
	badRev := filepath.Join(cfg.SyncDir, "NeedsReview", "bad_oct.pdf")
	for _, p := range []string{chkArch, ccArch, badRev} {
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("expected file at %s: %v", p, err)
		}
	}

	// Re-scanning empty inbox or duplicate copy must be idempotent
	sum2 := ing.ScanOnce(context.Background())
	if sum2.Ingested != 0 || sum2.NeedsReview != 0 {
		t.Fatalf("expected 0 on second scan, got %+v", sum2)
	}

	// Verify transfer pairing and refund netting in analytics
	txs := categorizer.New().Apply(st.AllRawTransactions(), st.Rules(), st.Overrides())
	pairedCount := 0
	for _, tx := range txs {
		if tx.TransferPairID != "" {
			pairedCount++
			if tx.CategoryID != "transfer" {
				t.Errorf("paired transfer tx %s has category %q", tx.ID, tx.CategoryID)
			}
		}
	}
	if pairedCount != 2 {
		t.Fatalf("expected 2 paired transfer transactions (checking + cc), got %d", pairedCount)
	}

	// Net spending should be: Groceries ($150) + Shopping ($200 - $50 refund = $150) = $300.00 (30000 cents).
	// Income should be: $4,000.00 (400000 cents). Transfers ($1,000) excluded!
	monthly := analytics.Compute(txs, st.Categories(), analytics.GranularityMonthly, "2026-09", len(st.Statements()))
	if monthly.TotalIncomeCents != 400000 {
		t.Errorf("expected income 400000, got %d", monthly.TotalIncomeCents)
	}
	if monthly.TotalSpendCents != 30000 {
		t.Errorf("expected net spend 30000 (refund netted, transfer excluded), got %d", monthly.TotalSpendCents)
	}
	quarterly := analytics.Compute(txs, st.Categories(), analytics.GranularityQuarterly, "2026-Q3", len(st.Statements()))
	if quarterly.TotalSpendCents != 30000 {
		t.Errorf("expected Q3 net spend 30000, got %d", quarterly.TotalSpendCents)
	}
	yearly := analytics.Compute(txs, st.Categories(), analytics.GranularityYearly, "2026", len(st.Statements()))
	if yearly.TotalSpendCents != 30000 {
		t.Errorf("expected 2026 net spend 30000, got %d", yearly.TotalSpendCents)
	}

	// Verify redactor scrubs personal merchant names, account numbers, and real amounts
	ext := pdf.NewExtractor("pdftotext")
	layout, err := ext.ExtractLayout(context.Background(), ccArch)
	if err != nil {
		t.Fatalf("extract archived cc pdf: %v", err)
	}
	redacted := pdf.RedactLayout(layout)
	for _, secret := range []string{"TRADER JOE", "TARGET", "150.00", "200.00"} {
		if strings.Contains(redacted, secret) {
			t.Errorf("redacted output still contains %q:\n%s", secret, redacted)
		}
	}
	if !strings.Contains(redacted, "Summit Card") || !strings.Contains(redacted, "MERCHANT_001") {
		t.Errorf("redacted output lost bank header or merchant placeholder:\n%s", redacted)
	}

	// Verify rolling backup creates a valid .tar.gz
	backupPath, err := st.CreateBackup("test")
	if err != nil {
		t.Fatalf("create backup: %v", err)
	}
	if _, err := os.Stat(backupPath); err != nil {
		t.Fatalf("backup file missing: %v", err)
	}
}
