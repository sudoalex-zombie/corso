package api

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/pquerna/otp/totp"

	"github.com/sudoalex-zombie/corso/server/internal/bundle"
	"github.com/sudoalex-zombie/corso/server/internal/config"
	"github.com/sudoalex-zombie/corso/server/internal/engine"
	"github.com/sudoalex-zombie/corso/server/internal/jobs"
	"github.com/sudoalex-zombie/corso/server/internal/sched"
	"github.com/sudoalex-zombie/corso/server/internal/secrets"
	"github.com/sudoalex-zombie/corso/server/internal/store"
)

type client struct {
	t    *testing.T
	base string
	hc   *http.Client
	csrf string
}

func (c *client) do(method, path string, body any) (int, map[string]any, []byte) {
	c.t.Helper()

	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}

	req, _ := http.NewRequest(method, c.base+path, rd)
	req.Header.Set("Content-Type", "application/json")

	if c.csrf != "" {
		req.Header.Set("X-CSRF-Token", c.csrf)
	}

	res, err := c.hc.Do(req)
	if err != nil {
		c.t.Fatal(err)
	}
	defer res.Body.Close()

	if v := res.Header.Get("X-CSRF-Token"); v != "" {
		c.csrf = v
	}

	raw, _ := io.ReadAll(res.Body)

	var m map[string]any
	_ = json.Unmarshal(raw, &m)

	return res.StatusCode, m, raw
}

func newTestServer(t *testing.T) (*Server, *client, config.Config) {
	t.Helper()

	dir := t.TempDir()
	cfg := config.Config{
		DataDir: dir + "/data", EtcDir: dir + "/etc", LogDir: dir + "/log",
		EnginePath: "/nonexistent", Listen: ":0", TLSMode: "off",
	}

	if err := cfg.EnsureDirs(); err != nil {
		t.Fatal(err)
	}

	box, err := secrets.LoadOrCreate(cfg.MasterKeyPath())
	if err != nil {
		t.Fatal(err)
	}

	st, err := store.Open(cfg.DBPath())
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { st.Close() })

	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	eng := &engine.Engine{Cfg: cfg, Box: box}
	mgr := jobs.NewManager(st, eng, cfg, log)
	srv := &Server{Cfg: cfg, Store: st, Box: box, Engine: eng, Jobs: mgr, Log: log, Started: time.Now()}
	srv.Sched = &sched.Scheduler{Store: st, Jobs: mgr, Log: log}

	_ = st.SetSetting(context.Background(), "install_id", "test-install")

	ts := httptest.NewServer(srv.Router())
	t.Cleanup(ts.Close)

	jar, _ := cookiejar.New(nil)

	return srv, &client{t: t, base: ts.URL + "/api/v1", hc: &http.Client{Jar: jar}}, cfg
}

func setupAdmin(t *testing.T, srv *Server, c *client, cfg config.Config) string {
	t.Helper()

	tok, err := EnsureSetupToken(context.Background(), srv.Store, cfg.SetupTokenPath())
	if err != nil || tok == "" {
		t.Fatalf("setup token: %q %v", tok, err)
	}

	code, m, _ := c.do("POST", "/setup/admin", map[string]any{"token": "wrong", "username": "admin", "password": "correct horse battery"})
	if code != 403 {
		t.Fatalf("wrong token: got %d", code)
	}

	code, m, raw := c.do("POST", "/setup/admin", map[string]any{"token": tok, "username": "admin", "password": "correct horse battery"})
	if code != 200 || m["totpSecret"] == nil {
		t.Fatalf("enroll: %d %s", code, raw)
	}

	sec := m["totpSecret"].(string)
	otp, _ := totp.GenerateCode(sec, time.Now())

	code, _, raw = c.do("POST", "/setup/admin", map[string]any{"token": tok, "username": "admin", "password": "correct horse battery", "totpSecret": sec, "totpCode": otp})
	if code != 200 {
		t.Fatalf("create admin: %d %s", code, raw)
	}

	if _, err := os.Stat(cfg.SetupTokenPath()); !os.IsNotExist(err) {
		t.Fatal("setup token file should be removed")
	}

	return sec
}

func TestEndToEnd(t *testing.T) {
	srv, c, cfg := newTestServer(t)
	sec := setupAdmin(t, srv, c, cfg)

	// Session works; writes need CSRF.
	if code, m, _ := c.do("GET", "/auth/me", nil); code != 200 || m["user"].(map[string]any)["username"] != "admin" {
		t.Fatalf("me: %d %v", code, m)
	}

	saved := c.csrf
	c.csrf = "nope"

	if code, _, _ := c.do("PUT", "/settings/general", map[string]string{"logs.retention_days": "10"}); code != 403 {
		t.Fatalf("csrf not enforced: %d", code)
	}

	c.csrf = saved

	// Fresh client: login needs the code.
	jar, _ := cookiejar.New(nil)
	c2 := &client{t: t, base: c.base, hc: &http.Client{Jar: jar}}

	if code, m, _ := c2.do("POST", "/auth/login", map[string]any{"username": "admin", "password": "correct horse battery"}); code != 200 || m["needCode"] != true {
		t.Fatalf("login step 1: %d %v", code, m)
	}

	otp, _ := totp.GenerateCode(sec, time.Now())
	if code, _, raw := c2.do("POST", "/auth/login", map[string]any{"username": "admin", "password": "correct horse battery", "code": otp}); code != 200 {
		t.Fatalf("login: %d %s", code, raw)
	}

	if code, _, _ := c2.do("POST", "/auth/login", map[string]any{"username": "admin", "password": "wrong password!!"}); code != 401 {
		t.Fatalf("bad login: %d", code)
	}

	// Settings.
	code, m, raw := c.do("PUT", "/settings/general", map[string]string{"logs.retention_days": "10", "schedule.bundle": "off", "health.token": "rotate"})
	if code != 200 || m["healthToken"] == nil {
		t.Fatalf("save general: %d %s", code, raw)
	}

	healthTok := m["healthToken"].(string)

	if code, _, _ := c.do("PUT", "/settings/general", map[string]string{"schedule.maintenance": "not cron"}); code != 400 {
		t.Fatalf("bad cron accepted: %d", code)
	}

	if code, _, _ := c.do("PUT", "/settings/general", map[string]string{"nope": "1"}); code != 400 {
		t.Fatalf("unknown key accepted: %d", code)
	}

	// Tenant and filesystem repo.
	code, m, raw = c.do("POST", "/tenants", map[string]any{
		"name": "Contoso", "azureTenantId": "00000000-0000-0000-0000-000000000001",
		"clientId": "00000000-0000-0000-0000-000000000002", "clientSecret": "s3cret-value-xyz", "secretExpires": time.Now().AddDate(0, 0, 10).Format("2006-01-02"),
	})
	if code != 200 && code != 201 {
		t.Fatalf("save tenant: %d %s", code, raw)
	}

	if strings.Contains(string(raw), "s3cret-value-xyz") {
		t.Fatal("secret echoed back")
	}

	tid := int64(m["id"].(float64))

	code, _, raw = c.do("POST", "/repos", map[string]any{
		"tenantId": tid, "name": "local", "kind": "filesystem", "path": cfg.DataDir + "/fsrepo", "passphrase": "repo-passphrase-123",
	})
	if code != 200 && code != 201 {
		t.Fatalf("save repo: %d %s", code, raw)
	}

	// Test mode refuses "all" policies.
	if err := srv.Store.UpsertResource(context.Background(), store.Resource{TenantID: tid, Kind: "user", GraphID: "g1", Name: "Test User", Email: "test@example.com"}); err != nil {
		t.Fatal(err)
	}

	rs, _ := srv.Store.Resources(context.Background(), tid, "", "")
	if len(rs) != 1 {
		t.Fatalf("resources: %d", len(rs))
	}

	if code, _, raw := c.do("PUT", "/settings/testmode", map[string]any{"enabled": true, "allowlist": []int64{rs[0].ID}, "blackout": "22:00-04:00"}); code != 200 {
		t.Fatalf("testmode: %d %s", code, raw)
	}

	if code, _, _ := c.do("POST", "/policies", map[string]any{"name": "all mail", "repoId": 1, "service": "exchange", "mode": "all", "schedule": "0 1 * * *", "enabled": true}); code < 400 {
		t.Fatalf("test mode allowed an all-resources policy: %d", code)
	}

	// Health: token works, wrong token does not; expiring secret shows yellow.
	req, _ := http.NewRequest("GET", c.base+"/health/summary", nil)
	req.Header.Set("Authorization", "Bearer "+healthTok)

	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}

	var h health
	_ = json.NewDecoder(res.Body).Decode(&h)
	res.Body.Close()

	if res.StatusCode != 200 || h.Status != "yellow" {
		t.Fatalf("health: %d %+v", res.StatusCode, h)
	}

	res, _ = http.Get(c.base + "/health/summary?token=wrong")
	res.Body.Close()

	if res.StatusCode != 401 {
		t.Fatalf("health with wrong token: %d", res.StatusCode)
	}

	if code, m, _ := c.do("GET", "/dashboard", nil); code != 200 || m["health"] == nil {
		t.Fatalf("dashboard: %d", code)
	}

	// Bundle: password, download, open, and the restore review.
	if code, _, _ := c.do("PUT", "/config/bundle-password", map[string]string{"password": "short"}); code != 400 {
		t.Fatal("short bundle password accepted")
	}

	if code, _, _ := c.do("PUT", "/config/bundle-password", map[string]string{"password": "bundle-password-long"}); code != 200 {
		t.Fatal("bundle password")
	}

	code, _, raw = c.do("POST", "/config/bundle", map[string]any{})
	if code != 200 {
		t.Fatalf("bundle download: %d %s", code, raw)
	}

	if bytes.Contains(raw, []byte("s3cret-value-xyz")) || bytes.Contains(raw, []byte("repo-passphrase-123")) {
		t.Fatal("bundle contains plaintext secrets")
	}

	contents, err := bundle.Open(raw, "bundle-password-long")
	if err != nil {
		t.Fatalf("open bundle: %v", err)
	}

	if _, err := bundle.Open(raw, "wrong-password-xx"); err == nil {
		t.Fatal("bundle opened with the wrong password")
	}

	// Restore into a fresh directory and check it comes up paused.
	dir2 := t.TempDir()
	cfg2 := config.Config{DataDir: dir2 + "/data", EtcDir: dir2 + "/etc", LogDir: dir2 + "/log"}

	if err := bundle.Install(contents, cfg2); err != nil {
		t.Fatalf("install: %v", err)
	}

	st2, err := store.Open(cfg2.DBPath())
	if err != nil {
		t.Fatal(err)
	}
	defer st2.Close()

	if v, _ := st2.Setting(context.Background(), "paused"); v != "1" {
		t.Fatal("restored server is not paused")
	}

	box2, err := secrets.LoadOrCreate(cfg2.MasterKeyPath())
	if err != nil {
		t.Fatal(err)
	}

	tn, err := st2.Tenant(context.Background(), tid)
	if err != nil {
		t.Fatal(err)
	}

	if s, err := box2.Open(tn.ClientSecret); err != nil || s != "s3cret-value-xyz" {
		t.Fatalf("restored secret: %q %v", s, err)
	}

	// Diagnostics must not leak secrets.
	code, _, raw = c.do("GET", "/diagnostics", nil)
	if code != 200 || bytes.Contains(raw, []byte("s3cret-value-xyz")) {
		t.Fatalf("diagnostics: %d leak=%v", code, bytes.Contains(raw, []byte("s3cret-value-xyz")))
	}

	if code, m, _ := c.do("GET", "/config/review", nil); code != 200 || m["repos"] == nil {
		t.Fatalf("review: %d", code)
	}

	if code, _, _ := c.do("POST", "/config/enable", map[string]any{"paused": true}); code != 200 {
		t.Fatal("pause")
	}

	if v, _ := srv.Store.Setting(context.Background(), "paused"); v != "1" {
		t.Fatal("pause not saved")
	}

	// Export: queue a job for an indexed backup; download refuses until done.
	_, _ = srv.Store.DB.Exec(`INSERT INTO backups(repo_id, backup_id, service, resource, started_at, status, bytes, items, errors)
		VALUES(1, 'bk1', 'exchange', 'test@example.com', '2026-01-01T00:00:00Z', 'Completed', 1, 1, 0)`)

	if code, m, _ := c.do("GET", "/backups?resource=test@", nil); code != 200 || m != nil {
		// list endpoint returns an array; m is nil for arrays
		t.Fatalf("backups search: %d", code)
	}

	code, m, raw = c.do("POST", "/repos/1/backups/bk1/export", map[string]any{})
	if code != 200 || m["jobId"] == nil {
		t.Fatalf("export: %d %s", code, raw)
	}

	jid := int64(m["jobId"].(float64))
	if code, _, _ := c.do("GET", "/jobs/"+strconv.FormatInt(jid, 10)+"/export", nil); code != 400 {
		t.Fatalf("download before finish: %d", code)
	}

	if code, m, _ := c.do("GET", "/settings/changes", nil); code != 200 && m == nil {
		t.Fatal("changes")
	}
}
