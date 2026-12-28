package main

import (
	"context"
	"path/filepath"
	"testing"

	"spendbox/internal/categorizer"
	"spendbox/internal/config"
	"spendbox/internal/ingest"
	"spendbox/internal/pdf"
	"spendbox/internal/store"
)

// Each demo statement must agree with its totals, except the one that is wrong on purpose.
func TestDemoDataReconciles(t *testing.T) {
	cfg := config.DefaultConfig(t.TempDir())
	cfg.StableWaitSec = 0
	st, err := store.Open(cfg.DataDir, 1)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	if err := st.SaveAccounts(demoAccounts()); err != nil {
		t.Fatalf("save accounts: %v", err)
	}
	reg, err := pdf.NewRegistry(nil)
	if err != nil {
		t.Fatalf("registry: %v", err)
	}
	ing, err := ingest.New(cfg, st, reg)
	if err != nil {
		t.Fatalf("ingester: %v", err)
	}
	seedDemoPDFs(filepath.Join(cfg.SyncDir, "Inbox"))
	sum := ing.ScanOnce(context.Background())
	if sum.Ingested != 2*demoMonths || sum.NeedsReview != 1 {
		t.Fatalf("got %d ingested and %d to review, want %d and 1: %+v", sum.Ingested, sum.NeedsReview, 2*demoMonths, st.NeedsReview())
	}

	// Each card payment must pair with its autopay row, so that it does not count as spending.
	paired, unlabeled := 0, 0
	txs := categorizer.New().Apply(st.AllRawTransactions(), st.Rules(), st.Overrides())
	for _, tx := range txs {
		if tx.TransferPairID != "" {
			paired++
		}
		if tx.CategoryID == "" {
			unlabeled++
		}
	}
	if paired != 2*demoMonths {
		t.Errorf("got %d paired rows, want %d", paired, 2*demoMonths)
	}
	if unlabeled == 0 || unlabeled > len(txs)/5 {
		t.Errorf("got %d of %d rows without a category; the Label Queue needs a few", unlabeled, len(txs))
	}
	t.Logf("%d transactions, %d without a category", len(txs), unlabeled)
}
