package ingest_test

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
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

type unavailableProfile struct{}

func (unavailableProfile) Name() string { return "llm" }
func (unavailableProfile) Parse(model.Account, string) (*pdf.ParsedStatement, error) {
	return nil, pdf.ErrParserUnavailable
}

func TestSleepSafeLLMDeferralLeavesPDFInInbox(t *testing.T) {
	tmp := t.TempDir()
	cfg := config.DefaultConfig(tmp)
	cfg.StableWaitSec = 0
	st, err := store.Open(cfg.DataDir, 5)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	_ = st.SaveAccounts([]model.Account{{
		Slug: "llm-card", Name: "Any Card", Institution: "Any Bank",
		Type: model.AccountCreditCard, Last4: "9999", ParserProfile: "llm",
		MatchKeywords: []string{"Any Bank"},
	}})
	reg, _ := pdf.NewRegistry(nil)
	reg.Register(unavailableProfile{})
	ing, _ := ingest.New(cfg, st, reg)

	pdfPath := filepath.Join(cfg.SyncDir, "Inbox", "pending.pdf")
	if err := pdf.WriteSyntheticPDF(pdfPath, []string{"Any Bank", "Account 9999", "$10.00"}); err != nil {
		t.Fatalf("write pdf: %v", err)
	}

	sum := ing.ScanOnce(context.Background())
	if sum.Skipped != 1 || sum.NeedsReview != 0 || sum.Ingested != 0 {
		t.Fatalf("expected skipped=1 needs_review=0 when LLM offline, got %+v", sum)
	}
	if _, err := os.Stat(pdfPath); err != nil {
		t.Fatalf("expected PDF to remain in Inbox when LLM offline: %v", err)
	}
}

type mockAutoDetectLLM struct{}

func (mockAutoDetectLLM) Name() string { return "llm" }
func (mockAutoDetectLLM) Parse(acct model.Account, layoutText string) (*pdf.ParsedStatement, error) {
	if acct.Slug == "" {
		acct = model.Account{
			Slug: "aurora-card", Name: "Aurora Card", Institution: "Aurora Bank",
			Type: model.AccountCreditCard, Last4: "7777", ParserProfile: "llm",
		}
	}
	month := "2026-10"
	closeDate := "2026-10-28"
	if strings.Contains(layoutText, "2026-11-28") {
		month = "2026-11"
		closeDate = "2026-11-28"
	}
	beg, end, deb, cred := int64(0), int64(2500), int64(2500), int64(0)
	txs := []model.Transaction{{
		ID: "tx-1", StatementID: acct.Slug + "_" + month, AccountSlug: acct.Slug,
		Date: closeDate, Description: "COFFEE SHOP", MerchantKey: "COFFEE SHOP", AmountCents: -2500,
	}}
	totals := model.StatementTotals{
		BeginningBalanceCents: &beg, EndingBalanceCents: &end,
		TotalDebitsCents: &deb, TotalCreditsCents: &cred,
	}
	return &pdf.ParsedStatement{
		Account: acct, StatementMonth: month, ClosingDate: closeDate,
		Totals: totals, Reconciliation: pdf.Reconcile(acct.Type, txs, totals), Transactions: txs,
	}, nil
}

func TestZeroConfigLLMAutoRegistersAccount(t *testing.T) {
	tmp := t.TempDir()
	cfg := config.DefaultConfig(tmp)
	cfg.StableWaitSec = 0
	cfg.LLM = config.LLMConfig{BaseURL: "http://127.0.0.1:11434/v1", Model: "qwen4", FallbackParse: true}
	st, err := store.Open(cfg.DataDir, 5)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	reg, _ := pdf.NewRegistry(nil)
	reg.Register(mockAutoDetectLLM{})
	ing, _ := ingest.New(cfg, st, reg)

	inbox := filepath.Join(cfg.SyncDir, "Inbox")
	_ = pdf.WriteSyntheticPDF(filepath.Join(inbox, "oct.pdf"), []string{"Aurora Bank", "Ending 7777", "2026-10-28", "$25.00"})
	_ = pdf.WriteSyntheticPDF(filepath.Join(inbox, "nov.pdf"), []string{"Aurora Bank", "Ending 7777", "2026-11-28", "$25.00"})

	sum := ing.ScanOnce(context.Background())
	if sum.Ingested != 2 || sum.NeedsReview != 0 {
		t.Fatalf("expected 2 auto-ingested statements, got %+v", sum)
	}
	accts := st.Accounts()
	if len(accts) != 1 || accts[0].Slug != "aurora-card" || accts[0].Last4 != "7777" {
		t.Fatalf("expected 1 deduplicated auto-registered account, got %+v", accts)
	}
}

func TestCanceledContextDoesNotSendToNeedsReview(t *testing.T) {
	tmp := t.TempDir()
	cfg := config.DefaultConfig(tmp)
	cfg.StableWaitSec = 0
	st, err := store.Open(cfg.DataDir, 5)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	reg, _ := pdf.NewRegistry(nil)
	ing, _ := ingest.New(cfg, st, reg)

	pdfPath := filepath.Join(cfg.SyncDir, "Inbox", "shutdown.pdf")
	if err := pdf.WriteSyntheticPDF(pdfPath, []string{"Bank", "$10.00"}); err != nil {
		t.Fatalf("write pdf: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	sum := ing.ScanOnce(ctx)
	if sum.NeedsReview != 0 || sum.Ingested != 0 {
		t.Fatalf("expected no needs_review on canceled ctx, got %+v", sum)
	}
	if _, err := os.Stat(pdfPath); err != nil {
		t.Fatalf("expected PDF to remain in Inbox after canceled scan: %v", err)
	}
}

func TestSecurityGuardsCollisionSymlinkAndLLMRuleProtection(t *testing.T) {
	tmp := t.TempDir()
	cfg := config.DefaultConfig(tmp)
	cfg.StableWaitSec = 0
	cfg.LLM = config.LLMConfig{BaseURL: "http://127.0.0.1:11434/v1", Model: "qwen4", FallbackParse: true}
	st, err := store.Open(cfg.DataDir, 5)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}

	// 1. LLM rules must never overwrite an existing user rule.
	if err := st.AddRule(model.Rule{Pattern: "COFFEE SHOP", CategoryID: "dining", Source: "user"}); err != nil {
		t.Fatalf("add user rule: %v", err)
	}
	if err := st.AddRule(model.Rule{Pattern: "coffee shop", CategoryID: "misc", Source: "llm"}); err != nil {
		t.Fatalf("add llm rule: %v", err)
	}
	rules := st.Rules()
	for _, r := range rules {
		if strings.EqualFold(r.Pattern, "COFFEE SHOP") && (r.CategoryID != "dining" || r.Source != "user") {
			t.Fatalf("LLM rule overwrote user rule: %+v", r)
		}
	}

	reg, _ := pdf.NewRegistry(nil)
	reg.Register(mockAutoDetectLLM{})
	ing, _ := ingest.New(cfg, st, reg)
	inbox := filepath.Join(cfg.SyncDir, "Inbox")

	// 2. Symlinks in Inbox must be ignored (never copied into raw/).
	secretFile := filepath.Join(tmp, "secret.txt")
	_ = os.WriteFile(secretFile, []byte("top-secret"), 0o600)
	_ = os.Symlink(secretFile, filepath.Join(inbox, "evil.pdf"))

	// 3. Two distinct PDFs resolving to the same account + statement month must NOT overwrite;
	// the second must be routed safely to NeedsReview.
	_ = pdf.WriteSyntheticPDF(filepath.Join(inbox, "a-oct.pdf"), []string{"Aurora Bank", "Ending 7777", "2026-10-28", "$25.00", "Ref A"})
	_ = pdf.WriteSyntheticPDF(filepath.Join(inbox, "b-oct.pdf"), []string{"Aurora Bank", "Ending 7777", "2026-10-28", "$25.00", "Ref B"})

	sum := ing.ScanOnce(context.Background())
	if sum.Ingested != 1 || sum.NeedsReview != 1 {
		t.Fatalf("expected 1 ingested and 1 needs_review on same-month collision, got %+v", sum)
	}
	rawEntries, _ := os.ReadDir(filepath.Join(cfg.DataDir, "raw"))
	if len(rawEntries) != 2 {
		t.Fatalf("expected symlink to be ignored (only 2 raw PDFs), got %d", len(rawEntries))
	}
}

type countingLLMProfile struct {
	calls int
}

func (c *countingLLMProfile) Name() string { return "llm" }
func (c *countingLLMProfile) Parse(account model.Account, layoutText string) (*pdf.ParsedStatement, error) {
	return c.ParseContext(context.Background(), account, layoutText)
}
func (c *countingLLMProfile) ParseContext(_ context.Context, _ model.Account, layoutText string) (*pdf.ParsedStatement, error) {
	c.calls++
	acct := model.Account{
		Slug:          "nebula-rewards",
		Name:          "Nebula Rewards Card",
		Institution:   "Nebula Bank",
		Type:          model.AccountCreditCard,
		Last4:         "9041",
		MatchKeywords: []string{"Nebula Bank"},
	}
	beg, end, deb, cred := int64(0), int64(8500), int64(8500), int64(0)
	month, closeDate, txDate := "2026-09", "2026-09-28", "2026-09-10"
	if strings.Contains(layoutText, "2026-11-28") {
		month, closeDate, txDate = "2026-11", "2026-11-28", "2026-11-12"
	}
	return &pdf.ParsedStatement{
		Account:        acct,
		StatementMonth: month,
		ClosingDate:    closeDate,
		Totals: model.StatementTotals{
			BeginningBalanceCents: &beg,
			EndingBalanceCents:    &end,
			TotalDebitsCents:      &deb,
			TotalCreditsCents:     &cred,
		},
		Reconciliation: model.ReconciliationResult{Passed: true, ParsedDebitsCents: 8500, Message: "Reconciled"},
		Transactions: []model.Transaction{
			{ID: "tx-" + month, StatementID: "nebula-rewards_" + month, AccountSlug: "nebula-rewards", Date: txDate, Description: "NEBULA CAFE", MerchantKey: "NEBULA CAFE", AmountCents: -8500},
		},
	}, nil
}

type stubSynthesizer struct {
	calls int
}

func (s *stubSynthesizer) SynthesizeProfile(_ context.Context, acct model.Account, _ string, _ *pdf.ParsedStatement) (config.ParserConfig, error) {
	s.calls++
	return config.ParserConfig{
		Name:                  "auto_" + strings.ReplaceAll(acct.Slug, "-", "_"),
		AccountType:           string(acct.Type),
		ClosingDateRegex:      `(?i)Cycle Closed:\s*(\d{4}-\d{2}-\d{2})`,
		ClosingDateLayout:     "auto",
		DateLayout:            "auto",
		SignMode:              "cc_positive_is_spend",
		BeginningBalanceRegex: `(?im)^\s*Prev Bal:\s*(-?\$?[\d,]*\.\d{2})\s*$`,
		EndingBalanceRegex:    `(?im)^\s*Curr Bal:\s*(-?\$?[\d,]*\.\d{2})\s*$`,
		TotalDebitsRegexes:    []string{`(?im)^\s*Charges:\s*\$?([\d,]*\.\d{2})\s*$`},
		TotalCreditsRegexes:   []string{`(?im)^\s*Credits:\s*-?\$?([\d,]*\.\d{2})\s*$`},
		RowRegex:              `^\s*(?P<date>\d{4}-\d{2}-\d{2})\s{2,}(?P<desc>.+?)\s{2,}(?P<amount>-?\$?[\d,]*\.\d{2})\s*$`,
	}, nil
}

func TestSelfLearningParserAndStarterRulesPriority(t *testing.T) {
	// 1. Validate bundled DefaultRules(): valid categories, valid regexes, zero false-positive short matches, user > default > llm priority.
	validCats := make(map[string]bool)
	for _, c := range config.DefaultCategories() {
		validCats[c.ID] = true
	}
	defaults := config.DefaultRules()
	if len(defaults) < 150 {
		t.Fatalf("expected rich US starter pack (>=150 rules), got %d", len(defaults))
	}
	for _, r := range defaults {
		if !validCats[r.CategoryID] {
			t.Fatalf("default rule %q references unknown category %q", r.Pattern, r.CategoryID)
		}
		if strings.HasPrefix(r.Pattern, "re:") {
			if _, err := regexp.Compile("(?i)" + strings.TrimPrefix(r.Pattern, "re:")); err != nil {
				t.Fatalf("default rule %q has invalid regex: %v", r.Pattern, err)
			}
		}
	}
	// Verify short word-bounded starter rules do NOT false-match unrelated bank strings, and user rules beat defaults.
	rules := append(append([]model.Rule(nil), defaults...),
		model.Rule{ID: "u1", Pattern: "TARGET OPTICAL", CategoryID: "health", Source: "user"},
		model.Rule{ID: "l1", Pattern: "STARBUCKS", CategoryID: "misc", Source: "llm"},
	)
	probeTxs := []model.Transaction{
		{ID: "1", Date: "2026-10-01", Description: "MOBILE CHECK DEPOSIT", MerchantKey: "MOBILE CHECK DEPOSIT", AmountCents: 50000},
		{ID: "2", Date: "2026-10-02", Description: "FOREIGN TRANSACTION FEE", MerchantKey: "FOREIGN TRANSACTION FEE", AmountCents: -300},
		{ID: "3", Date: "2026-10-03", Description: "SINGAPORE AIRLINES", MerchantKey: "SINGAPORE AIRLINES", AmountCents: -95000},
		{ID: "4", Date: "2026-10-04", Description: "TARGET OPTICAL #12", MerchantKey: "TARGET OPTICAL", AmountCents: -18000},
		{ID: "5", Date: "2026-10-05", Description: "STARBUCKS #100", MerchantKey: "STARBUCKS", AmountCents: -650},
		{ID: "6", Date: "2026-10-06", Description: "UBER *EATS ORDER", MerchantKey: "UBER *EATS ORDER", AmountCents: -3200},
		{ID: "7", Date: "2026-10-07", Description: "IRS TREAS 310 TAX REF", MerchantKey: "IRS TREAS 310 TAX REF", AmountCents: 250000},
		{ID: "8", Date: "2026-10-08", Description: "IRS USATAXPYMT", MerchantKey: "IRS USATAXPYMT", AmountCents: -40000},
	}
	res := categorizer.New().Apply(probeTxs, rules, nil)
	if res[0].CategoryID != "" || res[1].CategoryID != "" || res[2].CategoryID != "" {
		t.Fatalf("short starter rules false-matched unrelated descriptions: %+v", res[:3])
	}
	if res[3].CategoryID != "health" {
		t.Fatalf("expected user rule TARGET OPTICAL->health to beat default TARGET->shopping, got %q", res[3].CategoryID)
	}
	if res[4].CategoryID != "dining" {
		t.Fatalf("expected default STARBUCKS->dining to beat llm STARBUCKS->misc, got %q", res[4].CategoryID)
	}
	if res[5].CategoryID != "dining" || res[6].CategoryID != "income" || res[7].CategoryID != "taxes" {
		t.Fatalf("unexpected sub-brand/directional matches: uber_eats=%q irs_ref=%q irs_pay=%q", res[5].CategoryID, res[6].CategoryID, res[7].CategoryID)
	}

	// 2. End-to-end self-learning parser:
	//    - Month 1: zero accounts, LLM parses + synthesizes auto_nebula_rewards -> saved to parsers.yaml & bound in accounts.yaml.
	//    - Month 2 (in the SAME ScanOnce!): parsed deterministically by auto_nebula_rewards with ZERO LLM calls.
	//    - Month 3 (redesigned layout): auto_nebula_rewards fails -> falls back to LLM cleanly.
	tmp := t.TempDir()
	cfg := config.DefaultConfig(tmp)
	cfg.StableWaitSec = 0
	cfg.LLM.BaseURL = "http://127.0.0.1:11434/v1"
	cfg.LLM.Model = "qwen4:latest"
	cfg.LLM.FallbackParse = true

	st, err := store.Open(cfg.DataDir, 5)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	reg, _ := pdf.NewRegistry(nil)
	llmProf := &countingLLMProfile{}
	reg.Register(llmProf)
	syn := &stubSynthesizer{}

	ing, _ := ingest.New(cfg, st, reg)
	ing.SetSynthesizer(syn)

	inbox := filepath.Join(cfg.SyncDir, "Inbox")
	_ = pdf.WriteSyntheticPDF(filepath.Join(inbox, "01_nebula_sep.pdf"), []string{
		"Nebula Bank Statement",
		"Account Ending In: 9041",
		"Cycle Closed: 2026-09-28",
		"Prev Bal: $0.00",
		"Credits: $0.00",
		"Charges: $85.00",
		"Curr Bal: $85.00",
		"",
		"2026-09-10   NEBULA CAFE   85.00",
	})
	_ = pdf.WriteSyntheticPDF(filepath.Join(inbox, "02_nebula_oct.pdf"), []string{
		"Nebula Bank Statement",
		"Account Ending In: 9041",
		"Cycle Closed: 2026-10-28",
		"Prev Bal: $85.00",
		"Credits: $85.00",
		"Charges: $120.00",
		"Curr Bal: $120.00",
		"",
		"2026-10-05   TRADER JOE'S #114    120.00",
		"2026-10-20   PAYMENT THANK YOU    -85.00",
	})

	sum := ing.ScanOnce(context.Background())
	if sum.Ingested != 2 || sum.NeedsReview != 0 {
		t.Fatalf("expected 2 ingested (Month 1 learned + Month 2 deterministic), got %+v", sum)
	}
	if llmProf.calls != 1 {
		t.Fatalf("expected Month 2 to parse deterministically (only 1 LLM parse call total), got %d", llmProf.calls)
	}
	if syn.calls != 1 {
		t.Fatalf("expected 1 parser synthesis call, got %d", syn.calls)
	}
	if len(st.Parsers()) != 1 || st.Parsers()[0].Name != "auto_nebula_rewards" {
		t.Fatalf("expected auto_nebula_rewards persisted in parsers.yaml, got %+v", st.Parsers())
	}
	if accts := st.Accounts(); len(accts) != 1 || accts[0].ParserProfile != "auto_nebula_rewards" {
		t.Fatalf("expected account bound to auto_nebula_rewards, got %+v", accts)
	}

	// Verify parsers.yaml reloads cleanly across restart
	st2, err := store.Open(cfg.DataDir, 5)
	if err != nil || len(st2.Parsers()) != 1 {
		t.Fatalf("expected parsers.yaml to survive Store reload: err=%v parsers=%+v", err, st2.Parsers())
	}

	// Month 3: redesigned template ("Statement Date:" instead of "Cycle Closed:") -> deterministic parser misses -> LLM fallback catches it!
	_ = pdf.WriteSyntheticPDF(filepath.Join(inbox, "03_nebula_nov_redesign.pdf"), []string{
		"Nebula Bank Statement",
		"Account Ending In: 9041",
		"Statement Date: 2026-11-28",
		"Prev Bal: $0.00",
		"Charges: $85.00",
		"Curr Bal: $85.00",
		"2026-11-12   NEBULA CAFE   85.00",
	})
	sum2 := ing.ScanOnce(context.Background())
	if sum2.Ingested != 1 || llmProf.calls != 2 {
		t.Fatalf("expected redesigned Month 3 to fall back to LLM (ingested=1, llm calls=2), got sum=%+v calls=%d", sum2, llmProf.calls)
	}
}
