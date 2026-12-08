package web_test

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"spendbox/internal/auth"
	"spendbox/internal/categorizer"
	"spendbox/internal/config"
	"spendbox/internal/ingest"
	"spendbox/internal/model"
	"spendbox/internal/pdf"
	"spendbox/internal/store"
	"spendbox/internal/updater"
	"spendbox/internal/web"
)

func TestWebAPICSRFLabelAndUpdateQueue(t *testing.T) {
	tmp := t.TempDir()
	cfg := config.DefaultConfig(tmp)
	cfg.StableWaitSec = 0
	cfg.Update.GitHubRepo = "owner/spendbox"

	st, err := store.Open(cfg.DataDir, 5)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	_ = st.SaveAccounts([]model.Account{{
		Slug: "summit-card", Name: "Summit", Institution: "Summit Card",
		Type: model.AccountCreditCard, Last4: "8821", ParserProfile: "standard_cc",
		MatchKeywords: []string{"Summit Card"},
	}})
	reg, _ := pdf.NewRegistry(nil)
	ing, _ := ingest.New(cfg, st, reg)
	_ = pdf.WriteSyntheticPDF(filepath.Join(cfg.SyncDir, "Inbox", "stmt.pdf"), []string{
		"Summit Card Statement",
		"Account Ending In: 8821",
		"Statement Closing Date: 2026-11-28",
		"Previous Balance: $0.00",
		"Payments & Credits: $0.00",
		"Total Purchases: $42.00",
		"New Balance: $42.00",
		"",
		"2026-11-10   SQ *BLUE BOTTLE COFFEE            12.00",
		"2026-11-15   SQ *BLUE BOTTLE COFFEE            30.00",
	})
	ing.ScanOnce(context.Background())

	upd := updater.New("v0.1.0", cfg.Update, cfg.DataDir)
	srv := web.New("v0.1.0", st, categorizer.New(), ing, upd)

	// 1. Bootstrap gives CSRF token
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/bootstrap", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("bootstrap status=%d", rec.Code)
	}
	var boot struct {
		CSRFToken string `json:"csrf_token"`
	}
	_ = json.NewDecoder(rec.Body).Decode(&boot)
	if boot.CSRFToken == "" {
		t.Fatal("missing csrf_token")
	}

	// 2. POST without CSRF token must be rejected (403)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/scan", nil))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 without CSRF token, got %d", rec.Code)
	}

	// 3. Label one Blue Bottle transaction with save_rule=true -> both transactions become "dining"
	txs := st.AllRawTransactions()
	if len(txs) != 2 {
		t.Fatalf("expected 2 txs, got %d", len(txs))
	}
	body, _ := json.Marshal(map[string]any{
		"transaction_id": txs[0].ID,
		"category_id":    "dining",
		"save_rule":      true,
		"rule_pattern":   "BLUE BOTTLE",
	})
	req := httptest.NewRequest(http.MethodPost, "/api/label", bytes.NewReader(body))
	req.Header.Set("X-SpendBox-CSRF", boot.CSRFToken)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("label failed: %d %s", rec.Code, rec.Body.String())
	}

	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/summary?granularity=monthly&period=2026-11", nil))
	var sum struct {
		UncategorizedCnt int   `json:"uncategorized_count"`
		TotalSpendCents  int64 `json:"total_spend_cents"`
	}
	_ = json.NewDecoder(rec.Body).Decode(&sum)
	if sum.UncategorizedCnt != 0 || sum.TotalSpendCents != 4200 {
		t.Fatalf("expected 0 uncategorized and 4200 cents spend, got %+v", sum)
	}

	// 3b. Create a new category on the fly and relabel a transaction into it
	catReq := httptest.NewRequest(http.MethodPost, "/api/categories", bytes.NewBufferString(`{"name":"Specialty Coffee","kind":"expense","color":"#8b5cf6"}`))
	catReq.Header.Set("X-SpendBox-CSRF", boot.CSRFToken)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, catReq)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create category failed: %d %s", rec.Code, rec.Body.String())
	}
	var catResp struct {
		Category model.Category `json:"category"`
	}
	_ = json.NewDecoder(rec.Body).Decode(&catResp)
	if catResp.Category.ID != "specialty-coffee" {
		t.Fatalf("expected slug specialty-coffee, got %+v", catResp.Category)
	}
	// Duplicate category must return 409 Conflict
	dupReq := httptest.NewRequest(http.MethodPost, "/api/categories", bytes.NewBufferString(`{"name":"specialty coffee"}`))
	dupReq.Header.Set("X-SpendBox-CSRF", boot.CSRFToken)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, dupReq)
	if rec.Code != http.StatusConflict {
		t.Fatalf("expected 409 for duplicate category, got %d", rec.Code)
	}
	// Invalid CSS/attribute injection color must return 400
	badColorReq := httptest.NewRequest(http.MethodPost, "/api/categories", bytes.NewBufferString(`{"name":"Evil","color":"red;width:999px"}`))
	badColorReq.Header.Set("X-SpendBox-CSRF", boot.CSRFToken)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, badColorReq)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid color, got %d", rec.Code)
	}
	// Relabel tx into the newly created category
	relabelBody, _ := json.Marshal(map[string]any{
		"transaction_id": txs[0].ID,
		"category_id":    catResp.Category.ID,
		"save_rule":      false,
	})
	relabelReq := httptest.NewRequest(http.MethodPost, "/api/label", bytes.NewReader(relabelBody))
	relabelReq.Header.Set("X-SpendBox-CSRF", boot.CSRFToken)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, relabelReq)
	if rec.Code != http.StatusOK {
		t.Fatalf("relabel to new category failed: %d %s", rec.Code, rec.Body.String())
	}

	// 3d. Reject overly broad "CHECK" rule pattern (400), verify ClearLLMRules, and verify external transfer analytics
	broadRuleReq := httptest.NewRequest(http.MethodPost, "/api/rules", bytes.NewBufferString(`{"pattern":"CHECK","category_id":"housing"}`))
	broadRuleReq.Header.Set("X-SpendBox-CSRF", boot.CSRFToken)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, broadRuleReq)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for overly broad CHECK rule, got %d %s", rec.Code, rec.Body.String())
	}
	if err := st.AddRule(model.Rule{Pattern: "LOCAL CORNER BAKERY", CategoryID: "dining", Source: "llm"}); err != nil {
		t.Fatalf("add llm rule: %v", err)
	}
	if cleared, err := st.ClearLLMRules(); err != nil || cleared != 1 {
		t.Fatalf("expected ClearLLMRules to remove 1 llm rule, got %d err=%v", cleared, err)
	}
	// Label the transaction as an unpaired external transfer and verify /api/summary surfaces it
	xferLabelReq := httptest.NewRequest(http.MethodPost, "/api/label", bytes.NewBufferString(
		`{"transaction_id":"`+txs[0].ID+`","category_id":"transfer","save_rule":false}`))
	xferLabelReq.Header.Set("X-SpendBox-CSRF", boot.CSRFToken)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, xferLabelReq)
	if rec.Code != http.StatusOK {
		t.Fatalf("label transfer failed: %d %s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/summary", nil))
	var sumAfter struct {
		ExternalTransfersOutCents int64 `json:"external_transfers_out_cents"`
		NetExternalTransfersCents int64 `json:"net_external_transfers_cents"`
	}
	_ = json.NewDecoder(rec.Body).Decode(&sumAfter)
	if sumAfter.ExternalTransfersOutCents != -txs[0].AmountCents || sumAfter.NetExternalTransfersCents != txs[0].AmountCents {
		t.Fatalf("expected unpaired transfer to report extOut=%d netExt=%d, got %+v", -txs[0].AmountCents, txs[0].AmountCents, sumAfter)
	}

	// 4. Update trigger rejects non-semver tags, rejects downgrades, and queues newer semver tags
	badReq := httptest.NewRequest(http.MethodPost, "/api/update/trigger", bytes.NewBufferString(`{"version":"../../evil"}`))
	badReq.Header.Set("X-SpendBox-CSRF", boot.CSRFToken)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, badReq)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid version tag, got %d", rec.Code)
	}

	downReq := httptest.NewRequest(http.MethodPost, "/api/update/trigger", bytes.NewBufferString(`{"version":"v0.0.9"}`))
	downReq.Header.Set("X-SpendBox-CSRF", boot.CSRFToken)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, downReq)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for downgrade version tag, got %d", rec.Code)
	}

	goodReq := httptest.NewRequest(http.MethodPost, "/api/update/trigger", bytes.NewBufferString(`{"version":"v0.2.0"}`))
	goodReq.Header.Set("X-SpendBox-CSRF", boot.CSRFToken)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, goodReq)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("expected 202 for valid update trigger, got %d %s", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(filepath.Join(cfg.DataDir, "state", "update-request.json")); err != nil {
		t.Fatalf("expected update-request.json to be written: %v", err)
	}
}

func TestPasswordAuthInternalScanAndSymlinkBackupDefense(t *testing.T) {
	tmp := t.TempDir()
	cfg := config.DefaultConfig(tmp)
	cfg.StableWaitSec = 0
	st, err := store.Open(cfg.DataDir, 5)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	reg, _ := pdf.NewRegistry(nil)
	ing, _ := ingest.New(cfg, st, reg)
	upd := updater.New("v0.1.0", cfg.Update, cfg.DataDir)

	hash, err := auth.HashPassword("super-secret-pass")
	if err != nil {
		t.Fatalf("hash password: %v", err)
	}
	srv := web.New("v0.1.0", st, categorizer.New(), ing, upd, web.Options{
		PasswordHash:  hash,
		InternalToken: "internal-sync-secret",
	})

	// Unauthenticated /api/bootstrap must return 401
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/bootstrap", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 unauthenticated bootstrap, got %d", rec.Code)
	}

	// Wrong password returns 401
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/auth/login", bytes.NewBufferString(`{"password":"wrong-password"}`)))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 wrong password, got %d", rec.Code)
	}

	// Correct password sets HttpOnly session cookie and unlocks /api/bootstrap
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/auth/login", bytes.NewBufferString(`{"password":"super-secret-pass"}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 login, got %d", rec.Code)
	}
	cookies := rec.Result().Cookies()
	if len(cookies) == 0 || !cookies[0].HttpOnly {
		t.Fatalf("expected HttpOnly session cookie, got %+v", cookies)
	}
	bootReq := httptest.NewRequest(http.MethodGet, "/api/bootstrap", nil)
	bootReq.AddCookie(cookies[0])
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, bootReq)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 authenticated bootstrap, got %d", rec.Code)
	}

	// Session persists across server restart (e.g. during self-update) and is excluded from backups
	srv2 := web.New("v0.1.2", st, categorizer.New(), ing, updater.New("v0.1.2", cfg.Update, cfg.DataDir), web.Options{
		PasswordHash:  hash,
		InternalToken: "internal-sync-secret",
	})
	statusReq := httptest.NewRequest(http.MethodGet, "/api/update/status", nil)
	statusReq.AddCookie(cookies[0])
	rec = httptest.NewRecorder()
	srv2.ServeHTTP(rec, statusReq)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected session to survive restart, got %d", rec.Code)
	}
	if backupPath, err := st.CreateBackup("session-exclude-test"); err != nil {
		t.Fatalf("backup failed: %v", err)
	} else {
		f, err := os.Open(backupPath)
		if err != nil {
			t.Fatalf("open backup: %v", err)
		}
		defer f.Close()
		gr, err := gzip.NewReader(f)
		if err != nil {
			t.Fatalf("gzip reader: %v", err)
		}
		defer gr.Close()
		tr := tar.NewReader(gr)
		for {
			hdr, err := tr.Next()
			if err == io.EOF {
				break
			}
			if err != nil {
				t.Fatalf("tar next: %v", err)
			}
			if filepath.Base(hdr.Name) == "sessions.json" {
				t.Fatalf("backup archive must not contain %s", hdr.Name)
			}
		}
	}

	// Internal token unlocks POST /api/scan without browser session/CSRF
	scanReq := httptest.NewRequest(http.MethodPost, "/api/scan", nil)
	scanReq.Header.Set("X-SpendBox-Internal-Token", "internal-sync-secret")
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, scanReq)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 internal scan, got %d", rec.Code)
	}

	// CreateBackup must refuse symlinks planted inside state/
	if err := os.Symlink("/etc/hostname", filepath.Join(cfg.DataDir, "state", "evil-link")); err != nil {
		t.Fatalf("create symlink: %v", err)
	}
	if _, err := st.CreateBackup("symlink-test"); err == nil {
		t.Fatal("expected CreateBackup to refuse symlink, but it succeeded")
	}
}
