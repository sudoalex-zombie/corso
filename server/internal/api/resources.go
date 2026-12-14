package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/sudoalex-zombie/corso/server/internal/bundle"
	"github.com/sudoalex-zombie/corso/server/internal/engine"
	"github.com/sudoalex-zombie/corso/server/internal/graph"
	"github.com/sudoalex-zombie/corso/server/internal/jobs"
	"github.com/sudoalex-zombie/corso/server/internal/sched"
	"github.com/sudoalex-zombie/corso/server/internal/secrets"
	"github.com/sudoalex-zombie/corso/server/internal/store"
)

// ---------------------------------------------------------------------------
// tenants
// ---------------------------------------------------------------------------

type tenantView struct {
	store.Tenant
	SecretSet      bool           `json:"secretSet"`
	SecretHint     string         `json:"secretHint"`
	HasPrevSecret  bool           `json:"hasPrevSecret"`
	DaysToExpiry   *int           `json:"daysToExpiry"`
	ResourceCounts map[string]int `json:"resourceCounts"`
}

func daysUntil(date string) *int {
	if date == "" {
		return nil
	}

	t, err := time.ParseInLocation("2006-01-02", date, time.Local)
	if err != nil {
		return nil
	}

	d := int(time.Until(t).Hours() / 24)

	return &d
}

func (s *Server) tenantView(r *http.Request, t store.Tenant) tenantView {
	v := tenantView{Tenant: t, SecretSet: t.ClientSecret != "", HasPrevSecret: t.PrevSecret != "", DaysToExpiry: daysUntil(t.SecretExpires)}

	if sec, err := s.Box.Open(t.ClientSecret); err == nil {
		v.SecretHint = secrets.Hint(sec)
	}

	v.ResourceCounts = map[string]int{}

	rows, err := s.Store.DB.QueryContext(r.Context(), `SELECT kind, COUNT(*) FROM resources WHERE tenant_id = ? GROUP BY kind`, t.ID)
	if err == nil {
		defer rows.Close()

		for rows.Next() {
			var (
				k string
				n int
			)

			if rows.Scan(&k, &n) == nil {
				v.ResourceCounts[k] = n
			}
		}
	}

	return v
}

func (s *Server) handleTenants(w http.ResponseWriter, r *http.Request) {
	ts, err := s.Store.Tenants(r.Context())
	if err != nil {
		s.fail(w, err)
		return
	}

	out := make([]tenantView, 0, len(ts))
	for _, t := range ts {
		out = append(out, s.tenantView(r, t))
	}

	writeJSON(w, 200, out)
}

type tenantReq struct {
	Name          string `json:"name"`
	AzureTenant   string `json:"azureTenantId"`
	ClientID      string `json:"clientId"`
	ClientSecret  string `json:"clientSecret"` // empty = keep current
	SecretExpires string `json:"secretExpires"`
	// Rotate keeps the old secret until the new one has worked once.
	Rotate bool `json:"rotate"`
}

func (req tenantReq) validate() error {
	if strings.TrimSpace(req.Name) == "" || strings.TrimSpace(req.AzureTenant) == "" || strings.TrimSpace(req.ClientID) == "" {
		return errors.New("name, tenant ID and client ID are required")
	}

	if req.SecretExpires != "" {
		if _, err := time.Parse("2006-01-02", req.SecretExpires); err != nil {
			return errors.New("secret expiry must be a date (YYYY-MM-DD)")
		}
	}

	return nil
}

func (s *Server) handleSaveTenant(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	var req tenantReq
	if err := readJSON(r, &req); err != nil {
		writeErr(w, 400, err.Error())
		return
	}

	if err := req.validate(); err != nil {
		writeErr(w, 400, err.Error())
		return
	}

	var t store.Tenant

	if r.Method == http.MethodPut {
		id, err := idParam(r, "id")
		if err != nil {
			writeErr(w, 400, "bad id")
			return
		}

		if t, err = s.Store.Tenant(ctx, id); err != nil {
			s.fail(w, err)
			return
		}
	} else if req.ClientSecret == "" {
		writeErr(w, 400, "client secret is required")
		return
	}

	t.Name, t.AzureTenant, t.ClientID = strings.TrimSpace(req.Name), strings.TrimSpace(req.AzureTenant), strings.TrimSpace(req.ClientID)
	t.SecretExpires = req.SecretExpires

	changed := []string{"details"}

	if req.ClientSecret != "" {
		sealed, err := s.Box.Seal(strings.TrimSpace(req.ClientSecret))
		if err != nil {
			s.fail(w, err)
			return
		}

		if req.Rotate && t.ClientSecret != "" {
			t.PrevSecret = t.ClientSecret
		} else {
			t.PrevSecret = ""
		}

		t.ClientSecret = sealed
		t.SecretSetAt = store.Now()
		changed = append(changed, "client secret")
	}

	_ = s.autoBundle(r, "before saving tenant "+t.Name)

	id, err := s.Store.SaveTenant(ctx, t)
	if err != nil {
		s.fail(w, err)
		return
	}

	t.ID = id
	s.logChange(r, fmt.Sprintf("tenant %q: saved %s", t.Name, strings.Join(changed, ", ")))
	writeJSON(w, 200, s.tenantView(r, t))
}

func (s *Server) handleDeleteTenant(w http.ResponseWriter, r *http.Request) {
	id, err := idParam(r, "id")
	if err != nil {
		writeErr(w, 400, "bad id")
		return
	}

	var n int
	_ = s.Store.DB.QueryRowContext(r.Context(), `SELECT COUNT(*) FROM repos WHERE tenant_id = ?`, id).Scan(&n)

	if n > 0 {
		writeErr(w, 400, "delete this tenant's repos first")
		return
	}

	t, err := s.Store.Tenant(r.Context(), id)
	if err != nil {
		s.fail(w, err)
		return
	}

	if err := s.Store.DeleteTenant(r.Context(), id); err != nil {
		s.fail(w, err)
		return
	}

	s.logChange(r, fmt.Sprintf("tenant %q deleted", t.Name))
	writeJSON(w, 200, map[string]any{"ok": true})
}

// handleTestTenant tests credentials before saving. If the secret is empty
// and an id is given, the stored secret is used.
func (s *Server) handleTestTenant(w http.ResponseWriter, r *http.Request) {
	var req struct {
		tenantReq
		ID int64 `json:"id"`
	}

	if err := readJSON(r, &req); err != nil {
		writeErr(w, 400, err.Error())
		return
	}

	secret := strings.TrimSpace(req.ClientSecret)

	if secret == "" && req.ID != 0 {
		t, err := s.Store.Tenant(r.Context(), req.ID)
		if err != nil {
			s.fail(w, err)
			return
		}

		if secret, err = s.Box.Open(t.ClientSecret); err != nil {
			s.fail(w, err)
			return
		}
	}

	if req.AzureTenant == "" || req.ClientID == "" || secret == "" {
		writeErr(w, 400, "tenant ID, client ID and secret are needed to test")
		return
	}

	res := graph.New(strings.TrimSpace(req.AzureTenant), strings.TrimSpace(req.ClientID), secret).Test(r.Context())
	writeJSON(w, 200, res)
}

func (s *Server) handlePermissions(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, 200, map[string]any{"required": graph.RequiredRoles, "teams": graph.TeamsRoles, "restore": graph.RestoreRoles})
}

func (s *Server) handleDiscover(w http.ResponseWriter, r *http.Request) {
	id, err := idParam(r, "id")
	if err != nil {
		writeErr(w, 400, "bad id")
		return
	}

	t, err := s.Store.Tenant(r.Context(), id)
	if err != nil {
		s.fail(w, err)
		return
	}

	jid, err := s.Jobs.Enqueue(r.Context(), store.Job{Kind: jobs.KindDiscovery, TenantID: &id, Label: "discovery: " + t.Name}, "")
	if err != nil {
		s.fail(w, err)
		return
	}

	writeJSON(w, 200, map[string]any{"jobId": jid})
}

func (s *Server) handleResources(w http.ResponseWriter, r *http.Request) {
	id, err := idParam(r, "id")
	if err != nil {
		writeErr(w, 400, "bad id")
		return
	}

	rs, err := s.Store.Resources(r.Context(), id, r.URL.Query().Get("kind"), r.URL.Query().Get("q"))
	if err != nil {
		s.fail(w, err)
		return
	}

	if rs == nil {
		rs = []store.Resource{}
	}

	writeJSON(w, 200, rs)
}

func (s *Server) handleUpdateResource(w http.ResponseWriter, r *http.Request) {
	id, err := idParam(r, "id")
	if err != nil {
		writeErr(w, 400, "bad id")
		return
	}

	var req struct {
		Excluded bool `json:"excluded"`
	}

	if err := readJSON(r, &req); err != nil {
		writeErr(w, 400, err.Error())
		return
	}

	if err := s.Store.SetResourceExcluded(r.Context(), id, req.Excluded); err != nil {
		s.fail(w, err)
		return
	}

	writeJSON(w, 200, map[string]any{"ok": true})
}

// ---------------------------------------------------------------------------
// repos
// ---------------------------------------------------------------------------

type repoView struct {
	store.Repo
	AccessKeyHint  string `json:"accessKeyHint"`
	SecretKeySet   bool   `json:"secretKeySet"`
	PassphraseSet  bool   `json:"passphraseSet"`
	BackupCount    int    `json:"backupCount"`
	BackupBytes    int64  `json:"backupBytes"`
	LastMaintained string `json:"lastMaintained"`
}

func (s *Server) repoView(r *http.Request, rp store.Repo) repoView {
	v := repoView{Repo: rp, SecretKeySet: rp.SecretKey != "", PassphraseSet: rp.Passphrase != ""}
	if ak, err := s.Box.Open(rp.AccessKey); err == nil {
		v.AccessKeyHint = secrets.Hint(ak)
	}

	_ = s.Store.DB.QueryRowContext(r.Context(), `SELECT COUNT(*), COALESCE(SUM(bytes),0) FROM backups WHERE repo_id = ?`, rp.ID).
		Scan(&v.BackupCount, &v.BackupBytes)
	_ = s.Store.DB.QueryRowContext(r.Context(),
		`SELECT COALESCE(MAX(finished_at),'') FROM jobs WHERE repo_id = ? AND kind = 'maintenance' AND state = 'succeeded'`, rp.ID).
		Scan(&v.LastMaintained)

	return v
}

func (s *Server) handleRepos(w http.ResponseWriter, r *http.Request) {
	rs, err := s.Store.Repos(r.Context())
	if err != nil {
		s.fail(w, err)
		return
	}

	out := make([]repoView, 0, len(rs))
	for _, rp := range rs {
		out = append(out, s.repoView(r, rp))
	}

	writeJSON(w, 200, out)
}

type repoReq struct {
	TenantID   int64  `json:"tenantId"`
	Name       string `json:"name"`
	Kind       string `json:"kind"`
	Endpoint   string `json:"endpoint"`
	Bucket     string `json:"bucket"`
	Prefix     string `json:"prefix"`
	Region     string `json:"region"`
	DisableTLS bool   `json:"disableTls"`
	SkipVerify bool   `json:"skipVerify"`
	Path       string `json:"path"`
	AccessKey  string `json:"accessKey"`  // empty = keep
	SecretKey  string `json:"secretKey"`  // empty = keep
	Passphrase string `json:"passphrase"` // only on create
	Archive    bool   `json:"archive"`
	MaintUser  string `json:"maintUser"`
	MaintHost  string `json:"maintHost"`
}

func (s *Server) handleSaveRepo(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	var req repoReq
	if err := readJSON(r, &req); err != nil {
		writeErr(w, 400, err.Error())
		return
	}

	var (
		rp       store.Repo
		creating = r.Method == http.MethodPost
	)

	if !creating {
		id, err := idParam(r, "id")
		if err != nil {
			writeErr(w, 400, "bad id")
			return
		}

		if rp, err = s.Store.Repo(ctx, id); err != nil {
			s.fail(w, err)
			return
		}
	}

	if req.Kind != "s3" && req.Kind != "filesystem" {
		writeErr(w, 400, "storage type must be s3 or filesystem")
		return
	}

	if req.Kind == "s3" && strings.TrimSpace(req.Bucket) == "" {
		writeErr(w, 400, "bucket is required")
		return
	}

	if req.Kind == "filesystem" && !strings.HasPrefix(req.Path, "/") {
		writeErr(w, 400, "path must be absolute")
		return
	}

	if _, err := s.Store.Tenant(ctx, req.TenantID); err != nil {
		writeErr(w, 400, "pick a tenant for this repo")
		return
	}

	if creating && len(req.Passphrase) < 12 {
		writeErr(w, 400, "repo password must be at least 12 characters (store it in your password manager: without it backups can't be read)")
		return
	}

	// Accept "http://host:9000" as typed: keep the bare host and set plain HTTP.
	if ep, plain := engine.NormalizeEndpoint(req.Endpoint); plain {
		req.Endpoint, req.DisableTLS = ep, true
	} else {
		req.Endpoint = ep
	}

	storageChanged := !creating && (rp.Kind != req.Kind || rp.Endpoint != req.Endpoint || rp.Bucket != req.Bucket ||
		rp.Prefix != req.Prefix || rp.Region != req.Region || rp.DisableTLS != req.DisableTLS ||
		rp.SkipVerify != req.SkipVerify || rp.Path != req.Path || req.AccessKey != "" || req.SecretKey != "")

	rp.TenantID, rp.Name, rp.Kind = req.TenantID, strings.TrimSpace(req.Name), req.Kind
	rp.Endpoint, rp.Bucket, rp.Prefix, rp.Region = strings.TrimSpace(req.Endpoint), strings.TrimSpace(req.Bucket), strings.TrimSpace(req.Prefix), strings.TrimSpace(req.Region)

	rp.DisableTLS, rp.SkipVerify, rp.Path, rp.Archive = req.DisableTLS, req.SkipVerify, strings.TrimSpace(req.Path), req.Archive

	if req.MaintUser != "" {
		rp.MaintUser = req.MaintUser
	}

	if req.MaintHost != "" {
		rp.MaintHost = req.MaintHost
	}

	if rp.Name == "" {
		rp.Name = rp.Bucket + rp.Path
	}

	seal := func(dst *string, v string) error {
		if v == "" {
			return nil
		}

		x, err := s.Box.Seal(strings.TrimSpace(v))
		*dst = x

		return err
	}

	if err := errors.Join(seal(&rp.AccessKey, req.AccessKey), seal(&rp.SecretKey, req.SecretKey)); err != nil {
		s.fail(w, err)
		return
	}

	if creating {
		if err := seal(&rp.Passphrase, req.Passphrase); err != nil {
			s.fail(w, err)
			return
		}
	}

	_ = s.autoBundle(r, "before saving repo "+rp.Name)

	if storageChanged {
		// Next job reconnects with the new settings and checks the repo ID.
		_ = s.Engine.ResetConfig(rp)
		rp.Status = "new"
		rp.StatusDetail = "storage settings changed: connect to verify"
	}

	id, err := s.Store.SaveRepo(ctx, rp)
	if err != nil {
		s.fail(w, err)
		return
	}

	rp.ID = id
	what := "saved"

	if storageChanged {
		what = "storage settings changed"
	}

	s.logChange(r, fmt.Sprintf("repo %q: %s", rp.Name, what))
	writeJSON(w, 200, s.repoView(r, rp))
}

func (s *Server) handleDeleteRepo(w http.ResponseWriter, r *http.Request) {
	id, err := idParam(r, "id")
	if err != nil {
		writeErr(w, 400, "bad id")
		return
	}

	var n int
	_ = s.Store.DB.QueryRowContext(r.Context(), `SELECT COUNT(*) FROM policies WHERE repo_id = ?`, id).Scan(&n)

	if n > 0 {
		writeErr(w, 400, "delete the policies that use this repo first")
		return
	}

	rp, err := s.Store.Repo(r.Context(), id)
	if err != nil {
		s.fail(w, err)
		return
	}

	_ = s.Engine.ResetConfig(rp)
	_, _ = s.Store.DB.ExecContext(r.Context(), `UPDATE jobs SET repo_id = NULL WHERE repo_id = ?`, id)

	if err := s.Store.DeleteRepo(r.Context(), id); err != nil {
		s.fail(w, err)
		return
	}

	s.logChange(r, fmt.Sprintf("repo %q removed from %s (storage contents untouched)", rp.Name, "settings"))
	writeJSON(w, 200, map[string]any{"ok": true})
}

// handleTestRepo checks S3 reachability (filesystem: path exists).
func (s *Server) handleTestRepo(w http.ResponseWriter, r *http.Request) {
	var req struct {
		repoReq
		ID int64 `json:"id"`
	}

	if err := readJSON(r, &req); err != nil {
		writeErr(w, 400, err.Error())
		return
	}

	if req.Kind == "filesystem" {
		writeJSON(w, 200, map[string]any{"ok": true, "message": "filesystem repos are checked when you connect or initialize"})
		return
	}

	ak, sk := req.AccessKey, req.SecretKey

	if req.ID != 0 && (ak == "" || sk == "") {
		rp, err := s.Store.Repo(r.Context(), req.ID)
		if err != nil {
			s.fail(w, err)
			return
		}

		if ak == "" {
			ak, _ = s.Box.Open(rp.AccessKey)
		}

		if sk == "" {
			sk, _ = s.Box.Open(rp.SecretKey)
		}
	}

	t := bundle.S3Target{Endpoint: req.Endpoint, Bucket: req.Bucket, Region: req.Region, AccessKey: ak, SecretKey: sk,
		DisableTLS: req.DisableTLS, SkipVerify: req.SkipVerify}

	if err := t.Check(r.Context()); err != nil {
		writeJSON(w, 200, map[string]any{"ok": false, "message": err.Error()})
		return
	}

	writeJSON(w, 200, map[string]any{"ok": true, "message": "bucket reachable with these keys"})
}

func (s *Server) handleRepoJob(kind string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, err := idParam(r, "id")
		if err != nil {
			writeErr(w, 400, "bad id")
			return
		}

		rp, err := s.Store.Repo(r.Context(), id)
		if err != nil {
			s.fail(w, err)
			return
		}

		if rp.Archive && (kind == jobs.KindRepoInit) {
			writeErr(w, 400, "archive repos can't be initialized")
			return
		}

		var body struct {
			Mode  string `json:"mode"`
			Debug bool   `json:"debug"`
		}

		_ = json.NewDecoder(r.Body).Decode(&body)

		extra := ""
		if kind == jobs.KindMaintenance {
			extra = "complete"
			if body.Mode == "metadata" {
				extra = "metadata"
			}
		}

		tid := rp.TenantID

		jid, err := s.Jobs.Enqueue(r.Context(), store.Job{Kind: kind, RepoID: &id, TenantID: &tid, Label: kind + ": " + rp.Name, Debug: body.Debug}, extra)
		if err != nil {
			s.fail(w, err)
			return
		}

		writeJSON(w, 200, map[string]any{"jobId": jid})
	}
}

// handleChangePassphrase runs the engine's update-passphrase synchronously
// (it's quick) after waiting for the repo to be idle.
func (s *Server) handleChangePassphrase(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	id, err := idParam(r, "id")
	if err != nil {
		writeErr(w, 400, "bad id")
		return
	}

	var req struct {
		Current string `json:"current"`
		New     string `json:"new"`
	}

	if err := readJSON(r, &req); err != nil {
		writeErr(w, 400, err.Error())
		return
	}

	rp, err := s.Store.Repo(ctx, id)
	if err != nil {
		s.fail(w, err)
		return
	}

	cur, _ := s.Box.Open(rp.Passphrase)
	if cur != req.Current {
		writeErr(w, 400, "current repo password is wrong")
		return
	}

	if len(req.New) < 12 {
		writeErr(w, 400, "new repo password must be at least 12 characters")
		return
	}

	active, _ := s.Store.Jobs(ctx, store.JobFilter{State: "queued,running", RepoID: id, Limit: 1})
	if len(active) > 0 {
		writeErr(w, 409, "jobs are queued or running on this repo; wait for them to finish")
		return
	}

	t, err := s.Store.Tenant(ctx, rp.TenantID)
	if err != nil {
		s.fail(w, err)
		return
	}

	_ = s.autoBundle(r, "before changing repo password for "+rp.Name)

	jid, err := s.Store.CreateJob(ctx, store.Job{Kind: "repo-passphrase", RepoID: &id, TenantID: &rp.TenantID, Label: "change repo password: " + rp.Name})
	if err != nil {
		s.fail(w, err)
		return
	}

	j := store.Job{ID: jid}
	logPath := s.Jobs.LogPath(j)
	_ = s.Store.JobStarted(ctx, jid, logPath)

	// --new-passphrase is read from the environment would be ideal; the
	// engine only takes a flag, which Redact masks in the job log.
	res := s.Engine.Run(ctx, engine.Request{Tenant: t, Repo: rp, LogPath: logPath,
		Args: []string{"repo", "update-passphrase", "--new-passphrase", req.New}})

	code := res.ExitCode
	j.ExitCode = &code

	if res.Err != nil {
		j.State, j.Summary = "failed", "repo password not changed: "+res.Err.Error()
		_ = s.Store.JobFinished(ctx, j)
		writeErr(w, 500, j.Summary+" (see job log)")

		return
	}

	sealed, _ := s.Box.Seal(req.New)
	rp.Passphrase = sealed
	_, _ = s.Store.SaveRepo(ctx, rp)

	j.State, j.Summary = "succeeded", "repo password changed"
	_ = s.Store.JobFinished(ctx, j)
	s.logChange(r, fmt.Sprintf("repo %q: password changed", rp.Name))
	writeJSON(w, 200, map[string]any{"ok": true, "jobId": jid})
}

// ---------------------------------------------------------------------------
// policies
// ---------------------------------------------------------------------------

type policyView struct {
	store.Policy
	NextRun     string `json:"nextRun"`
	LastRun     string `json:"lastRun"`
	LastState   string `json:"lastState"`
	ResourceCnt int    `json:"resourceCount"`
}

func (s *Server) handlePolicies(w http.ResponseWriter, r *http.Request) {
	ps, err := s.Store.Policies(r.Context())
	if err != nil {
		s.fail(w, err)
		return
	}

	out := make([]policyView, 0, len(ps))

	for _, p := range ps {
		v := policyView{Policy: p}
		if p.Enabled && p.Schedule != "" {
			if n := sched.Next(p.Schedule, time.Now()); !n.IsZero() {
				v.NextRun = n.UTC().Format(time.RFC3339)
			}
		}

		if j, err := s.Store.LastFinished(r.Context(), p.ID, nil, ""); err == nil {
			v.LastRun, v.LastState = j.FinishedAt, j.State
		}

		if rs, err := jobs.PolicyResources(r.Context(), s.Store, p); err == nil {
			v.ResourceCnt = len(rs)
		}

		out = append(out, v)
	}

	writeJSON(w, 200, out)
}

func (s *Server) handleSavePolicy(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	var p store.Policy
	if err := readJSON(r, &p); err != nil {
		writeErr(w, 400, err.Error())
		return
	}

	if r.Method == http.MethodPut {
		id, err := idParam(r, "id")
		if err != nil {
			writeErr(w, 400, "bad id")
			return
		}

		p.ID = id
	} else {
		p.ID = 0
	}

	if _, ok := jobs.ServiceKind[p.Service]; !ok {
		writeErr(w, 400, "service must be exchange, onedrive, sharepoint or groups")
		return
	}

	if p.Mode != "all" && p.Mode != "list" {
		writeErr(w, 400, "mode must be all or list")
		return
	}

	if strings.TrimSpace(p.Name) == "" {
		writeErr(w, 400, "name is required")
		return
	}

	rp, err := s.Store.Repo(ctx, p.RepoID)
	if err != nil {
		writeErr(w, 400, "pick a repo")
		return
	}

	if rp.Archive {
		writeErr(w, 400, "archive repos are read-only; pick another repo")
		return
	}

	if err := sched.Validate(p.Schedule); err != nil {
		writeErr(w, 400, "schedule is not a valid cron expression: "+err.Error())
		return
	}

	if _, err := jobs.PolicyResourceIDs(p); err != nil {
		writeErr(w, 400, err.Error())
		return
	}

	if err := jobs.CheckPolicy(ctx, s.Store, p); err != nil {
		writeErr(w, 400, err.Error())
		return
	}

	_ = s.autoBundle(r, "before saving policy "+p.Name)

	id, err := s.Store.SavePolicy(ctx, p)
	if err != nil {
		s.fail(w, err)
		return
	}

	p.ID = id
	_ = s.Sched.Reload(ctx)
	s.logChange(r, fmt.Sprintf("policy %q saved (schedule %q, enabled %v)", p.Name, p.Schedule, p.Enabled))
	writeJSON(w, 200, p)
}

func (s *Server) handleDeletePolicy(w http.ResponseWriter, r *http.Request) {
	id, err := idParam(r, "id")
	if err != nil {
		writeErr(w, 400, "bad id")
		return
	}

	p, err := s.Store.Policy(r.Context(), id)
	if err != nil {
		s.fail(w, err)
		return
	}

	_, _ = s.Store.DB.ExecContext(r.Context(), `UPDATE jobs SET policy_id = NULL WHERE policy_id = ?`, id)

	if err := s.Store.DeletePolicy(r.Context(), id); err != nil {
		s.fail(w, err)
		return
	}

	_ = s.Sched.Reload(r.Context())
	s.logChange(r, fmt.Sprintf("policy %q deleted", p.Name))
	writeJSON(w, 200, map[string]any{"ok": true})
}

func (s *Server) handleRunPolicy(w http.ResponseWriter, r *http.Request) {
	id, err := idParam(r, "id")
	if err != nil {
		writeErr(w, 400, "bad id")
		return
	}

	var body struct {
		Debug bool `json:"debug"`
	}

	_ = json.NewDecoder(r.Body).Decode(&body)

	p, err := s.Store.Policy(r.Context(), id)
	if err != nil {
		s.fail(w, err)
		return
	}

	ids, err := s.Jobs.EnqueuePolicy(r.Context(), p, "manual", body.Debug)
	if err != nil {
		writeErr(w, 400, err.Error())
		return
	}

	writeJSON(w, 200, map[string]any{"jobIds": ids})
}
