package web_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"spendbox/internal/categorizer"
	"spendbox/internal/config"
	"spendbox/internal/ingest"
	"spendbox/internal/model"
	"spendbox/internal/pdf"
	"spendbox/internal/store"
	"spendbox/internal/updater"
	"spendbox/internal/web"
)

type undoFixture struct {
	t    *testing.T
	st   *store.Store
	srv  *web.Server
	csrf string
}

func newUndoFixture(t *testing.T) *undoFixture {
	t.Helper()
	cfg := config.DefaultConfig(t.TempDir())
	cfg.StableWaitSec = 0
	st, err := store.Open(cfg.DataDir, 5)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	if err := st.SaveAccounts([]model.Account{{
		Slug: "summit-card", Name: "Summit", Institution: "Summit Card",
		Type: model.AccountCreditCard, Last4: "8821", ParserProfile: "standard_cc",
		MatchKeywords: []string{"Summit Card"},
	}}); err != nil {
		t.Fatalf("save accounts: %v", err)
	}
	reg, _ := pdf.NewRegistry(nil)
	ing, _ := ingest.New(cfg, st, reg)
	_ = pdf.WriteSyntheticPDF(filepath.Join(cfg.SyncDir, "Inbox", "stmt.pdf"), []string{
		"Summit Card Statement",
		"Account Ending In: 8821",
		"Statement Closing Date: 2026-11-28",
		"Previous Balance: $0.00",
		"Payments & Credits: $0.00",
		"Total Purchases: $72.00",
		"New Balance: $72.00",
		"",
		"2026-11-10   HARBOR YOGA STUDIO            12.00",
		"2026-11-12   HARBOR YOGA STUDIO            20.00",
		"2026-11-15   LITTLE OAK PRESCHOOL            40.00",
	})
	ing.ScanOnce(context.Background())
	if n := len(st.AllRawTransactions()); n != 3 {
		t.Fatalf("expected 3 transactions, got %d", n)
	}

	f := &undoFixture{t: t, st: st, srv: web.New("v0.1.0", st, categorizer.New(), ing, updater.New("v0.1.0", cfg.Update, cfg.DataDir))}
	var boot struct {
		CSRFToken string `json:"csrf_token"`
	}
	f.call(http.MethodGet, "/api/bootstrap", nil, http.StatusOK, &boot)
	f.csrf = boot.CSRFToken
	return f
}

func (f *undoFixture) call(method, path string, body any, wantCode int, out any) {
	f.t.Helper()
	raw, _ := json.Marshal(body)
	req := httptest.NewRequest(method, path, strings.NewReader(string(raw)))
	req.Header.Set("X-SpendBox-CSRF", f.csrf)
	rec := httptest.NewRecorder()
	f.srv.ServeHTTP(rec, req)
	if rec.Code != wantCode {
		f.t.Fatalf("%s %s: got %d %s, want %d", method, path, rec.Code, rec.Body.String(), wantCode)
	}
	if out != nil {
		if err := json.Unmarshal(rec.Body.Bytes(), out); err != nil {
			f.t.Fatalf("decode %s: %v", path, err)
		}
	}
}

type changeResponse struct {
	ChangedCount int    `json:"changed_count"`
	UndoToken    string `json:"undo_token"`
}

func (f *undoFixture) undo(token string) {
	f.t.Helper()
	f.call(http.MethodPost, "/api/undo", map[string]string{"token": token}, http.StatusOK, nil)
}

// saved returns the labels and rules as they are on disk, so that the tests also check the saved files.
func (f *undoFixture) saved() (map[string]string, []model.Rule) {
	f.t.Helper()
	if err := f.st.Reload(); err != nil {
		f.t.Fatalf("reload: %v", err)
	}
	labels := map[string]string{}
	for id, ov := range f.st.Overrides() {
		labels[id] = ov.CategoryID
	}
	return labels, f.st.Rules()
}

func (f *undoFixture) idsOf(merchant string) []string {
	var ids []string
	for _, tx := range f.st.AllRawTransactions() {
		if strings.Contains(tx.Description, merchant) {
			ids = append(ids, tx.ID)
		}
	}
	return ids
}

func TestUndoRestoresLabelsAndRules(t *testing.T) {
	f := newUndoFixture(t)
	yoga := f.idsOf("YOGA")
	_, startRules := f.saved()

	// A group label changes all its transactions, and one undo restores them.
	var res changeResponse
	f.call(http.MethodPost, "/api/label", map[string]any{"transaction_ids": yoga, "category_id": "health"}, http.StatusOK, &res)
	if labels, _ := f.saved(); res.ChangedCount != 2 || len(labels) != 2 {
		t.Fatalf("group label: changed=%d labels=%v", res.ChangedCount, labels)
	}
	f.undo(res.UndoToken)
	if labels, _ := f.saved(); len(labels) != 0 {
		t.Fatalf("undo must remove the labels, got %v", labels)
	}
	f.call(http.MethodPost, "/api/undo", map[string]string{"token": res.UndoToken}, http.StatusGone, nil)

	// Undo of a second label brings back the first label.
	f.call(http.MethodPost, "/api/label", map[string]any{"transaction_id": yoga[0], "category_id": "health"}, http.StatusOK, nil)
	f.call(http.MethodPost, "/api/label", map[string]any{"transaction_id": yoga[0], "category_id": "misc"}, http.StatusOK, &res)
	f.undo(res.UndoToken)
	if labels, _ := f.saved(); labels[yoga[0]] != "health" {
		t.Fatalf("undo must restore the earlier label, got %v", labels)
	}

	// A label can be removed, and that can be undone too.
	f.call(http.MethodDelete, "/api/label/"+yoga[0], nil, http.StatusOK, &res)
	if labels, _ := f.saved(); len(labels) != 0 {
		t.Fatalf("label must be gone, got %v", labels)
	}
	f.undo(res.UndoToken)
	if labels, _ := f.saved(); labels[yoga[0]] != "health" {
		t.Fatalf("undo must restore the removed label, got %v", labels)
	}
	f.call(http.MethodDelete, "/api/label/"+yoga[0], nil, http.StatusOK, nil)

	// "Label and save rule" is one change: one undo removes the rule and the label.
	f.call(http.MethodPost, "/api/label", map[string]any{
		"transaction_id": yoga[0], "category_id": "health", "save_rule": true, "rule_pattern": "HARBOR YOGA",
	}, http.StatusOK, &res)
	if _, rules := f.saved(); res.ChangedCount != 2 || len(rules) != len(startRules)+1 {
		t.Fatalf("label with rule: changed=%d rules=%d", res.ChangedCount, len(rules))
	}
	f.undo(res.UndoToken)
	labels, rules := f.saved()
	if len(labels) != 0 || !reflect.DeepEqual(rules, startRules) {
		t.Fatalf("undo must restore labels and rules, got labels=%v rules=%d", labels, len(rules))
	}
}

func TestUndoRestoresRuleOrderAndSource(t *testing.T) {
	f := newUndoFixture(t)
	_, start := f.saved()

	// A deleted rule goes back to its earlier position, because the first match wins.
	var res changeResponse
	f.call(http.MethodDelete, "/api/rules/"+start[5].ID, nil, http.StatusOK, &res)
	if _, rules := f.saved(); len(rules) != len(start)-1 {
		t.Fatalf("expected one rule less, got %d", len(rules))
	}
	f.undo(res.UndoToken)
	if _, rules := f.saved(); !reflect.DeepEqual(rules, start) {
		t.Fatal("undo must put the deleted rule back at the same position")
	}

	// A changed starter rule becomes a starter rule again.
	f.call(http.MethodPost, "/api/rules", map[string]string{"pattern": start[5].Pattern, "category_id": "misc"}, http.StatusOK, &res)
	if _, rules := f.saved(); rules[5].Source != "user" || rules[5].CategoryID != "misc" {
		t.Fatalf("rule must change in place, got %+v", rules[5])
	}
	f.undo(res.UndoToken)
	if _, rules := f.saved(); !reflect.DeepEqual(rules, start) {
		t.Fatal("undo must restore the starter rule")
	}
}

func TestRejectedRuleLeavesNoLabel(t *testing.T) {
	f := newUndoFixture(t)
	id := f.idsOf("PRESCHOOL")[0]
	for _, pattern := range []string{"CHECK", "re:[", "re:"} {
		f.call(http.MethodPost, "/api/label", map[string]any{
			"transaction_id": id, "category_id": "misc", "save_rule": true, "rule_pattern": pattern,
		}, http.StatusBadRequest, nil)
		if labels, _ := f.saved(); len(labels) != 0 {
			t.Fatalf("pattern %q: a rejected rule must not save a label, got %v", pattern, labels)
		}
	}
	f.call(http.MethodPost, "/api/label", map[string]any{"category_id": "misc"}, http.StatusBadRequest, nil)
}
