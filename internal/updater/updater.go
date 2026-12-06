package updater

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"spendbox/internal/config"
	"spendbox/internal/store"
)

var semverRe = regexp.MustCompile(`^v(\d+)\.(\d+)\.(\d+)$`)

// Status represents the cached GitHub release status and last update operation.
type Status struct {
	CurrentVersion  string    `json:"current_version"`
	LatestVersion   string    `json:"latest_version,omitempty"`
	UpdateAvailable bool      `json:"update_available"`
	ReleaseURL      string    `json:"release_url,omitempty"`
	ReleaseNotes    string    `json:"release_notes,omitempty"`
	Configured      bool      `json:"configured"`
	CheckedAt       time.Time `json:"checked_at,omitempty"`
	LastOpState     string    `json:"last_op_state,omitempty"`   // "", "queued", "applying", "succeeded", "failed"
	LastOpMessage   string    `json:"last_op_message,omitempty"`
	LastOpAt        time.Time `json:"last_op_at,omitempty"`
}

// Request is written to state/update-request.json by the unprivileged Web UI,
// which wakes spendbox-updater.path (root-owned one-shot systemd unit).
type Request struct {
	TargetVersion string    `json:"target_version"`
	RequestedAt   time.Time `json:"requested_at"`
}

// Manager checks GitHub Releases (read-only) and coordinates human-triggered updates.
type Manager struct {
	mu             sync.RWMutex
	currentVersion string
	cfg            config.UpdateConfig
	dataDir        string
	httpClient     *http.Client
	status         Status
}

// New creates an update Manager.
func New(currentVersion string, cfg config.UpdateConfig, dataDir string) *Manager {
	m := &Manager{
		currentVersion: currentVersion,
		cfg:            cfg,
		dataDir:        dataDir,
		httpClient:     &http.Client{Timeout: 20 * time.Second},
		status: Status{
			CurrentVersion: currentVersion,
			Configured:     strings.TrimSpace(cfg.GitHubRepo) != "",
		},
	}
	m.loadLastOp()
	return m
}

// Status returns the current cached update status (reading latest op state from disk).
func (m *Manager) Status() Status {
	m.mu.Lock()
	m.loadLastOp()
	st := m.status
	m.mu.Unlock()
	return st
}

// Check queries GitHub Releases API (supports private repo via read-only PAT env var).
func (m *Manager) Check(ctx context.Context) (Status, error) {
	if strings.TrimSpace(m.cfg.GitHubRepo) == "" {
		return m.Status(), nil
	}
	url := fmt.Sprintf("https://api.github.com/repos/%s/releases/latest", m.cfg.GitHubRepo)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return m.Status(), err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "spendbox/"+m.currentVersion)
	if tok := m.token(); tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}

	resp, err := m.httpClient.Do(req)
	if err != nil {
		return m.Status(), err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return m.Status(), fmt.Errorf("github releases API %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var rel struct {
		TagName string `json:"tag_name"`
		HTMLURL string `json:"html_url"`
		Body    string `json:"body"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&rel); err != nil {
		return m.Status(), err
	}

	m.mu.Lock()
	m.status.LatestVersion = rel.TagName
	m.status.ReleaseURL = rel.HTMLURL
	m.status.ReleaseNotes = rel.Body
	m.status.CheckedAt = time.Now().UTC()
	m.status.UpdateAvailable = isNewerSemver(rel.TagName, m.currentVersion)
	m.loadLastOp()
	out := m.status
	m.mu.Unlock()
	return out, nil
}

// QueueUpdate writes state/update-request.json (called by CSRF-protected Web UI button).
func (m *Manager) QueueUpdate(targetVersion string) error {
	if strings.TrimSpace(m.cfg.GitHubRepo) == "" {
		return fmt.Errorf("github_repo is not configured")
	}
	if !semverRe.MatchString(targetVersion) {
		return fmt.Errorf("invalid target version %q (expected vX.Y.Z)", targetVersion)
	}
	if !isNewerSemver(targetVersion, m.currentVersion) {
		return fmt.Errorf("target version %s is not newer than current %s (downgrades require CLI rollback)", targetVersion, m.currentVersion)
	}
	req := Request{
		TargetVersion: targetVersion,
		RequestedAt:   time.Now().UTC(),
	}
	raw, err := json.MarshalIndent(req, "", "  ")
	if err != nil {
		return err
	}
	if err := m.writeOpState("queued", fmt.Sprintf("Update to %s requested; waiting for spendbox-updater.service", targetVersion)); err != nil {
		return err
	}
	return config.WriteFileAtomic(m.requestPath(), raw, 0o644)
}

// ApplyQueuedRequest reads state/update-request.json and runs ApplyUpdate (invoked by root systemd unit).
func (m *Manager) ApplyQueuedRequest(ctx context.Context, st *store.Store) error {
	// Refuse symlinks on the request file before reading as root.
	if info, err := os.Lstat(m.requestPath()); err != nil {
		return fmt.Errorf("stat update request: %w", err)
	} else if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return fmt.Errorf("refusing non-regular update request file")
	}
	raw, err := os.ReadFile(m.requestPath())
	if err != nil {
		return fmt.Errorf("read update request: %w", err)
	}
	var req Request
	if err := json.Unmarshal(raw, &req); err != nil {
		_ = os.Remove(m.requestPath())
		return fmt.Errorf("invalid update request JSON: %w", err)
	}
	_ = os.Remove(m.requestPath())
	return m.ApplyUpdate(ctx, st, req.TargetVersion, false)
}

// ApplyUpdate downloads a specific release tag (or latest if empty) from the configured GitHub repo,
// verifies SHA256SUMS, backs up /data/finance, swaps the binary atomically, restarts systemd, and
// rolls back automatically if /healthz fails. Set allowDowngrade=true only via explicit CLI flag.
func (m *Manager) ApplyUpdate(ctx context.Context, st *store.Store, targetVersion string, allowDowngrade bool) error {
	if strings.TrimSpace(m.cfg.GitHubRepo) == "" {
		return fmt.Errorf("github_repo is not configured")
	}
	if targetVersion == "" {
		status, err := m.Check(ctx)
		if err != nil {
			_ = m.writeOpState("failed", err.Error())
			return err
		}
		targetVersion = status.LatestVersion
	}
	if !semverRe.MatchString(targetVersion) {
		err := fmt.Errorf("invalid version tag %q (expected vX.Y.Z)", targetVersion)
		_ = m.writeOpState("failed", err.Error())
		return err
	}
	if !allowDowngrade && !isNewerSemver(targetVersion, m.currentVersion) {
		err := fmt.Errorf("refusing non-upgrade %s (current: %s); use rollback or -force", targetVersion, m.currentVersion)
		_ = m.writeOpState("failed", err.Error())
		return err
	}
	_ = m.writeOpState("applying", fmt.Sprintf("Downloading and verifying %s...", targetVersion))

	// Fetch release metadata for the exact tag to locate private-repo API asset URLs.
	relURL := fmt.Sprintf("https://api.github.com/repos/%s/releases/tags/%s", m.cfg.GitHubRepo, targetVersion)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, relURL, nil)
	if err != nil {
		_ = m.writeOpState("failed", err.Error())
		return err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "spendbox/"+m.currentVersion)
	if tok := m.token(); tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	resp, err := m.httpClient.Do(req)
	if err != nil {
		_ = m.writeOpState("failed", err.Error())
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		err := fmt.Errorf("github tag %s lookup failed: HTTP %d", targetVersion, resp.StatusCode)
		_ = m.writeOpState("failed", err.Error())
		return err
	}
	var rel struct {
		Assets []struct {
			Name string `json:"name"`
			URL  string `json:"url"` // API asset URL works for private repos with Accept: application/octet-stream
		} `json:"assets"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&rel); err != nil {
		_ = m.writeOpState("failed", err.Error())
		return err
	}

	wantAsset := fmt.Sprintf("spendbox_%s_%s_%s.tar.gz", strings.TrimPrefix(targetVersion, "v"), runtime.GOOS, runtime.GOARCH)
	var tarballURL, sumsURL string
	for _, a := range rel.Assets {
		switch a.Name {
		case wantAsset:
			tarballURL = a.URL
		case "SHA256SUMS":
			sumsURL = a.URL
		}
	}
	if tarballURL == "" || sumsURL == "" {
		err := fmt.Errorf("release %s missing %s or SHA256SUMS", targetVersion, wantAsset)
		_ = m.writeOpState("failed", err.Error())
		return err
	}

	tmpDir, err := os.MkdirTemp("", "spendbox-update-*")
	if err != nil {
		_ = m.writeOpState("failed", err.Error())
		return err
	}
	defer os.RemoveAll(tmpDir)

	sumsPath := filepath.Join(tmpDir, "SHA256SUMS")
	tarPath := filepath.Join(tmpDir, wantAsset)
	if err := m.downloadAsset(ctx, sumsURL, sumsPath); err != nil {
		_ = m.writeOpState("failed", err.Error())
		return err
	}
	if err := m.downloadAsset(ctx, tarballURL, tarPath); err != nil {
		_ = m.writeOpState("failed", err.Error())
		return err
	}
	if err := verifyChecksum(tarPath, wantAsset, sumsPath); err != nil {
		_ = m.writeOpState("failed", err.Error())
		return err
	}

	newBinPath := filepath.Join(tmpDir, "spendbox")
	if err := extractBinary(tarPath, "spendbox", newBinPath); err != nil {
		_ = m.writeOpState("failed", err.Error())
		return err
	}

	// Pre-update backup snapshot of /data/finance.
	if st != nil {
		if _, err := st.CreateBackup("pre-update-" + targetVersion); err != nil {
			_ = m.writeOpState("failed", "pre-update backup failed: "+err.Error())
			return err
		}
	}

	// Swap binary atomically, preserving .prev for rollback.
	binPath := m.cfg.BinaryPath
	if binPath == "" {
		binPath = "/usr/local/bin/spendbox"
	}
	prevPath := binPath + ".prev"
	if err := copyBinary(binPath, prevPath); err != nil && !os.IsNotExist(err) {
		_ = m.writeOpState("failed", "save previous binary: "+err.Error())
		return err
	}
	stagePath := binPath + ".new"
	if err := copyBinary(newBinPath, stagePath); err != nil {
		_ = m.writeOpState("failed", "stage new binary: "+err.Error())
		return err
	}
	if err := os.Chmod(stagePath, 0o755); err != nil {
		_ = os.Remove(stagePath)
		_ = m.writeOpState("failed", err.Error())
		return err
	}
	if err := os.Rename(stagePath, binPath); err != nil {
		_ = os.Remove(stagePath)
		_ = m.writeOpState("failed", "install binary: "+err.Error())
		return err
	}

	// Restart systemd service and verify /healthz; rollback automatically if unhealthy.
	if m.cfg.ServiceName != "" {
		_ = m.writeOpState("applying", fmt.Sprintf("Restarting %s with %s...", m.cfg.ServiceName, targetVersion))
		if err := exec.CommandContext(ctx, "systemctl", "restart", m.cfg.ServiceName).Run(); err != nil {
			_ = m.Rollback(ctx)
			_ = m.writeOpState("failed", "restart failed (rolled back): "+err.Error())
			return err
		}
		if err := m.waitHealth(ctx, 10*time.Second); err != nil {
			_ = m.Rollback(ctx)
			_ = m.writeOpState("failed", "healthcheck failed (rolled back): "+err.Error())
			return err
		}
	}

	_ = m.writeOpState("succeeded", fmt.Sprintf("Updated to %s", targetVersion))
	return nil
}

// Rollback restores binary.prev and restarts the service.
func (m *Manager) Rollback(ctx context.Context) error {
	binPath := m.cfg.BinaryPath
	if binPath == "" {
		binPath = "/usr/local/bin/spendbox"
	}
	prevPath := binPath + ".prev"
	if _, err := os.Stat(prevPath); err != nil {
		return fmt.Errorf("no previous binary at %s: %w", prevPath, err)
	}
	if err := os.Rename(prevPath, binPath); err != nil {
		return err
	}
	if m.cfg.ServiceName != "" {
		return exec.CommandContext(ctx, "systemctl", "restart", m.cfg.ServiceName).Run()
	}
	return nil
}

func (m *Manager) waitHealth(ctx context.Context, timeout time.Duration) error {
	if m.cfg.HealthURL == "" {
		return nil
	}
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, m.cfg.HealthURL, nil)
		resp, err := m.httpClient.Do(req)
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return nil
			}
		}
		time.Sleep(500 * time.Millisecond)
	}
	return fmt.Errorf("healthcheck %s did not return 200 within %s", m.cfg.HealthURL, timeout)
}

func (m *Manager) downloadAsset(ctx context.Context, url, dst string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/octet-stream")
	req.Header.Set("User-Agent", "spendbox/"+m.currentVersion)
	if tok := m.token(); tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	resp, err := m.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("download %s: HTTP %d", dst, resp.StatusCode)
	}
	f, err := os.Create(dst)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = io.Copy(f, resp.Body)
	return err
}

func verifyChecksum(filePath, assetName, sumsPath string) error {
	raw, err := os.ReadFile(sumsPath)
	if err != nil {
		return err
	}
	expected := ""
	for _, line := range strings.Split(string(raw), "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 2 && strings.TrimPrefix(fields[1], "*") == assetName {
			expected = strings.ToLower(fields[0])
			break
		}
	}
	if expected == "" {
		return fmt.Errorf("%s not found in SHA256SUMS", assetName)
	}
	f, err := os.Open(filePath)
	if err != nil {
		return err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return err
	}
	actual := hex.EncodeToString(h.Sum(nil))
	if actual != expected {
		return fmt.Errorf("SHA256 mismatch for %s: expected %s, got %s", assetName, expected, actual)
	}
	return nil
}

func extractBinary(tarGzPath, wantName, dstPath string) error {
	f, err := os.Open(tarGzPath)
	if err != nil {
		return err
	}
	defer f.Close()
	gr, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	defer gr.Close()
	tr := tar.NewReader(gr)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		if filepath.Base(hdr.Name) == wantName && hdr.Typeflag == tar.TypeReg {
			out, err := os.OpenFile(dstPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o755)
			if err != nil {
				return err
			}
			_, copyErr := io.Copy(out, tr)
			closeErr := out.Close()
			if copyErr != nil {
				return copyErr
			}
			return closeErr
		}
	}
	return fmt.Errorf("binary %q not found in %s", wantName, tarGzPath)
}

func copyBinary(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o755)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(out, in)
	closeErr := out.Close()
	if copyErr != nil {
		return copyErr
	}
	return closeErr
}

func (m *Manager) token() string {
	if m.cfg.TokenEnv == "" {
		return ""
	}
	return strings.TrimSpace(os.Getenv(m.cfg.TokenEnv))
}

func (m *Manager) requestPath() string {
	return filepath.Join(m.dataDir, "state", "update-request.json")
}

func (m *Manager) statusPath() string {
	return filepath.Join(m.dataDir, "state", "update-status.json")
}

func (m *Manager) writeOpState(state, msg string) error {
	payload := struct {
		State   string    `json:"state"`
		Message string    `json:"message"`
		At      time.Time `json:"at"`
	}{
		State:   state,
		Message: msg,
		At:      time.Now().UTC(),
	}
	raw, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		return err
	}
	if err := config.WriteFileAtomic(m.statusPath(), raw, 0o644); err != nil {
		return err
	}
	// Preserve DataDir ownership when root updater writes status into state/.
	if di, err := os.Stat(m.dataDir); err == nil {
		if st, ok := di.Sys().(*syscall.Stat_t); ok && os.Geteuid() == 0 {
			_ = os.Chown(m.statusPath(), int(st.Uid), int(st.Gid))
		}
	}
	return nil
}

func (m *Manager) loadLastOp() {
	raw, err := os.ReadFile(m.statusPath())
	if err != nil {
		return
	}
	var payload struct {
		State   string    `json:"state"`
		Message string    `json:"message"`
		At      time.Time `json:"at"`
	}
	if err := json.Unmarshal(raw, &payload); err == nil {
		m.status.LastOpState = payload.State
		m.status.LastOpMessage = payload.Message
		m.status.LastOpAt = payload.At
	}
}

func isNewerSemver(latest, current string) bool {
	lm := semverRe.FindStringSubmatch(latest)
	cm := semverRe.FindStringSubmatch(current)
	if len(lm) != 4 || len(cm) != 4 {
		return latest != "" && latest != current
	}
	for i := 1; i <= 3; i++ {
		li, _ := strconv.Atoi(lm[i])
		ci, _ := strconv.Atoi(cm[i])
		if li != ci {
			return li > ci
		}
	}
	return false
}
