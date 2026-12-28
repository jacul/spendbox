package web

import (
	"crypto/rand"
	"crypto/subtle"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"spendbox/internal/analytics"
	"spendbox/internal/auth"
	"spendbox/internal/categorizer"
	"spendbox/internal/config"
	"spendbox/internal/ingest"
	"spendbox/internal/model"
	"spendbox/internal/store"
	"spendbox/internal/updater"
)

//go:embed static/*
var staticFS embed.FS

const sessionCookieName = "spendbox_session"

// Options configures optional built-in authentication and local internal triggers.
type Options struct {
	PasswordHash  string // PBKDF2 hash from `spendbox hash-password` (empty = auth disabled, e.g. demo mode)
	InternalToken string // Local-only token allowing spendbox-sync.service to trigger POST /api/scan
}

type session struct {
	CSRFToken string    `json:"csrf_token"`
	ExpiresAt time.Time `json:"expires_at"`
}

// Server exposes the SpendBox Web UI and JSON API.
type Server struct {
	version       string
	store         *store.Store
	catEngine     *categorizer.Engine
	ingester      *ingest.Service
	updater       *updater.Manager
	passwordHash  string
	internalToken string
	anonCSRF      string // Used only when passwordHash == "" (demo/local mode)

	mu           sync.Mutex
	sessions     map[string]session
	failedLogins int
	lockouts     int // consecutive lockouts, for exponential backoff
	lockedUntil  time.Time
	undos        []undoEntry // recent label and rule changes, newest last
	loginMu      sync.Mutex  // serializes password verification so parallel guesses cannot bypass the lockout

	mux *http.ServeMux
}

// maxRequestBody caps every request body (the API only accepts small JSON documents).
const maxRequestBody = 1 << 20

// New constructs the HTTP server with optional password auth and CSRF protection.
func New(version string, st *store.Store, cat *categorizer.Engine, ing *ingest.Service, upd *updater.Manager, opts ...Options) *Server {
	var opt Options
	if len(opts) > 0 {
		opt = opts[0]
	}
	s := &Server{
		version:       version,
		store:         st,
		catEngine:     cat,
		ingester:      ing,
		updater:       upd,
		passwordHash:  strings.TrimSpace(opt.PasswordHash),
		internalToken: strings.TrimSpace(opt.InternalToken),
		anonCSRF:      randomToken(),
		sessions:      make(map[string]session),
		mux:           http.NewServeMux(),
	}
	s.loadSessions()
	s.routes()
	return s
}

func (s *Server) sessionPath() string {
	if s.store == nil || s.store.DataDir() == "" {
		return ""
	}
	return filepath.Join(s.store.DataDir(), "state", "sessions.json")
}

func (s *Server) loadSessions() {
	if !s.authEnabled() {
		return
	}
	p := s.sessionPath()
	if p == "" {
		return
	}
	if info, err := os.Lstat(p); err != nil || info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return
	}
	raw, err := os.ReadFile(p)
	if err != nil {
		return
	}
	var saved map[string]session
	if err := json.Unmarshal(raw, &saved); err != nil {
		return
	}
	now := time.Now()
	s.mu.Lock()
	for k, v := range saved {
		if k != "" && v.CSRFToken != "" && now.Before(v.ExpiresAt) {
			s.sessions[k] = v
		}
	}
	s.mu.Unlock()
}

func (s *Server) saveSessionsLocked() {
	if !s.authEnabled() {
		return
	}
	p := s.sessionPath()
	if p == "" {
		return
	}
	now := time.Now()
	active := make(map[string]session, len(s.sessions))
	for k, v := range s.sessions {
		if now.Before(v.ExpiresAt) {
			active[k] = v
		} else {
			delete(s.sessions, k)
		}
	}
	raw, err := json.Marshal(active)
	if err != nil {
		return
	}
	_ = config.WriteFileAtomic(p, raw, 0o600)
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Referrer-Policy", "same-origin")
	if r.Body != nil {
		r.Body = http.MaxBytesReader(w, r.Body, maxRequestBody)
	}
	s.mux.ServeHTTP(w, r)
}

func (s *Server) routes() {
	s.mux.HandleFunc("GET /healthz", s.handleHealth)
	s.mux.HandleFunc("GET /api/auth/status", s.handleAuthStatus)
	s.mux.HandleFunc("POST /api/auth/login", s.handleLogin)
	s.mux.HandleFunc("POST /api/auth/logout", s.withAuth(s.withCSRF(s.handleLogout)))

	s.mux.HandleFunc("GET /api/bootstrap", s.withAuth(s.handleBootstrap))
	s.mux.HandleFunc("GET /api/summary", s.withAuth(s.handleSummary))
	s.mux.HandleFunc("GET /api/insights", s.withAuth(s.handleInsights))
	s.mux.HandleFunc("GET /api/transactions", s.withAuth(s.handleTransactions))
	s.mux.HandleFunc("GET /api/statements", s.withAuth(s.handleStatements))
	s.mux.HandleFunc("GET /api/needs-review", s.withAuth(s.handleNeedsReview))
	s.mux.HandleFunc("GET /api/rules", s.withAuth(s.handleGetRules))
	s.mux.HandleFunc("GET /api/update/status", s.withAuth(s.handleUpdateStatus))

	// Auth + CSRF-protected write endpoints
	s.mux.HandleFunc("POST /api/categories", s.withAuth(s.withCSRF(s.handleAddCategory)))
	s.mux.HandleFunc("POST /api/label", s.withAuth(s.withCSRF(s.handleLabel)))
	s.mux.HandleFunc("DELETE /api/label/{id}", s.withAuth(s.withCSRF(s.handleClearLabel)))
	s.mux.HandleFunc("POST /api/undo", s.withAuth(s.withCSRF(s.handleUndo)))
	s.mux.HandleFunc("POST /api/rules", s.withAuth(s.withCSRF(s.handleAddRule)))
	s.mux.HandleFunc("DELETE /api/rules/{id}", s.withAuth(s.withCSRF(s.handleDeleteRule)))
	s.mux.HandleFunc("POST /api/scan", s.withAuthOrInternal(s.handleScan))
	s.mux.HandleFunc("POST /api/needs-review/dismiss", s.withAuth(s.withCSRF(s.handleDismissReview)))
	s.mux.HandleFunc("POST /api/update/check", s.withAuth(s.withCSRF(s.handleUpdateCheck)))
	s.mux.HandleFunc("POST /api/update/trigger", s.withAuth(s.withCSRF(s.handleUpdateTrigger)))

	sub, _ := fs.Sub(staticFS, "static")
	fileServer := http.FileServer(http.FS(sub))
	s.mux.Handle("/", fileServer)
}

func (s *Server) authEnabled() bool {
	return s.passwordHash != ""
}

func (s *Server) currentSession(r *http.Request) (string, session, bool) {
	if !s.authEnabled() {
		return "", session{CSRFToken: s.anonCSRF}, true
	}
	c, err := r.Cookie(sessionCookieName)
	if err != nil || c.Value == "" {
		return "", session{}, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	sess, ok := s.sessions[c.Value]
	if !ok || time.Now().After(sess.ExpiresAt) {
		if ok {
			delete(s.sessions, c.Value)
			s.saveSessionsLocked()
		}
		return "", session{}, false
	}
	return c.Value, sess, true
}

func (s *Server) withAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if _, _, ok := s.currentSession(r); !ok {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "authentication required"})
			return
		}
		next(w, r)
	}
}

func (s *Server) withCSRF(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		_, sess, ok := s.currentSession(r)
		if !ok {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "authentication required"})
			return
		}
		got := r.Header.Get("X-SpendBox-CSRF")
		if subtle.ConstantTimeCompare([]byte(got), []byte(sess.CSRFToken)) != 1 {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "invalid or missing CSRF token"})
			return
		}
		next(w, r)
	}
}

func (s *Server) withAuthOrInternal(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.internalToken != "" {
			got := r.Header.Get("X-SpendBox-Internal-Token")
			if subtle.ConstantTimeCompare([]byte(got), []byte(s.internalToken)) == 1 {
				next(w, r)
				return
			}
		}
		s.withAuth(s.withCSRF(next))(w, r)
	}
}

func (s *Server) handleAuthStatus(w http.ResponseWriter, r *http.Request) {
	_, _, authed := s.currentSession(r)
	writeJSON(w, http.StatusOK, map[string]any{
		"auth_enabled":  s.authEnabled(),
		"authenticated": authed,
		"version":       s.version,
	})
}

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	if !s.authEnabled() {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
		return
	}
	// One verification at a time: parallel requests queue here instead of all racing past the lockout check.
	s.loginMu.Lock()
	defer s.loginMu.Unlock()
	s.mu.Lock()
	if time.Now().Before(s.lockedUntil) {
		wait := int(time.Until(s.lockedUntil).Seconds()) + 1
		s.mu.Unlock()
		writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": "too many failed attempts; wait a few seconds", "retry_after": time.Duration(wait * int(time.Second)).String()})
		return
	}
	s.mu.Unlock()

	var body struct {
		Password string `json:"password"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON"})
		return
	}
	if !auth.VerifyPassword(body.Password, s.passwordHash) {
		s.mu.Lock()
		s.failedLogins++
		if s.failedLogins >= 5 {
			// 30s, 60s, 120s, ... capped at 15 minutes.
			backoff := 30 * time.Second << min(s.lockouts, 5)
			if backoff > 15*time.Minute {
				backoff = 15 * time.Minute
			}
			s.lockedUntil = time.Now().Add(backoff)
			s.lockouts++
			s.failedLogins = 0
		}
		s.mu.Unlock()
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid password"})
		return
	}

	sid := randomToken()
	csrf := randomToken()
	exp := time.Now().Add(7 * 24 * time.Hour)
	s.mu.Lock()
	s.failedLogins = 0
	s.lockouts = 0
	s.sessions[sid] = session{CSRFToken: csrf, ExpiresAt: exp}
	s.saveSessionsLocked()
	s.mu.Unlock()

	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    sid,
		Path:     "/",
		Expires:  exp,
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
		Secure:   r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https"),
	})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	if sid, _, ok := s.currentSession(r); ok && sid != "" {
		s.mu.Lock()
		delete(s.sessions, sid)
		s.saveSessionsLocked()
		s.mu.Unlock()
	}
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
	})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) projectedTransactions() []model.Transaction {
	return s.catEngine.Apply(s.store.AllRawTransactions(), s.store.Rules(), s.store.Overrides())
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"status":  "ok",
		"version": s.version,
		"time":    time.Now().UTC(),
	})
}

func (s *Server) handleBootstrap(w http.ResponseWriter, r *http.Request) {
	_, sess, _ := s.currentSession(r)
	writeJSON(w, http.StatusOK, map[string]any{
		"version":      s.version,
		"auth_enabled": s.authEnabled(),
		"csrf_token":   sess.CSRFToken,
		"accounts":     s.store.Accounts(),
		"categories":   s.store.Categories(),
		"needs_review": s.store.NeedsReview(),
		"update":       s.updater.Status(),
		"sync_status":  s.store.ReadSyncStatus(),
	})
}

func (s *Server) handleSummary(w http.ResponseWriter, r *http.Request) {
	g := analytics.Granularity(r.URL.Query().Get("granularity"))
	if g == "" {
		g = analytics.GranularityMonthly
	}
	period := r.URL.Query().Get("period")
	if period == "" {
		period = "all"
	}
	txs := s.projectedTransactions()
	res := analytics.Compute(txs, s.store.Categories(), g, period, len(s.store.Statements()))
	writeJSON(w, http.StatusOK, res)
}

// handleInsights compares one period with earlier ones. Without a period, it selects the latest complete one.
func (s *Server) handleInsights(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	writeJSON(w, http.StatusOK, analytics.ComputeInsights(s.projectedTransactions(), s.store.Categories(), s.store.Statements(),
		analytics.Granularity(q.Get("granularity")), q.Get("period")))
}

func (s *Server) handleTransactions(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	g := analytics.Granularity(q.Get("granularity"))
	if g == "" {
		g = analytics.GranularityMonthly
	}
	period := q.Get("period")
	category := q.Get("category")
	account := q.Get("account")
	onlyUncat := q.Get("uncategorized") == "true"
	search := strings.ToLower(strings.TrimSpace(q.Get("q")))

	all := s.projectedTransactions()
	filtered := make([]model.Transaction, 0, len(all))
	for _, tx := range all {
		if period != "" && period != "all" && analytics.PeriodKey(tx.Date, g) != period {
			continue
		}
		if onlyUncat && tx.CategoryID != "" {
			continue
		}
		if category != "" && category != "all" {
			if category == "uncategorized" {
				if tx.CategoryID != "" {
					continue
				}
			} else if tx.CategoryID != category {
				continue
			}
		}
		if account != "" && account != "all" && tx.AccountSlug != account {
			continue
		}
		if search != "" && !strings.Contains(strings.ToLower(tx.Description), search) && !strings.Contains(strings.ToLower(tx.MerchantKey), search) {
			continue
		}
		filtered = append(filtered, tx)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"count":        len(filtered),
		"transactions": filtered,
	})
}

func (s *Server) handleLabel(w http.ResponseWriter, r *http.Request) {
	var body struct {
		TransactionID  string   `json:"transaction_id"`
		TransactionIDs []string `json:"transaction_ids"` // Labels more than one transaction in one step
		CategoryID     string   `json:"category_id"`
		Note           string   `json:"note"`
		SaveRule       bool     `json:"save_rule"`
		RulePattern    string   `json:"rule_pattern"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON body"})
		return
	}
	ids := body.TransactionIDs
	if body.TransactionID != "" {
		ids = append([]string{body.TransactionID}, ids...)
	}
	if len(ids) == 0 || slices.Contains(ids, "") || body.CategoryID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "transaction_id and category_id are required"})
		return
	}
	if !s.validCategory(body.CategoryID) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "unknown category_id"})
		return
	}

	before := s.projectedTransactions()
	var undos []store.Undo
	var savedRule *model.Rule
	if body.SaveRule {
		pattern := strings.TrimSpace(body.RulePattern)
		if pattern == "" {
			for _, tx := range before {
				if tx.ID == ids[0] {
					pattern = tx.MerchantKey
					break
				}
			}
		}
		if pattern != "" {
			rule := model.Rule{
				Pattern:    pattern,
				CategoryID: body.CategoryID,
				Source:     "user",
			}
			// Save the rule first: a rejected pattern must not leave a label behind.
			undo, err := s.store.SaveRule(rule)
			if err != nil {
				writeRuleError(w, err)
				return
			}
			undos = append(undos, undo)
			savedRule = &rule
		}
	}
	undo, err := s.store.SetOverrides(ids, body.CategoryID, body.Note)
	if err != nil {
		for _, u := range undos {
			_ = u()
		}
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	undos = append(undos, undo)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":            true,
		"saved_rule":    savedRule,
		"changed_count": s.countCategoryChanges(before),
		"undo_token":    s.rememberUndo(undos...),
	})
}

// handleClearLabel removes a manual label, so that rules decide the category again.
func (s *Server) handleClearLabel(w http.ResponseWriter, r *http.Request) {
	undo, err := s.store.ClearOverride(r.PathValue("id"))
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "undo_token": s.rememberUndo(undo)})
}

// countCategoryChanges reports how many transactions have a different category than in before.
func (s *Server) countCategoryChanges(before []model.Transaction) int {
	old := make(map[string]string, len(before))
	for _, tx := range before {
		old[tx.ID] = tx.CategoryID
	}
	n := 0
	for _, tx := range s.projectedTransactions() {
		if cat, ok := old[tx.ID]; ok && cat != tx.CategoryID {
			n++
		}
	}
	return n
}

// maxUndo limits how many recent changes stay in memory for POST /api/undo.
const maxUndo = 20

type undoEntry struct {
	token string
	steps []store.Undo
}

func (s *Server) rememberUndo(steps ...store.Undo) string {
	e := undoEntry{token: randomToken(), steps: steps}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.undos = append(s.undos, e)
	if len(s.undos) > maxUndo {
		s.undos = slices.Clone(s.undos[len(s.undos)-maxUndo:])
	}
	return e.token
}

func (s *Server) handleUndo(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Token string `json:"token"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Token == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "token required"})
		return
	}
	s.mu.Lock()
	i := slices.IndexFunc(s.undos, func(e undoEntry) bool { return e.token == body.Token })
	if i < 0 {
		s.mu.Unlock()
		writeJSON(w, http.StatusGone, map[string]string{"error": "this change is too old to undo"})
		return
	}
	steps := s.undos[i].steps
	s.undos = slices.Delete(s.undos, i, i+1)
	s.mu.Unlock()

	for _, step := range slices.Backward(steps) {
		if err := step(); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func writeRuleError(w http.ResponseWriter, err error) {
	status := http.StatusInternalServerError
	if errors.Is(err, store.ErrBroadRulePattern) || errors.Is(err, store.ErrInvalidRulePattern) {
		status = http.StatusBadRequest
	}
	writeJSON(w, status, map[string]string{"error": err.Error()})
}

func (s *Server) handleGetRules(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"rules": s.store.Rules()})
}

func (s *Server) handleAddCategory(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Name  string             `json:"name"`
		Kind  model.CategoryKind `json:"kind"`
		Color string             `json:"color"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON"})
		return
	}
	created, err := s.store.AddCategory(model.Category{
		Name:  body.Name,
		Kind:  body.Kind,
		Color: body.Color,
	})
	if err != nil {
		status := http.StatusBadRequest
		if errors.Is(err, store.ErrCategoryExists) {
			status = http.StatusConflict
		}
		writeJSON(w, status, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"ok":       true,
		"category": created,
	})
}

func (s *Server) validCategory(id string) bool {
	for _, c := range s.store.Categories() {
		if c.ID == id {
			return true
		}
	}
	return false
}

func (s *Server) handleAddRule(w http.ResponseWriter, r *http.Request) {
	var rule model.Rule
	if err := json.NewDecoder(r.Body).Decode(&rule); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON"})
		return
	}
	if strings.TrimSpace(rule.Pattern) == "" || strings.TrimSpace(rule.CategoryID) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "pattern and category_id are required"})
		return
	}
	if !s.validCategory(rule.CategoryID) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "unknown category_id"})
		return
	}
	rule.ID = "" // server-assigned; client IDs could collide and DeleteRule removes every match
	rule.Source = "user"
	before := s.projectedTransactions()
	undo, err := s.store.SaveRule(rule)
	if err != nil {
		writeRuleError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":            true,
		"changed_count": s.countCategoryChanges(before),
		"undo_token":    s.rememberUndo(undo),
	})
}

func (s *Server) handleDeleteRule(w http.ResponseWriter, r *http.Request) {
	before := s.projectedTransactions()
	undo, err := s.store.DeleteRule(r.PathValue("id"))
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":            true,
		"changed_count": s.countCategoryChanges(before),
		"undo_token":    s.rememberUndo(undo),
	})
}

func (s *Server) handleStatements(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"statements": s.store.Statements()})
}

func (s *Server) handleNeedsReview(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"items": s.store.NeedsReview()})
}

func (s *Server) handleDismissReview(w http.ResponseWriter, r *http.Request) {
	var body struct {
		SHA256 string `json:"sha256"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.SHA256 == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "sha256 required"})
		return
	}
	if err := s.store.DismissNeedsReview(body.SHA256); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleScan(w http.ResponseWriter, r *http.Request) {
	sum := s.ingester.ScanOnce(r.Context())
	writeJSON(w, http.StatusOK, sum)
}

func (s *Server) handleUpdateStatus(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.updater.Status())
}

func (s *Server) handleUpdateCheck(w http.ResponseWriter, r *http.Request) {
	st, err := s.updater.Check(r.Context())
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error(), "status": st})
		return
	}
	writeJSON(w, http.StatusOK, st)
}

func (s *Server) handleUpdateTrigger(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Version string `json:"version"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	target := strings.TrimSpace(body.Version)
	if target == "" {
		target = s.updater.Status().LatestVersion
	}
	if err := s.updater.QueueUpdate(target); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{
		"ok":     true,
		"status": s.updater.Status(),
	})
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func randomToken() string {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
