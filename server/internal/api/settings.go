package api

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/sudoalex-zombie/corso/server/internal/bundle"
	"github.com/sudoalex-zombie/corso/server/internal/engine"
	"github.com/sudoalex-zombie/corso/server/internal/jobs"
	"github.com/sudoalex-zombie/corso/server/internal/product"
	"github.com/sudoalex-zombie/corso/server/internal/sched"
	"github.com/sudoalex-zombie/corso/server/internal/secrets"
	"github.com/sudoalex-zombie/corso/server/internal/store"
)

func chiParam(r *http.Request, name string) string { return chi.URLParam(r, name) }

// ---------------------------------------------------------------------------
// general settings
// ---------------------------------------------------------------------------

// generalKeys are the editable non-secret settings and their defaults.
var generalKeys = map[string]string{
	"jobs.concurrency_per_repo": "1",
	"logs.retention_days":       "30",
	"schedule.maintenance":      sched.DefaultMaintenance,
	"schedule.discovery":        sched.DefaultDiscovery,
	"schedule.bundle":           sched.DefaultBundle,
	"bundle.keep_local":         "14",
	"bundle.keep_s3":            "30",
	"bundle.s3_repo":            "", // repo id whose bucket holds bundles; "" = first S3 repo
	"secret.warn_days":          "30",
	"display.name":              "",
	"engine.fetch_parallelism":  "", // empty = engine default
	"exports.retention_days":    "7",
}

type settingsView struct {
	General        map[string]string `json:"general"`
	TestMode       jobs.TestMode     `json:"testMode"`
	Server         serverSettings    `json:"server"`
	BundlePassword bool              `json:"bundlePasswordSet"`
	HealthToken    string            `json:"healthTokenHint"`
	Paused         bool              `json:"paused"`
	RestoredFrom   string            `json:"restoredFrom"`
	InstallID      string            `json:"installId"`
	Version        string            `json:"version"`
	Paths          map[string]string `json:"paths"`
}

func (s *Server) handleSettings(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	all, err := s.Store.Settings(ctx)
	if err != nil {
		s.fail(w, err)
		return
	}

	v := settingsView{
		General:        map[string]string{},
		TestMode:       jobs.LoadTestMode(ctx, s.Store),
		Server:         s.loadServerSettings(),
		BundlePassword: all["bundle.password"] != "",
		Paused:         all["paused"] == "1",
		RestoredFrom:   all["restored_from"],
		InstallID:      all["install_id"],
		Version:        product.Version,
		Paths: map[string]string{
			"data":   s.Cfg.DataDir,
			"etc":    s.Cfg.EtcDir,
			"logs":   s.Cfg.LogDir,
			"engine": s.Cfg.EnginePath,
		},
	}

	if tok, err := s.Box.Open(all["health.token"]); err == nil && tok != "" {
		v.HealthToken = secrets.Hint(tok)
	}

	for k, def := range generalKeys {
		if val, ok := all[k]; ok && val != "" {
			v.General[k] = val
		} else {
			v.General[k] = def
		}
	}

	writeJSON(w, 200, v)
}

func validateGeneral(k, v string) error {
	switch k {
	case "jobs.concurrency_per_repo":
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 4 {
			return errors.New("concurrency must be 1 to 4")
		}
	case "logs.retention_days", "exports.retention_days", "bundle.keep_local", "bundle.keep_s3", "secret.warn_days":
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 3650 {
			return fmt.Errorf("%s must be a number from 1 to 3650", k)
		}
	case "schedule.maintenance", "schedule.discovery", "schedule.bundle":
		if v != "off" {
			if err := sched.Validate(v); err != nil {
				return fmt.Errorf("%s: %w", k, err)
			}
		}
	case "engine.fetch_parallelism":
		if v != "" {
			n, err := strconv.Atoi(v)
			if err != nil || n < 1 || n > 16 {
				return errors.New("fetch parallelism must be empty (default) or 1 to 16")
			}
		}
	case "bundle.s3_repo":
		if v != "" {
			if _, err := strconv.ParseInt(v, 10, 64); err != nil {
				return errors.New("bundle.s3_repo must be a repo id")
			}
		}
	}

	return nil
}

func (s *Server) handleSaveGeneral(w http.ResponseWriter, r *http.Request) {
	var req map[string]string
	if err := readJSON(r, &req); err != nil {
		writeErr(w, 400, err.Error())
		return
	}

	ctx := r.Context()

	// Health token rotation is a pseudo-setting; the new token is shown once.
	var tok string

	if req["health.token"] == "rotate" {
		tok = secrets.RandomToken(24)

		sealed, err := s.Box.Seal(tok)
		if err != nil {
			s.fail(w, err)
			return
		}

		_ = s.Store.SetSetting(ctx, "health.token", sealed)
		s.logChange(r, "rotated health check token")
	}

	delete(req, "health.token")

	var changed []string

	keys := make([]string, 0, len(req))
	for k := range req {
		keys = append(keys, k)
	}

	sort.Strings(keys)

	for _, k := range keys {
		if _, ok := generalKeys[k]; !ok {
			writeErr(w, 400, "unknown setting "+k)
			return
		}

		v := strings.TrimSpace(req[k])
		if err := validateGeneral(k, v); err != nil {
			writeErr(w, 400, err.Error())
			return
		}
	}

	for _, k := range keys {
		v := strings.TrimSpace(req[k])

		old, _ := s.Store.Setting(ctx, k)
		if old == v {
			continue
		}

		if err := s.Store.SetSetting(ctx, k, v); err != nil {
			s.fail(w, err)
			return
		}

		changed = append(changed, k+"="+v)
	}

	if len(changed) > 0 {
		s.logChange(r, "settings: "+strings.Join(changed, ", "))
		_ = s.Sched.Reload(ctx)
	}

	out := map[string]any{"changed": changed}
	if tok != "" {
		out["healthToken"] = tok // shown once
	}

	writeJSON(w, 200, out)
}

func (s *Server) handleSaveTestMode(w http.ResponseWriter, r *http.Request) {
	var tm jobs.TestMode
	if err := readJSON(r, &tm); err != nil {
		writeErr(w, 400, err.Error())
		return
	}

	if err := jobs.SaveTestMode(r.Context(), s.Store, tm); err != nil {
		writeErr(w, 400, err.Error())
		return
	}

	state := "off"
	if tm.Enabled {
		state = fmt.Sprintf("on, %d allowed resources, blackout %q", len(tm.Allowlist), tm.Blackout)
	}

	s.logChange(r, "test mode "+state)
	writeJSON(w, 200, jobs.LoadTestMode(r.Context(), s.Store))
}

func (s *Server) handleChanges(w http.ResponseWriter, r *http.Request) {
	n, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	if n <= 0 || n > 1000 {
		n = 200
	}

	cs, err := s.Store.Changes(r.Context(), n)
	if err != nil {
		s.fail(w, err)
		return
	}

	writeJSON(w, 200, cs)
}

// ---------------------------------------------------------------------------
// server (bootstrap) settings: written to an env file systemd reads
// ---------------------------------------------------------------------------

type serverSettings struct {
	Listen  string `json:"listen"`
	TLSMode string `json:"tlsMode"`
	TLSCert string `json:"tlsCert"`
	TLSKey  string `json:"tlsKey"`
	// Pending is true when the env file differs from what is running.
	Pending bool `json:"pending"`
}

func (s *Server) envFile() string { return filepath.Join(s.Cfg.EtcDir, product.Slug+".env") }

func (s *Server) loadServerSettings() serverSettings {
	cur := serverSettings{Listen: s.Cfg.Listen, TLSMode: s.Cfg.TLSMode, TLSCert: s.Cfg.TLSCert, TLSKey: s.Cfg.TLSKey}
	file := cur

	if b, err := os.ReadFile(s.envFile()); err == nil {
		for _, line := range strings.Split(string(b), "\n") {
			k, v, ok := strings.Cut(strings.TrimSpace(line), "=")
			if !ok {
				continue
			}

			v = strings.Trim(v, `"`)

			switch k {
			case "LIBREARCA_LISTEN":
				file.Listen = v
			case "LIBREARCA_TLS":
				file.TLSMode = v
			case "LIBREARCA_TLS_CERT":
				file.TLSCert = v
			case "LIBREARCA_TLS_KEY":
				file.TLSKey = v
			}
		}
	}

	file.Pending = file.Listen != cur.Listen || file.TLSMode != cur.TLSMode ||
		file.TLSCert != cur.TLSCert || file.TLSKey != cur.TLSKey

	return file
}

var listenRe = regexp.MustCompile(`^[0-9a-zA-Z.\-\[\]:]*:[0-9]{1,5}$`)

func (s *Server) handleSaveServer(w http.ResponseWriter, r *http.Request) {
	var req serverSettings
	if err := readJSON(r, &req); err != nil {
		writeErr(w, 400, err.Error())
		return
	}

	if !listenRe.MatchString(req.Listen) {
		writeErr(w, 400, "listen must look like :8443 or 0.0.0.0:8443")
		return
	}

	switch req.TLSMode {
	case "self-signed", "off":
	case "files":
		for _, p := range []string{req.TLSCert, req.TLSKey} {
			if !filepath.IsAbs(p) {
				writeErr(w, 400, "certificate and key must be absolute paths")
				return
			}

			if _, err := os.Stat(p); err != nil {
				writeErr(w, 400, "cannot read "+p+": "+err.Error())
				return
			}
		}
	default:
		writeErr(w, 400, "tls mode must be self-signed, files or off")
		return
	}

	// Keep any other lines (data dir overrides etc) the installer wrote.
	var keep []string

	if b, err := os.ReadFile(s.envFile()); err == nil {
		for _, line := range strings.Split(strings.TrimRight(string(b), "\n"), "\n") {
			k, _, _ := strings.Cut(strings.TrimSpace(line), "=")
			switch k {
			case "LIBREARCA_LISTEN", "LIBREARCA_TLS", "LIBREARCA_TLS_CERT", "LIBREARCA_TLS_KEY":
				continue
			}

			if line != "" {
				keep = append(keep, line)
			}
		}
	}

	keep = append(keep,
		"LIBREARCA_LISTEN="+req.Listen,
		"LIBREARCA_TLS="+req.TLSMode,
		"LIBREARCA_TLS_CERT="+req.TLSCert,
		"LIBREARCA_TLS_KEY="+req.TLSKey,
	)

	if err := os.WriteFile(s.envFile(), []byte(strings.Join(keep, "\n")+"\n"), 0o640); err != nil {
		writeErr(w, 500, "cannot write "+s.envFile()+": "+err.Error())
		return
	}

	s.logChange(r, fmt.Sprintf("server settings saved: listen %s, tls %s", req.Listen, req.TLSMode))
	writeJSON(w, 200, s.loadServerSettings())
}

func (s *Server) handleApplyRestart(w http.ResponseWriter, r *http.Request) {
	running, _ := s.Store.Jobs(r.Context(), store.JobFilter{State: "running", Limit: 1})
	if len(running) > 0 && r.URL.Query().Get("force") != "1" {
		writeErr(w, 409, "jobs are running; restarting would interrupt them (add force to restart anyway)")
		return
	}

	s.logChange(r, "applied settings and restarted the server")
	writeJSON(w, 202, map[string]string{"status": "restarting"})

	if s.Restart != nil {
		go func() {
			time.Sleep(500 * time.Millisecond)
			s.Restart()
		}()
	}
}

// ---------------------------------------------------------------------------
// config bundles
// ---------------------------------------------------------------------------

func (s *Server) bundlePassword(ctx context.Context) (string, error) {
	sealed, _ := s.Store.Setting(ctx, "bundle.password")
	if sealed == "" {
		return "", errors.New("no bundle password set (Settings, Config backup)")
	}

	return s.Box.Open(sealed)
}

func (s *Server) handleSetBundlePassword(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Password string `json:"password"`
	}

	if err := readJSON(r, &req); err != nil {
		writeErr(w, 400, err.Error())
		return
	}

	if len(req.Password) < 12 {
		writeErr(w, 400, "use at least 12 characters; store this password outside the server")
		return
	}

	sealed, err := s.Box.Seal(req.Password)
	if err != nil {
		s.fail(w, err)
		return
	}

	if err := s.Store.SetSetting(r.Context(), "bundle.password", sealed); err != nil {
		s.fail(w, err)
		return
	}

	s.logChange(r, "bundle password changed")
	writeJSON(w, 200, map[string]bool{"ok": true})
}

func (s *Server) settingInt(ctx context.Context, key string, def int) int {
	v, _ := s.Store.Setting(ctx, key)
	if n, err := strconv.Atoi(v); err == nil && n > 0 {
		return n
	}

	return def
}

// writeLocalBundle stores a bundle in BundleDir and prunes old ones.
func (s *Server) writeLocalBundle(ctx context.Context, name string, data []byte) error {
	dir := s.Cfg.BundleDir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}

	if err := os.WriteFile(filepath.Join(dir, name), data, 0o600); err != nil {
		return err
	}

	keep := s.settingInt(ctx, "bundle.keep_local", 14)

	ents, _ := os.ReadDir(dir)

	var names []string

	for _, e := range ents {
		if strings.HasSuffix(e.Name(), ".bundle") {
			names = append(names, e.Name())
		}
	}

	sort.Strings(names) // timestamped names sort oldest first

	for len(names) > keep {
		_ = os.Remove(filepath.Join(dir, names[0]))
		names = names[1:]
	}

	return nil
}

// autoBundle saves a local bundle before a risky change. It is best effort:
// with no bundle password set it does nothing.
func (s *Server) autoBundle(r *http.Request, reason string) error {
	ctx := r.Context()

	pw, err := s.bundlePassword(ctx)
	if err != nil {
		return nil //nolint:nilerr // no password yet: nothing to do
	}

	data, h, err := bundle.Export(ctx, s.Store, s.Cfg, pw)
	if err != nil {
		s.Log.Warn("automatic config bundle failed", "reason", reason, "err", err)
		return err
	}

	host, _ := os.Hostname()
	name := bundle.FileName(host, time.Now())

	if err := s.writeLocalBundle(ctx, name, data); err != nil {
		return err
	}

	s.Log.Info("automatic config bundle saved", "reason", reason, "file", name, "schema", h.Schema)

	return nil
}

// bundleTarget picks the S3 bucket for bundles and the active-host marker.
func (s *Server) bundleTarget(ctx context.Context) (*bundle.S3Target, store.Repo, error) {
	want, _ := s.Store.Setting(ctx, "bundle.s3_repo")

	repos, err := s.Store.Repos(ctx)
	if err != nil {
		return nil, store.Repo{}, err
	}

	for _, rp := range repos {
		if rp.Kind != "s3" || rp.Archive {
			continue
		}

		if want != "" && strconv.FormatInt(rp.ID, 10) != want {
			continue
		}

		ak, err := s.Box.Open(rp.AccessKey)
		if err != nil {
			return nil, rp, err
		}

		sk, err := s.Box.Open(rp.SecretKey)
		if err != nil {
			return nil, rp, err
		}

		return &bundle.S3Target{
			Endpoint: rp.Endpoint, Bucket: rp.Bucket, Region: rp.Region,
			AccessKey: ak, SecretKey: sk, DisableTLS: rp.DisableTLS, SkipVerify: rp.SkipVerify,
		}, rp, nil
	}

	return nil, store.Repo{}, errors.New("no S3 repo configured for config bundles")
}

// NightlyBundle exports a bundle, keeps it locally and uploads it to S3.
func (s *Server) NightlyBundle(ctx context.Context) error {
	pw, err := s.bundlePassword(ctx)
	if err != nil {
		return err
	}

	data, _, err := bundle.Export(ctx, s.Store, s.Cfg, pw)
	if err != nil {
		return err
	}

	host, _ := os.Hostname()
	name := bundle.FileName(host, time.Now())

	if err := s.writeLocalBundle(ctx, name, data); err != nil {
		return err
	}

	_ = s.Store.SetSetting(ctx, "bundle.last_local", store.Now())

	t, _, err := s.bundleTarget(ctx)
	if err != nil {
		return err
	}

	if err := t.Upload(ctx, name, data, s.settingInt(ctx, "bundle.keep_s3", 30)); err != nil {
		_ = s.Store.SetSetting(ctx, "bundle.last_error", err.Error())
		return err
	}

	_ = s.Store.SetSetting(ctx, "bundle.last_s3", store.Now())
	_ = s.Store.SetSetting(ctx, "bundle.last_error", "")

	return nil
}

func (s *Server) handleDownloadBundle(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Password string `json:"password"`
	}

	_ = readJSON(r, &req)

	pw := req.Password
	if pw == "" {
		var err error
		if pw, err = s.bundlePassword(r.Context()); err != nil {
			writeErr(w, 400, err.Error())
			return
		}
	}

	data, _, err := bundle.Export(r.Context(), s.Store, s.Cfg, pw)
	if err != nil {
		s.fail(w, err)
		return
	}

	host, _ := os.Hostname()
	name := bundle.FileName(host, time.Now())

	s.logChange(r, "downloaded config bundle "+name)

	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", `attachment; filename="`+name+`"`)
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	_, _ = w.Write(data)
}

func (s *Server) handleBundleToS3(w http.ResponseWriter, r *http.Request) {
	if err := s.NightlyBundle(r.Context()); err != nil {
		writeErr(w, 502, err.Error())
		return
	}

	s.logChange(r, "uploaded config bundle to S3")
	writeJSON(w, 200, map[string]bool{"ok": true})
}

type bundleEntry struct {
	Name     string `json:"name"`
	Where    string `json:"where"`
	Size     int64  `json:"size"`
	Modified string `json:"modified"`
}

func (s *Server) handleListBundles(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	out := map[string]any{}

	var list []bundleEntry

	ents, _ := os.ReadDir(s.Cfg.BundleDir())
	for _, e := range ents {
		if !strings.HasSuffix(e.Name(), ".bundle") {
			continue
		}

		if fi, err := e.Info(); err == nil {
			list = append(list, bundleEntry{e.Name(), "local", fi.Size(), fi.ModTime().UTC().Format(time.RFC3339)})
		}
	}

	if t, _, err := s.bundleTarget(ctx); err == nil {
		if remote, err := t.List(ctx); err == nil {
			for _, l := range remote {
				list = append(list, bundleEntry{l.Name, "s3", l.Size, l.Modified.UTC().Format(time.RFC3339)})
			}
		} else {
			out["s3Error"] = err.Error()
		}
	} else {
		out["s3Error"] = err.Error()
	}

	sort.Slice(list, func(i, j int) bool { return list[i].Name > list[j].Name })

	all, _ := s.Store.Settings(ctx)
	out["bundles"] = list
	out["lastLocal"] = all["bundle.last_local"]
	out["lastS3"] = all["bundle.last_s3"]
	out["lastError"] = all["bundle.last_error"]
	out["passwordSet"] = all["bundle.password"] != ""

	writeJSON(w, 200, out)
}

// ---------------------------------------------------------------------------
// restore review and enable
// ---------------------------------------------------------------------------

type reviewRepo struct {
	ID         int64   `json:"id"`
	Name       string  `json:"name"`
	Kind       string  `json:"kind"`
	Where      string  `json:"where"`
	Archive    bool    `json:"archive"`
	Status     string  `json:"status"`
	Detail     string  `json:"detail"`
	ActiveHost *string `json:"activeHost"`
	ActiveAt   string  `json:"activeAt"`
	Warning    string  `json:"warning"`
}

func (s *Server) handleRestoreReview(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	all, _ := s.Store.Settings(ctx)

	out := map[string]any{
		"paused":       all["paused"] == "1",
		"restoredFrom": all["restored_from"],
	}

	tenants, _ := s.Store.Tenants(ctx)

	tv := make([]tenantView, 0, len(tenants))
	for _, t := range tenants {
		tv = append(tv, s.tenantView(r, t))
	}

	out["tenants"] = tv

	policies, _ := s.Store.Policies(ctx)
	out["policies"] = policies

	repos, _ := s.Store.Repos(ctx)
	myID := all["install_id"]

	rv := make([]reviewRepo, 0, len(repos))

	for _, rp := range repos {
		v := reviewRepo{ID: rp.ID, Name: rp.Name, Kind: rp.Kind, Archive: rp.Archive, Status: rp.Status, Detail: rp.StatusDetail}
		if rp.Kind == "s3" {
			v.Where = rp.Endpoint + "/" + rp.Bucket + "/" + rp.Prefix
		} else {
			v.Where = rp.Path
		}

		if rp.Kind == "s3" {
			if t, err := s.s3For(rp); err == nil {
				cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
				ah, err := t.ReadActiveHost(cctx)

				cancel()

				switch {
				case err != nil:
					v.Warning = "could not check whether another server uses this bucket: " + err.Error()
				case ah != nil && ah.InstallID != myID:
					h := ah.Host
					v.ActiveHost = &h
					v.ActiveAt = ah.At.UTC().Format(time.RFC3339)

					if time.Since(ah.At) < 2*time.Hour {
						v.Warning = "server " + ah.Host + " used this bucket in the last 2 hours. Stop it before enabling, or both servers will run jobs against the same repo."
					}
				}
			}
		}

		rv = append(rv, v)
	}

	out["repos"] = rv

	writeJSON(w, 200, out)
}

func (s *Server) s3For(rp store.Repo) (*bundle.S3Target, error) {
	ak, err := s.Box.Open(rp.AccessKey)
	if err != nil {
		return nil, err
	}

	sk, err := s.Box.Open(rp.SecretKey)
	if err != nil {
		return nil, err
	}

	return &bundle.S3Target{
		Endpoint: rp.Endpoint, Bucket: rp.Bucket, Region: rp.Region,
		AccessKey: ak, SecretKey: sk, DisableTLS: rp.DisableTLS, SkipVerify: rp.SkipVerify,
	}, nil
}

func (s *Server) handleEnable(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	var req struct {
		Paused bool `json:"paused"`
	}

	_ = readJSON(r, &req)

	if req.Paused {
		_ = s.Store.SetSetting(ctx, "paused", "1")
		s.logChange(r, "paused all schedules")
		writeJSON(w, 200, map[string]bool{"paused": true})

		return
	}

	_ = s.Store.SetSetting(ctx, "paused", "0")
	_ = s.Store.SetSetting(ctx, "restored_from", "")

	// Verify each repo by connecting; jobs pin this host as owner.
	repos, _ := s.Store.Repos(ctx)

	var queued []int64

	for _, rp := range repos {
		if rp.Status != "new" {
			continue
		}

		rid, tid := rp.ID, rp.TenantID

		id, err := s.Jobs.Enqueue(ctx, store.Job{
			Kind: jobs.KindRepoConnect, RepoID: &rid, TenantID: &tid,
			Label: "connect " + rp.Name, Trigger: "enable",
		}, "")
		if err == nil {
			queued = append(queued, id)
		}
	}

	_ = s.Sched.Reload(ctx)
	go s.writeActiveHost(context.Background())

	s.logChange(r, "enabled schedules")
	writeJSON(w, 200, map[string]any{"paused": false, "jobs": queued})
}

// writeActiveHost marks every S3 repo bucket as used by this server.
func (s *Server) writeActiveHost(ctx context.Context) {
	if p, _ := s.Store.Setting(ctx, "paused"); p == "1" {
		return
	}

	id, _ := s.Store.Setting(ctx, "install_id")
	repos, _ := s.Store.Repos(ctx)

	seen := map[string]bool{}

	for _, rp := range repos {
		if rp.Kind != "s3" || rp.Archive {
			continue
		}

		key := rp.Endpoint + "|" + rp.Bucket
		if seen[key] {
			continue
		}

		seen[key] = true

		t, err := s.s3For(rp)
		if err != nil {
			continue
		}

		cctx, cancel := context.WithTimeout(ctx, 20*time.Second)
		if err := t.WriteActiveHost(cctx, id); err != nil {
			s.Log.Warn("active-host marker not written", "repo", rp.Name, "err", err)
		}

		cancel()
	}
}

// ActiveHostLoop refreshes the active-host marker every 30 minutes.
func (s *Server) ActiveHostLoop(ctx context.Context) {
	tk := time.NewTicker(30 * time.Minute)
	defer tk.Stop()

	s.writeActiveHost(ctx)

	for {
		select {
		case <-ctx.Done():
			return
		case <-tk.C:
			s.writeActiveHost(ctx)
		}
	}
}

// ---------------------------------------------------------------------------
// dashboard and health
// ---------------------------------------------------------------------------

type healthItem struct {
	Level  string `json:"level"` // green | yellow | red
	What   string `json:"what"`
	Detail string `json:"detail"`
	Link   string `json:"link,omitempty"`
	Tenant int64  `json:"tenantId,omitempty"`
}

type health struct {
	Status string       `json:"status"`
	Items  []healthItem `json:"items"`
}

func (h *health) add(level, what, detail, link string, tenant int64) {
	h.Items = append(h.Items, healthItem{level, what, detail, link, tenant})

	rank := map[string]int{"green": 0, "yellow": 1, "red": 2}
	if rank[level] > rank[h.Status] {
		h.Status = level
	}
}

func (s *Server) computeHealth(ctx context.Context) health {
	h := health{Status: "green"}
	all, _ := s.Store.Settings(ctx)

	if all["paused"] == "1" {
		h.add("yellow", "Schedules are paused", "Review the restored settings and enable.", "/restore", 0)
	}

	if tm := jobs.LoadTestMode(ctx, s.Store); tm.Enabled {
		h.add("yellow", "Test mode is on", fmt.Sprintf("%d resources allowed", len(tm.Allowlist)), "/settings", 0)
	}

	warn := s.settingInt(ctx, "secret.warn_days", 30)

	tenants, _ := s.Store.Tenants(ctx)
	for _, t := range tenants {
		if d := daysUntil(t.SecretExpires); d != nil {
			switch {
			case *d < 0:
				h.add("red", t.Name+": app secret expired", "Backups will fail until a new secret is saved.", "/tenants", t.ID)
			case *d <= warn:
				h.add("yellow", t.Name+": app secret expires in "+strconv.Itoa(*d)+" days", "Create a new secret in Entra and save it here.", "/tenants", t.ID)
			}
		}
	}

	repos, _ := s.Store.Repos(ctx)
	for _, rp := range repos {
		if rp.Status == "error" {
			h.add("red", "Repo "+rp.Name+" has an error", rp.StatusDetail, "/repos", rp.TenantID)
		}
	}

	policies, _ := s.Store.Policies(ctx)
	for _, p := range policies {
		if !p.Enabled {
			continue
		}

		resources, err := jobs.PolicyResources(ctx, s.Store, p)
		if err != nil {
			continue
		}

		failed, warned, stale := 0, 0, 0

		for _, res := range resources {
			rid := res.ID

			j, err := s.Store.LastFinished(ctx, p.ID, &rid, "")
			if err != nil {
				stale++
				continue
			}

			switch {
			case j.State != "succeeded" && j.State != "skipped":
				failed++
			case j.Errors > 0:
				warned++
			}

			if fin, err := time.Parse(time.RFC3339, j.FinishedAt); err == nil && p.Schedule != "" {
				next := sched.Next(p.Schedule, fin)
				if !next.IsZero() && time.Since(next) > 24*time.Hour {
					stale++
				}
			}
		}

		switch {
		case failed > 0:
			h.add("red", "Policy "+p.Name, fmt.Sprintf("%d of %d resources failed on the last run", failed, len(resources)), "/jobs?policy="+strconv.FormatInt(p.ID, 10), 0)
		case stale > 0:
			h.add("yellow", "Policy "+p.Name, fmt.Sprintf("%d resources have no recent backup", stale), "/policies", 0)
		case warned > 0:
			h.add("yellow", "Policy "+p.Name, fmt.Sprintf("%d resources finished with item errors", warned), "/jobs?policy="+strconv.FormatInt(p.ID, 10), 0)
		}
	}

	if all["bundle.password"] == "" {
		h.add("yellow", "No config backup password", "Set one so the server can save nightly config bundles.", "/settings", 0)
	} else if e := all["bundle.last_error"]; e != "" {
		h.add("yellow", "Config bundle upload failed", e, "/settings", 0)
	}

	return h
}

func (s *Server) handleDashboard(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	running, _ := s.Store.Jobs(ctx, store.JobFilter{State: "running", Limit: 50})
	queued, _ := s.Store.Jobs(ctx, store.JobFilter{State: "queued", Limit: 50, Oldest: true})
	recent, _ := s.Store.Jobs(ctx, store.JobFilter{Limit: 15})

	var totalBytes, backups int64
	_ = s.Store.DB.QueryRowContext(ctx, `SELECT COUNT(*), COALESCE(SUM(bytes),0) FROM backups`).Scan(&backups, &totalBytes)

	writeJSON(w, 200, map[string]any{
		"health":       s.computeHealth(ctx),
		"running":      running,
		"queued":       queued, // the next 50 to run
		"queuedCount":  s.Store.CountJobs(ctx, "queued"),
		"runningCount": s.Store.CountJobs(ctx, "running"),
		"recent":       recent,
		"backupCount":  backups,
		"backupBytes":  totalBytes,
		"uptime":       int(time.Since(s.Started).Seconds()),
		"version":      product.Version,
		"blackout":     jobs.InBlackout(ctx, s.Store, time.Now()),
	})
}

// handleHealthSummary serves monitoring tools. It accepts the health token
// (Bearer or ?token=) or a session. Red returns 503 so plain HTTP checks work.
func (s *Server) handleHealthSummary(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	ok := false
	if _, _, has := s.sessionUser(r); has {
		ok = true
	}

	if !ok {
		given := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		if given == "" {
			given = r.URL.Query().Get("token")
		}

		sealed, _ := s.Store.Setting(ctx, "health.token")
		if want, err := s.Box.Open(sealed); err == nil && want != "" && given != "" &&
			subtle.ConstantTimeCompare([]byte(given), []byte(want)) == 1 {
			ok = true
		}
	}

	if !ok {
		writeErr(w, 401, "health token required")
		return
	}

	h := s.computeHealth(ctx)

	code := 200
	if h.Status == "red" {
		code = 503
	}

	// Keep the public summary short: no tenant names beyond what is needed.
	writeJSON(w, code, h)
}

// ---------------------------------------------------------------------------
// diagnostics
// ---------------------------------------------------------------------------

var secretLike = regexp.MustCompile(`(?i)(secret|password|passphrase|token|key)`)

func (s *Server) handleDiagnostics(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)

	add := func(name string, v any) {
		f, err := zw.Create(name)
		if err != nil {
			return
		}

		switch b := v.(type) {
		case []byte:
			_, _ = f.Write([]byte(engine.Redact(string(b))))
		case string:
			_, _ = f.Write([]byte(engine.Redact(b)))
		default:
			enc := jsonIndent(v)
			_, _ = f.Write(enc)
		}
	}

	ver, _ := s.Store.SchemaVersion(ctx)
	host, _ := os.Hostname()
	add("version.json", map[string]any{"name": product.Name, "version": product.Version, "schema": ver, "host": host,
		"uptimeSeconds": int(time.Since(s.Started).Seconds()), "engine": s.Cfg.EnginePath})

	all, _ := s.Store.Settings(ctx)
	clean := map[string]string{}

	for k, v := range all {
		if secretLike.MatchString(k) {
			if v != "" {
				v = "(set)"
			}
		}

		clean[k] = v
	}

	add("settings.json", clean)

	tenants, _ := s.Store.Tenants(ctx)
	add("tenants.json", tenants) // secrets are json:"-"

	repos, _ := s.Store.Repos(ctx)
	add("repos.json", repos)

	policies, _ := s.Store.Policies(ctx)
	add("policies.json", policies)

	js, _ := s.Store.Jobs(ctx, store.JobFilter{Limit: 200})
	add("jobs.json", js)

	cs, _ := s.Store.Changes(ctx, 500)
	add("changes.json", cs)
	add("health.json", s.computeHealth(ctx))

	// The last 20 job logs, redacted.
	n := 0

	for _, j := range js {
		if j.LogPath == "" || n >= 20 {
			continue
		}

		if b, err := readTail(j.LogPath, 2<<20); err == nil {
			add("jobs/"+strconv.FormatInt(j.ID, 10)+".log", b)
			n++
		}
	}

	if b, err := readTail(filepath.Join(s.Cfg.LogDir, product.Slug+".log"), 4<<20); err == nil {
		add("server.log", b)
	}

	_ = zw.Close()

	s.logChange(r, "downloaded diagnostics")

	name := fmt.Sprintf("%s-diagnostics-%s.zip", product.Slug, time.Now().UTC().Format("20060102T150405Z"))
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", `attachment; filename="`+name+`"`)
	_, _ = w.Write(buf.Bytes())
}

func readTail(path string, max int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}

	if fi.Size() > max {
		if _, err := f.Seek(fi.Size()-max, 0); err != nil {
			return nil, err
		}
	}

	return io.ReadAll(io.LimitReader(f, max))
}

func jsonIndent(v any) []byte {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return []byte(err.Error())
	}

	return b
}
