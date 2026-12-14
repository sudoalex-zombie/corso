// Package jobs queues and runs work: backups, repo connect/init,
// maintenance, resource discovery and backup listing. Jobs are stored in the
// database; the runner starts queued jobs when their repo is free.
package jobs

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/sudoalex-zombie/corso/server/internal/config"
	"github.com/sudoalex-zombie/corso/server/internal/engine"
	"github.com/sudoalex-zombie/corso/server/internal/graph"
	"github.com/sudoalex-zombie/corso/server/internal/store"
)

const (
	KindBackup       = "backup"
	KindMaintenance  = "maintenance"
	KindRepoInit     = "repo-init"
	KindRepoConnect  = "repo-connect"
	KindDiscovery    = "discovery"
	KindListBackups  = "list-backups"
	KindDeleteBackup = "delete-backup"
	KindExport       = "export"
)

// repoKinds need exclusive or shared access to a repo.
var repoKinds = map[string]bool{
	KindBackup: true, KindMaintenance: true, KindRepoInit: true, KindRepoConnect: true,
	KindListBackups: true, KindDeleteBackup: true, KindExport: true,
}

// sharedKinds can run alongside each other on one repo; the rest need it alone.
var sharedKinds = map[string]bool{KindBackup: true, KindListBackups: true, KindExport: true}

// Manager owns the queue and the running jobs.
type Manager struct {
	Store  *store.Store
	Engine *engine.Engine
	Cfg    config.Config
	Log    *slog.Logger

	// GraphFor builds a Graph client for a tenant (decrypting the secret).
	GraphFor func(ctx context.Context, t store.Tenant) (*graph.Client, error)

	mu       sync.Mutex
	running  map[int64]context.CancelFunc
	repoBusy map[int64]int  // running jobs per repo
	repoExcl map[int64]bool // repo held exclusively (maintenance, init, connect)
	subs     map[int64]map[chan string]struct{}
	wake     chan struct{}

	// extra args per job (e.g. backup ID to delete), kept in memory only.
	extra sync.Map
}

func NewManager(s *store.Store, e *engine.Engine, cfg config.Config, log *slog.Logger) *Manager {
	return &Manager{
		Store: s, Engine: e, Cfg: cfg, Log: log,
		running:  map[int64]context.CancelFunc{},
		repoBusy: map[int64]int{},
		repoExcl: map[int64]bool{},
		subs:     map[int64]map[chan string]struct{}{},
		wake:     make(chan struct{}, 1),
	}
}

func (m *Manager) poke() {
	select {
	case m.wake <- struct{}{}:
	default:
	}
}

// Enqueue stores a job and wakes the runner.
func (m *Manager) Enqueue(ctx context.Context, j store.Job, extra string) (int64, error) {
	id, err := m.Store.CreateJob(ctx, j)
	if err != nil {
		return 0, err
	}

	if extra != "" {
		m.extra.Store(id, extra)
	}

	m.poke()

	return id, nil
}

// Run is the dispatcher loop. It returns when ctx is cancelled.
func (m *Manager) Run(ctx context.Context) {
	if n, err := m.Store.MarkInterrupted(ctx); err == nil && n > 0 {
		m.Log.Warn("marked jobs interrupted by restart", "count", n)
	}

	tick := time.NewTicker(15 * time.Second)
	defer tick.Stop()

	for {
		m.dispatch(ctx)

		select {
		case <-ctx.Done():
			m.mu.Lock()
			for _, c := range m.running {
				c()
			}
			m.mu.Unlock()

			return
		case <-m.wake:
		case <-tick.C:
		}
	}
}

func (m *Manager) concurrency(ctx context.Context) int {
	v, _ := m.Store.Setting(ctx, "jobs.concurrency_per_repo")

	n, err := strconv.Atoi(v)
	if err != nil || n < 1 {
		return 1
	}

	if n > 4 {
		return 4
	}

	return n
}

func (m *Manager) dispatch(ctx context.Context) {
	// Oldest first, so a big queue drains in order instead of starving the
	// jobs that were queued first.
	queued, err := m.Store.Jobs(ctx, store.JobFilter{State: "queued", Limit: 500, Oldest: true})
	if err != nil {
		m.Log.Error("listing queued jobs", "err", err)
		return
	}

	limit := m.concurrency(ctx)
	blackout := InBlackout(ctx, m.Store, time.Now())

	for _, j := range queued {
		if j.Kind == KindBackup && blackout {
			continue
		}

		m.mu.Lock()

		ok := true

		if repoKinds[j.Kind] && j.RepoID != nil {
			rid := *j.RepoID
			excl := !sharedKinds[j.Kind]

			switch {
			case m.repoExcl[rid]:
				ok = false
			case excl && m.repoBusy[rid] > 0:
				ok = false
			case !excl && m.repoBusy[rid] >= limit:
				ok = false
			}

			if ok {
				m.repoBusy[rid]++
				if excl {
					m.repoExcl[rid] = true
				}
			}
		}

		if !ok {
			m.mu.Unlock()
			continue
		}

		jctx, cancel := context.WithCancel(context.Background())
		m.running[j.ID] = cancel
		m.mu.Unlock()

		go m.execute(jctx, j)
	}
}

func (m *Manager) release(j store.Job) {
	m.mu.Lock()
	defer m.mu.Unlock()

	delete(m.running, j.ID)

	if repoKinds[j.Kind] && j.RepoID != nil {
		rid := *j.RepoID
		m.repoBusy[rid]--

		if m.repoBusy[rid] <= 0 {
			delete(m.repoBusy, rid)
		}

		if !sharedKinds[j.Kind] {
			delete(m.repoExcl, rid)
		}
	}

	// close subscribers
	for ch := range m.subs[j.ID] {
		close(ch)
	}

	delete(m.subs, j.ID)
}

// Cancel stops a running job or cancels a queued one.
func (m *Manager) Cancel(ctx context.Context, id int64) error {
	m.mu.Lock()
	c, ok := m.running[id]
	m.mu.Unlock()

	if ok {
		c()
		return nil
	}

	j, err := m.Store.Job(ctx, id)
	if err != nil {
		return err
	}

	if j.State != "queued" {
		return fmt.Errorf("job is %s", j.State)
	}

	j.State = "cancelled"
	j.Summary = "cancelled before it started"

	return m.Store.JobFinished(ctx, j)
}

// Subscribe returns a channel of log lines for a running job. The channel is
// closed when the job ends. ok is false if the job isn't running.
func (m *Manager) Subscribe(id int64) (ch chan string, unsubscribe func(), ok bool) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if _, running := m.running[id]; !running {
		return nil, func() {}, false
	}

	ch = make(chan string, 256)
	if m.subs[id] == nil {
		m.subs[id] = map[chan string]struct{}{}
	}

	m.subs[id][ch] = struct{}{}

	return ch, func() {
		m.mu.Lock()
		defer m.mu.Unlock()

		if _, ok := m.subs[id][ch]; ok {
			delete(m.subs[id], ch)
			close(ch)
		}
	}, true
}

func (m *Manager) publish(id int64, line string) {
	m.mu.Lock()
	defer m.mu.Unlock()

	for ch := range m.subs[id] {
		select {
		case ch <- line:
		default: // slow reader: drop rather than block the job
		}
	}
}

// LogPath is where a job's terminal output is written.
func (m *Manager) LogPath(j store.Job) string {
	day := time.Now().UTC().Format("2006-01-02")
	return filepath.Join(m.Cfg.JobLogDir(), day, strconv.FormatInt(j.ID, 10)+".log")
}

func (m *Manager) execute(ctx context.Context, j store.Job) {
	defer m.release(j)
	defer m.poke()

	logPath := m.LogPath(j)
	_ = os.MkdirAll(filepath.Dir(logPath), 0o700)
	_ = m.Store.JobStarted(context.Background(), j.ID, logPath)

	j.State = "running"

	res := m.safeRun(ctx, &j, logPath)

	switch {
	case errors.Is(res, context.Canceled) || ctx.Err() != nil:
		j.State = "cancelled"
		if j.Summary == "" {
			j.Summary = "cancelled"
		}
	case errors.Is(res, ErrSkipped):
		j.State = "skipped"
	case res != nil:
		j.State = "failed"
		if j.Summary == "" {
			j.Summary = res.Error()
		}
	default:
		j.State = "succeeded"
	}

	if err := m.Store.JobFinished(context.Background(), j); err != nil {
		m.Log.Error("saving job result", "job", j.ID, "err", err)
	}

	m.Log.Info("job finished", "job", j.ID, "kind", j.Kind, "state", j.State, "label", j.Label)
}

// ExportDir is where an export job writes its files.
func (m *Manager) ExportDir(jobID int64) string {
	return filepath.Join(m.Cfg.ExportsDir(), "job-"+strconv.FormatInt(jobID, 10))
}

// export writes one backup to files on the server (as a zip) for download.
func (m *Manager) export(ctx context.Context, j *store.Job, t store.Tenant, r store.Repo, logPath string) error {
	v, _ := m.extra.LoadAndDelete(j.ID)
	arg, _ := v.(string) // "service:backupID"

	svc, id, ok := strings.Cut(arg, ":")
	if !ok {
		return errors.New("missing backup to export (exports can't be retried after a restart; start it again)")
	}

	if err := m.ensureConnected(ctx, j, t, r, logPath); err != nil {
		return err
	}

	dir := m.ExportDir(j.ID)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}

	res := m.Engine.Run(ctx, m.engineReq(j, t, r, logPath, []string{"export", svc, dir, "--backup", id, "--archive"}, false))
	if res.Err != nil {
		_ = os.RemoveAll(dir)
		return res.Err
	}

	var size int64

	_ = filepath.Walk(dir, func(_ string, fi os.FileInfo, err error) error {
		if err == nil && !fi.IsDir() {
			size += fi.Size()
		}

		return nil
	})

	j.BackupID, j.Bytes = id, size
	j.Summary = fmt.Sprintf("export ready: %s (%s)", svc, HumanBytes(size))
	m.appendLog(j, logPath, "export written to "+dir)

	return nil
}

// engineSaid reports whether the job's engine detail log contains text.
func engineSaid(logPath, text string) bool {
	b, err := os.ReadFile(strings.TrimSuffix(logPath, ".log") + ".engine.log")
	return err == nil && bytes.Contains(b, []byte(text))
}

// ErrSkipped ends a job as "skipped": nothing to do, not a failure.
var ErrSkipped = errors.New("skipped")

var serviceNoun = map[string]string{
	"exchange":   "mailbox",
	"onedrive":   "OneDrive",
	"sharepoint": "site content",
	"groups":     "group content",
}

// safeRun turns a panic in one job into that job's failure instead of
// taking the whole server down.
func (m *Manager) safeRun(ctx context.Context, j *store.Job, logPath string) (err error) {
	defer func() {
		if r := recover(); r != nil {
			m.Log.Error("job panicked", "job", j.ID, "kind", j.Kind, "panic", r, "stack", string(debug.Stack()))
			m.appendLog(j, logPath, fmt.Sprintf("internal error: %v (this is a LibreArca bug; please send the diagnostics zip)", r))
			err = fmt.Errorf("internal error: %v", r)
		}
	}()

	return m.runKind(ctx, j, logPath)
}

func (m *Manager) engineReq(j *store.Job, t store.Tenant, r store.Repo, logPath string, args []string, jsonOut bool) engine.Request {
	return engine.Request{
		Tenant: t, Repo: r, Args: args, JSON: jsonOut, Debug: j.Debug, LogPath: logPath,
		OnLine: func(_, line string) { m.publish(j.ID, line) },
	}
}

func (m *Manager) appendLog(j *store.Job, logPath, line string) {
	f, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err == nil {
		fmt.Fprintf(f, "%s %s\n", time.Now().UTC().Format("15:04:05"), line)
		f.Close()
	}

	m.publish(j.ID, line)
}

func (m *Manager) tenantRepo(ctx context.Context, j *store.Job) (store.Tenant, store.Repo, error) {
	if j.RepoID == nil {
		return store.Tenant{}, store.Repo{}, errors.New("job has no repo")
	}

	r, err := m.Store.Repo(ctx, *j.RepoID)
	if err != nil {
		return store.Tenant{}, r, fmt.Errorf("loading repo: %w", err)
	}

	t, err := m.Store.Tenant(ctx, r.TenantID)
	if err != nil {
		return t, r, fmt.Errorf("loading tenant: %w", err)
	}

	return t, r, nil
}

func (m *Manager) runKind(ctx context.Context, j *store.Job, logPath string) error {
	bg := context.Background()

	switch j.Kind {
	case KindDiscovery:
		return m.discover(ctx, j, logPath)
	}

	t, r, err := m.tenantRepo(bg, j)
	if err != nil {
		return err
	}

	switch j.Kind {
	case KindRepoInit, KindRepoConnect:
		return m.repoSetup(ctx, j, t, r, logPath)

	case KindMaintenance:
		if err := m.ensureConnected(ctx, j, t, r, logPath); err != nil {
			return err
		}

		mode := "complete"
		if v, ok := m.extra.LoadAndDelete(j.ID); ok && v.(string) != "" {
			mode = v.(string)
		}

		res := m.Engine.Run(ctx, m.engineReq(j, t, r, logPath,
			[]string{"repo", "maintenance", "--mode", mode, "--user", r.MaintUser, "--host", r.MaintHost}, false))
		if res.Err != nil {
			return res.Err
		}

		j.Summary = mode + " maintenance completed"

		return nil

	case KindListBackups:
		if err := m.ensureConnected(ctx, j, t, r, logPath); err != nil {
			return err
		}

		services := []string{"exchange", "onedrive", "sharepoint", "groups"}
		total := 0

		for _, svc := range services {
			n, err := m.refreshBackups(ctx, j, t, r, svc, logPath)
			if err != nil {
				return err
			}

			total += n
		}

		j.Summary = fmt.Sprintf("%d backups in repo", total)

		return nil

	case KindExport:
		return m.export(ctx, j, t, r, logPath)

	case KindDeleteBackup:
		if err := m.ensureConnected(ctx, j, t, r, logPath); err != nil {
			return err
		}

		v, _ := m.extra.LoadAndDelete(j.ID)
		arg, _ := v.(string) // "service:backupID"

		svc, id, ok := strings.Cut(arg, ":")
		if !ok {
			return errors.New("missing backup to delete")
		}

		res := m.Engine.Run(ctx, m.engineReq(j, t, r, logPath, []string{"backup", "delete", svc, "--backup", id}, false))
		if res.Err != nil {
			return res.Err
		}

		_ = m.Store.DeleteBackupRow(bg, r.ID, id)
		j.BackupID = id
		j.Summary = "deleted backup " + id

		return nil

	case KindBackup:
		return m.backup(ctx, j, t, r, logPath)
	}

	return fmt.Errorf("unknown job kind %q", j.Kind)
}

// ensureConnected runs `repo connect` if this host has no config for the repo.
func (m *Manager) ensureConnected(ctx context.Context, j *store.Job, t store.Tenant, r store.Repo, logPath string) error {
	if m.Engine.ConfigExists(r) {
		return nil
	}

	m.appendLog(j, logPath, "== repo not connected on this host yet: connecting first")

	return m.connect(ctx, j, t, r, logPath, false)
}

func (m *Manager) repoSetup(ctx context.Context, j *store.Job, t store.Tenant, r store.Repo, logPath string) error {
	if r.Archive && j.Kind == KindRepoInit {
		return errors.New("archive repos are read-only and cannot be initialized")
	}

	_ = m.Engine.ResetConfig(r)

	return m.connect(ctx, j, t, r, logPath, j.Kind == KindRepoInit)
}

func (m *Manager) connect(ctx context.Context, j *store.Job, t store.Tenant, r store.Repo, logPath string, init bool) error {
	bg := context.Background()

	if r.MaintUser == "" || r.MaintHost == "" {
		r.MaintUser = "librearca"
		r.MaintHost = fmt.Sprintf("librearca-repo-%d", r.ID)
		_, _ = m.Store.SaveRepo(bg, r)
	}

	// Pre-seed the owner so Kopia records the same user@host on every VM.
	if err := os.MkdirAll(m.Engine.RepoDir(r), 0o700); err != nil {
		return err
	}

	seed := fmt.Sprintf("corso_user = %q\ncorso_host = %q\n", r.MaintUser, r.MaintHost)
	if err := os.WriteFile(m.Engine.ConfigFile(r), []byte(seed), 0o600); err != nil {
		return err
	}

	verb := "connect"
	if init {
		verb = "init"
	}

	args := append([]string{"repo", verb}, engine.StorageArgs(r)...)

	res := m.Engine.Run(ctx, m.engineReq(j, t, r, logPath, args, false))
	if res.Err != nil {
		m.Store.SetRepoStatus(bg, r.ID, "error", "repo "+verb+" failed; see job "+strconv.FormatInt(j.ID, 10))
		_ = m.Engine.ResetConfig(r)

		return res.Err
	}

	if err := m.Engine.PinOwner(r); err != nil {
		return fmt.Errorf("pinning repo owner: %w", err)
	}

	id := m.Engine.RepoIDFromConfig(r)

	if r.CorsoRepoID != "" && id != "" && id != r.CorsoRepoID {
		m.Store.SetRepoStatus(bg, r.ID, "error", "storage holds a different repo than before")
		_ = m.Engine.ResetConfig(r)

		return fmt.Errorf("this storage holds repo %s, but this repo was %s: refusing to switch", id, r.CorsoRepoID)
	}

	r.CorsoRepoID = id
	r.Status = "connected"
	r.StatusDetail = ""
	_, _ = m.Store.SaveRepo(bg, r)

	j.Summary = "repo " + verb + " succeeded (repo id " + id + ")"

	return nil
}

// backupPrintable mirrors the engine's JSON backup summary.
type backupPrintable struct {
	ID                    string `json:"id"`
	Status                string `json:"status"`
	ProtectedResourceID   string `json:"protectedResourceID"`
	ProtectedResourceName string `json:"protectedResourceName"`
	Stats                 struct {
		BytesRead     int64     `json:"bytesRead"`
		BytesUploaded int64     `json:"bytesUploaded"`
		EndedAt       time.Time `json:"endedAt"`
		ErrorCount    int64     `json:"errorCount"`
		ItemsRead     int64     `json:"itemsRead"`
		ItemsSkipped  int64     `json:"itemsSkipped"`
		ItemsWritten  int64     `json:"itemsWritten"`
		StartedAt     time.Time `json:"startedAt"`
	} `json:"stats"`
}

func parsePrintables(out []byte) ([]backupPrintable, error) {
	i := bytes.IndexByte(out, '[')
	if i < 0 {
		if bytes.Contains(out, []byte("No backups available")) || len(bytes.TrimSpace(out)) == 0 {
			return nil, nil
		}

		return nil, errors.New("no JSON in engine output")
	}

	dec := json.NewDecoder(bytes.NewReader(out[i:]))

	var ps []backupPrintable
	if err := dec.Decode(&ps); err != nil {
		return nil, err
	}

	return ps, nil
}

func (m *Manager) refreshBackups(ctx context.Context, j *store.Job, t store.Tenant, r store.Repo, svc, logPath string) (int, error) {
	res := m.Engine.Run(ctx, m.engineReq(j, t, r, logPath, []string{"backup", "list", svc}, true))
	if res.Err != nil {
		return 0, res.Err
	}

	ps, err := parsePrintables(res.Stdout)
	if err != nil {
		return 0, fmt.Errorf("reading backup list: %w", err)
	}

	rows := make([]store.Backup, 0, len(ps))
	for _, p := range ps {
		rows = append(rows, store.Backup{
			RepoID: r.ID, BackupID: p.ID, Service: svc, Resource: firstNonEmpty(p.ProtectedResourceName, p.ProtectedResourceID),
			StartedAt: p.Stats.StartedAt.UTC().Format(time.RFC3339), Status: p.Status,
			Bytes: p.Stats.BytesUploaded, Items: p.Stats.ItemsWritten, Errors: p.Stats.ErrorCount,
		})
	}

	return len(rows), m.Store.ReplaceBackups(context.Background(), r.ID, svc, rows)
}

func (m *Manager) backup(ctx context.Context, j *store.Job, t store.Tenant, r store.Repo, logPath string) error {
	bg := context.Background()

	if r.Archive {
		return errors.New("archive repos are read-only")
	}

	if j.PolicyID == nil || j.ResourceID == nil {
		return errors.New("backup job needs a policy and a resource")
	}

	p, err := m.Store.Policy(bg, *j.PolicyID)
	if err != nil {
		return fmt.Errorf("loading policy: %w", err)
	}

	res, err := m.Store.Resource(bg, *j.ResourceID)
	if err != nil {
		return fmt.Errorf("loading resource: %w", err)
	}

	if err := CheckTestMode(bg, m.Store, p, &res); err != nil {
		return err
	}

	flag, ok := engine.ResourceFlag[p.Service]
	if !ok {
		return fmt.Errorf("unknown service %q", p.Service)
	}

	target := ResourceArg(p.Service, res)
	if target == "" {
		return fmt.Errorf("resource %q has no address usable for %s", res.Name, p.Service)
	}

	if err := m.ensureConnected(ctx, j, t, r, logPath); err != nil {
		return err
	}

	args := []string{"backup", "create", p.Service, flag, target}
	if strings.TrimSpace(p.DataTypes) != "" {
		args = append(args, "--data", strings.ReplaceAll(p.DataTypes, " ", ""))
	}

	// Same as the old script's --fetch-parallelism; empty = engine default.
	if fp, _ := m.Store.Setting(bg, "engine.fetch_parallelism"); fp != "" {
		args = append(args, "--fetch-parallelism", fp)
	}

	out := m.Engine.Run(ctx, m.engineReq(j, t, r, logPath, args, true))

	ps, perr := parsePrintables(out.Stdout)
	if perr == nil && len(ps) > 0 {
		b := ps[0]
		j.BackupID = b.ID
		j.Items = b.Stats.ItemsWritten
		j.Bytes = b.Stats.BytesUploaded
		j.Errors = b.Stats.ErrorCount
		j.Skipped = b.Stats.ItemsSkipped
		j.Summary = fmt.Sprintf("%s: %d items, %s uploaded, %d errors, %d skipped",
			b.Status, b.Stats.ItemsWritten, HumanBytes(b.Stats.BytesUploaded), b.Stats.ErrorCount, b.Stats.ItemsSkipped)

		_ = upsertBackup(bg, m.Store, r.ID, p.Service, b)
	}

	if out.Err != nil {
		return out.Err
	}

	if j.BackupID == "" && !engineSaid(logPath, "service not enabled") {
		return errors.New("engine finished but reported no backup")
	}

	if j.BackupID == "" {
		// The engine exits cleanly without a backup when the account has no
		// mailbox / OneDrive / site for this service ("service not enabled").
		j.Summary = "nothing to back up: this account has no " + serviceNoun[p.Service] + " (unlicensed, room or resource account)"
		m.appendLog(j, logPath, j.Summary)

		return ErrSkipped
	}

	// The new secret worked: drop the previous one kept for rotation.
	if t.PrevSecret != "" {
		t.PrevSecret = ""
		_, _ = m.Store.SaveTenant(bg, t)
		m.Store.LogChange(bg, "system", fmt.Sprintf("tenant %q: previous client secret discarded after a successful backup", t.Name))
	}

	return nil
}

func upsertBackup(ctx context.Context, s *store.Store, repoID int64, svc string, b backupPrintable) error {
	_, err := s.DB.ExecContext(ctx,
		`INSERT OR REPLACE INTO backups(repo_id, backup_id, service, resource, started_at, status, bytes, items, errors)
		 VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		repoID, b.ID, svc, firstNonEmpty(b.ProtectedResourceName, b.ProtectedResourceID),
		b.Stats.StartedAt.UTC().Format(time.RFC3339), b.Status, b.Stats.BytesUploaded, b.Stats.ItemsWritten, b.Stats.ErrorCount)

	return err
}

// ResourceArg picks the identifier the engine expects for a service.
func ResourceArg(service string, r store.Resource) string {
	switch service {
	case "sharepoint":
		return firstNonEmpty(r.URL, r.GraphID)
	case "groups":
		return firstNonEmpty(r.GraphID, r.Email)
	default:
		return firstNonEmpty(r.Email, r.GraphID)
	}
}

func (m *Manager) discover(ctx context.Context, j *store.Job, logPath string) error {
	bg := context.Background()

	if j.TenantID == nil {
		return errors.New("discovery needs a tenant")
	}

	t, err := m.Store.Tenant(bg, *j.TenantID)
	if err != nil {
		return err
	}

	if m.GraphFor == nil {
		return errors.New("internal error: Graph client not configured")
	}

	gc, err := m.GraphFor(bg, t)
	if err != nil {
		return err
	}

	m.appendLog(j, logPath, "== discovering users, sites and groups in tenant "+t.Name)

	// Anything not seen in this run (and listed successfully) is marked gone.
	start := store.Now()
	time.Sleep(1100 * time.Millisecond) // last_seen has second resolution

	markGone := func(kind string) {
		n, err := m.Store.MarkGone(bg, t.ID, kind, start)
		if err == nil && n > 0 {
			m.appendLog(j, logPath, fmt.Sprintf("%d %s(s) no longer in the tenant: marked gone, no longer backed up", n, kind))
		}
	}

	allUsers, err := gc.Users(ctx)
	if err != nil {
		return fmt.Errorf("listing users: %w", err)
	}

	users := allUsers[:0]
	guests := 0

	for _, u := range allUsers {
		if strings.EqualFold(u.UserType, "Guest") {
			guests++
			continue
		}

		users = append(users, u)
		_ = m.Store.UpsertResource(bg, store.Resource{TenantID: t.ID, Kind: "user", GraphID: u.ID, Name: u.DisplayName, Email: firstNonEmpty(u.Mail, u.UPN)})
	}

	m.appendLog(j, logPath, fmt.Sprintf("found %d users (%d guest accounts skipped)", len(users), guests))
	markGone("user")

	sites, err := gc.Sites(ctx)
	if err != nil {
		m.appendLog(j, logPath, "listing sites failed: "+err.Error())
	}

	for _, s := range sites {
		_ = m.Store.UpsertResource(bg, store.Resource{TenantID: t.ID, Kind: "site", GraphID: s.ID, Name: firstNonEmpty(s.DisplayName, s.Name), URL: s.WebURL})
	}

	m.appendLog(j, logPath, fmt.Sprintf("found %d sites", len(sites)))

	if err == nil {
		markGone("site")
	}

	groups, err := gc.Groups(ctx)
	if err != nil {
		m.appendLog(j, logPath, "listing groups failed: "+err.Error())
	}

	for _, g := range groups {
		_ = m.Store.UpsertResource(bg, store.Resource{TenantID: t.ID, Kind: "group", GraphID: g.ID, Name: g.DisplayName, Email: g.Mail})
	}

	m.appendLog(j, logPath, fmt.Sprintf("found %d Microsoft 365 groups", len(groups)))

	if err == nil {
		markGone("group")
	}

	j.Summary = fmt.Sprintf("%d users, %d sites, %d groups", len(users), len(sites), len(groups))
	j.Items = int64(len(users) + len(sites) + len(groups))

	return nil
}

func firstNonEmpty(vs ...string) string {
	for _, v := range vs {
		if v != "" {
			return v
		}
	}

	return ""
}

func HumanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}

	div, exp := int64(unit), 0
	for x := n / unit; x >= unit; x /= unit {
		div *= unit
		exp++
	}

	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}
