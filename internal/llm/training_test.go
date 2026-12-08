package llm_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"spendbox/internal/config"
	"spendbox/internal/ingest"
	"spendbox/internal/llm"
	"spendbox/internal/model"
	"spendbox/internal/pdf"
	"spendbox/internal/store"
)

func TestExportTrainingDataFromVerifiedStatements(t *testing.T) {
	tmp := t.TempDir()
	cfg := config.DefaultConfig(tmp)
	cfg.StableWaitSec = 0

	st, err := store.Open(cfg.DataDir, 5)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	_ = st.SaveAccounts([]model.Account{{
		Slug: "summit-card", Name: "Summit Card", Institution: "Summit Bank",
		Type: model.AccountCreditCard, Last4: "8821", ParserProfile: "standard_cc",
		MatchKeywords: []string{"Summit Card"},
	}})
	_ = st.AddRule(model.Rule{Pattern: "TRADER JOE", CategoryID: "groceries", Source: "user"})

	reg, _ := pdf.NewRegistry(nil)
	ing, _ := ingest.New(cfg, st, reg)
	inbox := filepath.Join(cfg.SyncDir, "Inbox")

	for _, m := range []struct {
		file, closeDate, txDate string
	}{
		{"sep.pdf", "2026-09-28", "2026-09-10"},
		{"oct.pdf", "2026-10-28", "2026-10-10"},
		{"nov.pdf", "2026-11-28", "2026-11-10"},
	} {
		_ = pdf.WriteSyntheticPDF(filepath.Join(inbox, m.file), []string{
			"Summit Card Statement",
			"Account Ending In: 8821",
			"Statement Closing Date: " + m.closeDate,
			"Previous Balance: $0.00",
			"Payments & Credits: $0.00",
			"Total Purchases: $55.00",
			"New Balance: $55.00",
			"",
			m.txDate + "   TRADER JOE'S #114   55.00",
		})
	}
	sum := ing.ScanOnce(context.Background())
	if sum.Ingested != 3 {
		t.Fatalf("expected 3 ingested statements, got %+v", sum)
	}

	outDir := filepath.Join(tmp, "training-out")
	exp, err := llm.ExportTrainingData(context.Background(), st, llm.TrainingExportOptions{
		OutDir:        outDir,
		PDFToTextBin:  "pdftotext",
		HoldoutMonths: 1,
	})
	if err != nil {
		t.Fatalf("ExportTrainingData failed: %v", err)
	}
	if exp.StatementsUsed != 3 || len(exp.HoldoutPDFs) != 1 {
		t.Fatalf("unexpected export summary: %+v", exp)
	}
	if exp.TrainExamples < 4 || exp.ValidExamples < 2 {
		t.Fatalf("expected train & valid JSONL examples, got %+v", exp)
	}
	trainRaw, err := os.ReadFile(filepath.Join(outDir, "train.jsonl"))
	if err != nil || !strings.Contains(string(trainRaw), `\"direction\":\"debit\"`) {
		t.Fatalf("train.jsonl missing expected transaction JSON: err=%v\n%s", err, string(trainRaw))
	}
	validRaw, err := os.ReadFile(filepath.Join(outDir, "valid.jsonl"))
	if err != nil || !strings.Contains(string(validRaw), "2026-11-28") {
		t.Fatalf("valid.jsonl missing held-out November statement: err=%v", err)
	}
}

func TestAssignTransactionsDoesNotStealToPage1Summary(t *testing.T) {
	pages := []string{
		"Summit Card Summary\nPrevious Balance: $100.00\nTotal Purchases: $55.00\nNew Balance: $155.00",
		"TRANSACTIONS\n10/10   TRADER JOE'S #114   55.00",
	}
	txs := []model.Transaction{{
		Date: "2026-10-10", Description: "TRADER JOE'S #114", AmountCents: -5500,
	}}
	buckets, matched := llm.AssignTransactionsToPages(pages, txs)
	if matched != 1 || len(buckets[0]) != 0 || len(buckets[1]) != 1 {
		t.Fatalf("expected tx assigned strictly to page 2 (not stolen to page 1 summary): matched=%d p0=%d p1=%d",
			matched, len(buckets[0]), len(buckets[1]))
	}
}
