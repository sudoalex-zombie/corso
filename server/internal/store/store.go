// Package store is the server's SQLite database: settings, credentials
// (sealed), repos, policies, jobs and the cached backup index.
package store

import (
	"context"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"sort"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

//go:embed migrations/*.sql
var migrations embed.FS

var ErrNotFound = errors.New("not found")

type Store struct {
	DB *sql.DB
}

func Now() string { return time.Now().UTC().Format(time.RFC3339) }

func Open(path string) (*Store, error) {
	dsn := "file:" + path + "?_pragma=foreign_keys(1)&_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)"

	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}

	db.SetMaxOpenConns(1)

	s := &Store{DB: db}
	if err := s.migrate(context.Background()); err != nil {
		db.Close()
		return nil, err
	}

	return s, nil
}

func (s *Store) Close() error { return s.DB.Close() }

// SchemaVersion returns the number of applied migrations.
func (s *Store) SchemaVersion(ctx context.Context) (int, error) {
	var v int
	err := s.DB.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&v)

	return v, err
}

// LatestSchemaVersion is the number of migrations shipped in this build.
func LatestSchemaVersion() int {
	names, _ := fs.Glob(migrations, "migrations/*.sql")
	return len(names)
}

func (s *Store) migrate(ctx context.Context) error {
	names, err := fs.Glob(migrations, "migrations/*.sql")
	if err != nil {
		return err
	}

	sort.Strings(names)

	cur, err := s.SchemaVersion(ctx)
	if err != nil {
		return err
	}

	if cur > len(names) {
		return fmt.Errorf("database schema v%d is newer than this build supports (v%d)", cur, len(names))
	}

	for i := cur; i < len(names); i++ {
		b, err := migrations.ReadFile(names[i])
		if err != nil {
			return err
		}

		tx, err := s.DB.BeginTx(ctx, nil)
		if err != nil {
			return err
		}

		if _, err := tx.ExecContext(ctx, string(b)); err != nil {
			tx.Rollback()
			return fmt.Errorf("migration %s: %w", names[i], err)
		}

		if _, err := tx.ExecContext(ctx, fmt.Sprintf(`PRAGMA user_version = %d`, i+1)); err != nil {
			tx.Rollback()
			return err
		}

		if err := tx.Commit(); err != nil {
			return err
		}
	}

	return nil
}

// ---------------------------------------------------------------------------
// settings
// ---------------------------------------------------------------------------

func (s *Store) Setting(ctx context.Context, key string) (string, error) {
	var v string

	err := s.DB.QueryRowContext(ctx, `SELECT value FROM settings WHERE key = ?`, key).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}

	return v, err
}

func (s *Store) SetSetting(ctx context.Context, key, value string) error {
	_, err := s.DB.ExecContext(ctx,
		`INSERT INTO settings(key, value) VALUES(?, ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value`,
		key, value)

	return err
}

func (s *Store) Settings(ctx context.Context) (map[string]string, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT key, value FROM settings`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := map[string]string{}

	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			return nil, err
		}

		out[k] = v
	}

	return out, rows.Err()
}

// LogChange records a settings or credential change (never the secret value).
func (s *Store) LogChange(ctx context.Context, who, what string) {
	_, _ = s.DB.ExecContext(ctx, `INSERT INTO change_log(at, who, what) VALUES(?, ?, ?)`, Now(), who, what)
}

type Change struct {
	At   string `json:"at"`
	Who  string `json:"who"`
	What string `json:"what"`
}

func (s *Store) Changes(ctx context.Context, limit int) ([]Change, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT at, who, what FROM change_log ORDER BY id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []Change

	for rows.Next() {
		var c Change
		if err := rows.Scan(&c.At, &c.Who, &c.What); err != nil {
			return nil, err
		}

		out = append(out, c)
	}

	return out, rows.Err()
}

// ---------------------------------------------------------------------------
// users and sessions
// ---------------------------------------------------------------------------

type User struct {
	ID         int64  `json:"id"`
	Username   string `json:"username"`
	PwHash     string `json:"-"`
	TOTPSecret string `json:"-"` // sealed
	Role       string `json:"role"`
	CreatedAt  string `json:"createdAt"`
}

func (s *Store) CountUsers(ctx context.Context) (int, error) {
	var n int
	err := s.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM users`).Scan(&n)

	return n, err
}

func (s *Store) CreateUser(ctx context.Context, u User) (int64, error) {
	res, err := s.DB.ExecContext(ctx,
		`INSERT INTO users(username, pw_hash, totp_secret, role, created_at) VALUES(?, ?, ?, ?, ?)`,
		u.Username, u.PwHash, u.TOTPSecret, u.Role, Now())
	if err != nil {
		return 0, err
	}

	return res.LastInsertId()
}

func scanUser(row interface{ Scan(...any) error }) (User, error) {
	var u User

	err := row.Scan(&u.ID, &u.Username, &u.PwHash, &u.TOTPSecret, &u.Role, &u.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return u, ErrNotFound
	}

	return u, err
}

const userCols = `id, username, pw_hash, totp_secret, role, created_at`

func (s *Store) UserByName(ctx context.Context, name string) (User, error) {
	return scanUser(s.DB.QueryRowContext(ctx, `SELECT `+userCols+` FROM users WHERE username = ?`, name))
}

func (s *Store) UserByID(ctx context.Context, id int64) (User, error) {
	return scanUser(s.DB.QueryRowContext(ctx, `SELECT `+userCols+` FROM users WHERE id = ?`, id))
}

func (s *Store) Users(ctx context.Context) ([]User, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT `+userCols+` FROM users ORDER BY username`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []User

	for rows.Next() {
		u, err := scanUser(rows)
		if err != nil {
			return nil, err
		}

		out = append(out, u)
	}

	return out, rows.Err()
}

func (s *Store) UpdateUser(ctx context.Context, u User) error {
	_, err := s.DB.ExecContext(ctx, `UPDATE users SET pw_hash = ?, totp_secret = ?, role = ? WHERE id = ?`,
		u.PwHash, u.TOTPSecret, u.Role, u.ID)

	return err
}

func (s *Store) DeleteUser(ctx context.Context, id int64) error {
	_, err := s.DB.ExecContext(ctx, `DELETE FROM users WHERE id = ?`, id)
	return err
}

type Session struct {
	Token     string
	UserID    int64
	CSRF      string
	ExpiresAt time.Time
}

func (s *Store) CreateSession(ctx context.Context, sess Session) error {
	_, err := s.DB.ExecContext(ctx, `INSERT INTO sessions(token, user_id, csrf, expires_at) VALUES(?, ?, ?, ?)`,
		sess.Token, sess.UserID, sess.CSRF, sess.ExpiresAt.UTC().Format(time.RFC3339))

	return err
}

func (s *Store) SessionByToken(ctx context.Context, token string) (Session, error) {
	var (
		sess Session
		exp  string
	)

	err := s.DB.QueryRowContext(ctx, `SELECT token, user_id, csrf, expires_at FROM sessions WHERE token = ?`, token).
		Scan(&sess.Token, &sess.UserID, &sess.CSRF, &exp)
	if errors.Is(err, sql.ErrNoRows) {
		return sess, ErrNotFound
	}

	if err != nil {
		return sess, err
	}

	sess.ExpiresAt, _ = time.Parse(time.RFC3339, exp)

	return sess, nil
}

func (s *Store) DeleteSession(ctx context.Context, token string) error {
	_, err := s.DB.ExecContext(ctx, `DELETE FROM sessions WHERE token = ?`, token)
	return err
}

func (s *Store) PurgeSessions(ctx context.Context) {
	_, _ = s.DB.ExecContext(ctx, `DELETE FROM sessions WHERE expires_at < ?`, Now())
}

// ---------------------------------------------------------------------------
// tenants
// ---------------------------------------------------------------------------

type Tenant struct {
	ID            int64  `json:"id"`
	Name          string `json:"name"`
	AzureTenant   string `json:"azureTenantId"`
	ClientID      string `json:"clientId"`
	ClientSecret  string `json:"-"` // sealed
	PrevSecret    string `json:"-"` // sealed
	SecretSetAt   string `json:"secretSetAt"`
	SecretExpires string `json:"secretExpires"`
	CreatedAt     string `json:"createdAt"`
}

const tenantCols = `id, name, azure_tenant, client_id, client_secret, prev_secret, secret_set_at, secret_expires, created_at`

func scanTenant(row interface{ Scan(...any) error }) (Tenant, error) {
	var t Tenant

	err := row.Scan(&t.ID, &t.Name, &t.AzureTenant, &t.ClientID, &t.ClientSecret, &t.PrevSecret,
		&t.SecretSetAt, &t.SecretExpires, &t.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return t, ErrNotFound
	}

	return t, err
}

func (s *Store) Tenants(ctx context.Context) ([]Tenant, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT `+tenantCols+` FROM tenants ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []Tenant

	for rows.Next() {
		t, err := scanTenant(rows)
		if err != nil {
			return nil, err
		}

		out = append(out, t)
	}

	return out, rows.Err()
}

func (s *Store) Tenant(ctx context.Context, id int64) (Tenant, error) {
	return scanTenant(s.DB.QueryRowContext(ctx, `SELECT `+tenantCols+` FROM tenants WHERE id = ?`, id))
}

func (s *Store) SaveTenant(ctx context.Context, t Tenant) (int64, error) {
	if t.ID == 0 {
		res, err := s.DB.ExecContext(ctx,
			`INSERT INTO tenants(name, azure_tenant, client_id, client_secret, prev_secret, secret_set_at, secret_expires, created_at)
			 VALUES(?, ?, ?, ?, ?, ?, ?, ?)`,
			t.Name, t.AzureTenant, t.ClientID, t.ClientSecret, t.PrevSecret, t.SecretSetAt, t.SecretExpires, Now())
		if err != nil {
			return 0, err
		}

		return res.LastInsertId()
	}

	_, err := s.DB.ExecContext(ctx,
		`UPDATE tenants SET name = ?, azure_tenant = ?, client_id = ?, client_secret = ?, prev_secret = ?,
		 secret_set_at = ?, secret_expires = ? WHERE id = ?`,
		t.Name, t.AzureTenant, t.ClientID, t.ClientSecret, t.PrevSecret, t.SecretSetAt, t.SecretExpires, t.ID)

	return t.ID, err
}

func (s *Store) DeleteTenant(ctx context.Context, id int64) error {
	_, err := s.DB.ExecContext(ctx, `DELETE FROM tenants WHERE id = ?`, id)
	return err
}

// ---------------------------------------------------------------------------
// repos
// ---------------------------------------------------------------------------

type Repo struct {
	ID           int64  `json:"id"`
	TenantID     int64  `json:"tenantId"`
	Name         string `json:"name"`
	Kind         string `json:"kind"`
	Endpoint     string `json:"endpoint"`
	Bucket       string `json:"bucket"`
	Prefix       string `json:"prefix"`
	Region       string `json:"region"`
	DisableTLS   bool   `json:"disableTls"`
	SkipVerify   bool   `json:"skipVerify"`
	Path         string `json:"path"`
	AccessKey    string `json:"-"` // sealed
	SecretKey    string `json:"-"` // sealed
	Passphrase   string `json:"-"` // sealed
	CorsoRepoID  string `json:"corsoRepoId"`
	MaintUser    string `json:"maintUser"`
	MaintHost    string `json:"maintHost"`
	Archive      bool   `json:"archive"`
	Status       string `json:"status"`
	StatusDetail string `json:"statusDetail"`
	CreatedAt    string `json:"createdAt"`
}

const repoCols = `id, tenant_id, name, kind, endpoint, bucket, prefix, region, disable_tls, skip_verify, path,
	access_key, secret_key, passphrase, corso_repo_id, maint_user, maint_host, archive, status, status_detail, created_at`

func scanRepo(row interface{ Scan(...any) error }) (Repo, error) {
	var r Repo

	err := row.Scan(&r.ID, &r.TenantID, &r.Name, &r.Kind, &r.Endpoint, &r.Bucket, &r.Prefix, &r.Region,
		&r.DisableTLS, &r.SkipVerify, &r.Path, &r.AccessKey, &r.SecretKey, &r.Passphrase, &r.CorsoRepoID,
		&r.MaintUser, &r.MaintHost, &r.Archive, &r.Status, &r.StatusDetail, &r.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return r, ErrNotFound
	}

	return r, err
}

func (s *Store) Repos(ctx context.Context) ([]Repo, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT `+repoCols+` FROM repos ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []Repo

	for rows.Next() {
		r, err := scanRepo(rows)
		if err != nil {
			return nil, err
		}

		out = append(out, r)
	}

	return out, rows.Err()
}

func (s *Store) Repo(ctx context.Context, id int64) (Repo, error) {
	return scanRepo(s.DB.QueryRowContext(ctx, `SELECT `+repoCols+` FROM repos WHERE id = ?`, id))
}

func (s *Store) SaveRepo(ctx context.Context, r Repo) (int64, error) {
	if r.ID == 0 {
		res, err := s.DB.ExecContext(ctx,
			`INSERT INTO repos(tenant_id, name, kind, endpoint, bucket, prefix, region, disable_tls, skip_verify, path,
			 access_key, secret_key, passphrase, corso_repo_id, maint_user, maint_host, archive, status, status_detail, created_at)
			 VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			r.TenantID, r.Name, r.Kind, r.Endpoint, r.Bucket, r.Prefix, r.Region, r.DisableTLS, r.SkipVerify, r.Path,
			r.AccessKey, r.SecretKey, r.Passphrase, r.CorsoRepoID, r.MaintUser, r.MaintHost, r.Archive,
			orDefault(r.Status, "new"), r.StatusDetail, Now())
		if err != nil {
			return 0, err
		}

		return res.LastInsertId()
	}

	_, err := s.DB.ExecContext(ctx,
		`UPDATE repos SET tenant_id = ?, name = ?, kind = ?, endpoint = ?, bucket = ?, prefix = ?, region = ?,
		 disable_tls = ?, skip_verify = ?, path = ?, access_key = ?, secret_key = ?, passphrase = ?, corso_repo_id = ?,
		 maint_user = ?, maint_host = ?, archive = ?, status = ?, status_detail = ? WHERE id = ?`,
		r.TenantID, r.Name, r.Kind, r.Endpoint, r.Bucket, r.Prefix, r.Region, r.DisableTLS, r.SkipVerify, r.Path,
		r.AccessKey, r.SecretKey, r.Passphrase, r.CorsoRepoID, r.MaintUser, r.MaintHost, r.Archive,
		r.Status, r.StatusDetail, r.ID)

	return r.ID, err
}

func (s *Store) SetRepoStatus(ctx context.Context, id int64, status, detail string) {
	_, _ = s.DB.ExecContext(ctx, `UPDATE repos SET status = ?, status_detail = ? WHERE id = ?`, status, detail, id)
}

func (s *Store) DeleteRepo(ctx context.Context, id int64) error {
	_, err := s.DB.ExecContext(ctx, `DELETE FROM repos WHERE id = ?`, id)
	return err
}

// ---------------------------------------------------------------------------
// resources
// ---------------------------------------------------------------------------

type Resource struct {
	ID       int64  `json:"id"`
	TenantID int64  `json:"tenantId"`
	Kind     string `json:"kind"`
	GraphID  string `json:"graphId"`
	Name     string `json:"name"`
	Email    string `json:"email"`
	URL      string `json:"url"`
	LastSeen string `json:"lastSeen"`
	Excluded bool   `json:"excluded"`
	// Gone is set when discovery no longer finds the resource.
	Gone bool `json:"gone"`
}

func (s *Store) UpsertResource(ctx context.Context, r Resource) error {
	_, err := s.DB.ExecContext(ctx,
		`INSERT INTO resources(tenant_id, kind, graph_id, name, email, url, last_seen) VALUES(?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(tenant_id, kind, graph_id) DO UPDATE SET name = excluded.name, email = excluded.email,
		 url = excluded.url, last_seen = excluded.last_seen, gone = 0`,
		r.TenantID, r.Kind, r.GraphID, r.Name, r.Email, r.URL, Now())

	return err
}

func (s *Store) Resources(ctx context.Context, tenantID int64, kind, q string) ([]Resource, error) {
	query := `SELECT id, tenant_id, kind, graph_id, name, email, url, last_seen, excluded, gone FROM resources WHERE tenant_id = ?`
	args := []any{tenantID}

	if kind != "" {
		query += ` AND kind = ?`
		args = append(args, kind)
	}

	if q != "" {
		query += ` AND (name LIKE ? OR email LIKE ? OR url LIKE ?)`
		like := "%" + q + "%"
		args = append(args, like, like, like)
	}

	query += ` ORDER BY kind, name`

	rows, err := s.DB.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []Resource

	for rows.Next() {
		var r Resource
		if err := rows.Scan(&r.ID, &r.TenantID, &r.Kind, &r.GraphID, &r.Name, &r.Email, &r.URL, &r.LastSeen, &r.Excluded, &r.Gone); err != nil {
			return nil, err
		}

		out = append(out, r)
	}

	return out, rows.Err()
}

func (s *Store) Resource(ctx context.Context, id int64) (Resource, error) {
	var r Resource

	err := s.DB.QueryRowContext(ctx,
		`SELECT id, tenant_id, kind, graph_id, name, email, url, last_seen, excluded, gone FROM resources WHERE id = ?`, id).
		Scan(&r.ID, &r.TenantID, &r.Kind, &r.GraphID, &r.Name, &r.Email, &r.URL, &r.LastSeen, &r.Excluded, &r.Gone)
	if errors.Is(err, sql.ErrNoRows) {
		return r, ErrNotFound
	}

	return r, err
}

// MarkGone flags resources of a kind that discovery didn't see since `since`.
func (s *Store) MarkGone(ctx context.Context, tenantID int64, kind, since string) (int64, error) {
	res, err := s.DB.ExecContext(ctx,
		`UPDATE resources SET gone = 1 WHERE tenant_id = ? AND kind = ? AND last_seen < ? AND gone = 0`, tenantID, kind, since)
	if err != nil {
		return 0, err
	}

	return res.RowsAffected()
}

func (s *Store) SetResourceExcluded(ctx context.Context, id int64, excluded bool) error {
	_, err := s.DB.ExecContext(ctx, `UPDATE resources SET excluded = ? WHERE id = ?`, excluded, id)
	return err
}

// ---------------------------------------------------------------------------
// policies
// ---------------------------------------------------------------------------

type Policy struct {
	ID          int64  `json:"id"`
	Name        string `json:"name"`
	RepoID      int64  `json:"repoId"`
	Service     string `json:"service"`
	DataTypes   string `json:"dataTypes"`
	Mode        string `json:"mode"`
	ResourceIDs string `json:"resourceIds"` // JSON array
	Schedule    string `json:"schedule"`
	Enabled     bool   `json:"enabled"`
	CreatedAt   string `json:"createdAt"`
}

const policyCols = `id, name, repo_id, service, data_types, mode, resource_ids, schedule, enabled, created_at`

func scanPolicy(row interface{ Scan(...any) error }) (Policy, error) {
	var p Policy

	err := row.Scan(&p.ID, &p.Name, &p.RepoID, &p.Service, &p.DataTypes, &p.Mode, &p.ResourceIDs, &p.Schedule, &p.Enabled, &p.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return p, ErrNotFound
	}

	return p, err
}

func (s *Store) Policies(ctx context.Context) ([]Policy, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT `+policyCols+` FROM policies ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []Policy

	for rows.Next() {
		p, err := scanPolicy(rows)
		if err != nil {
			return nil, err
		}

		out = append(out, p)
	}

	return out, rows.Err()
}

func (s *Store) Policy(ctx context.Context, id int64) (Policy, error) {
	return scanPolicy(s.DB.QueryRowContext(ctx, `SELECT `+policyCols+` FROM policies WHERE id = ?`, id))
}

func (s *Store) SavePolicy(ctx context.Context, p Policy) (int64, error) {
	if p.ResourceIDs == "" {
		p.ResourceIDs = "[]"
	}

	if p.ID == 0 {
		res, err := s.DB.ExecContext(ctx,
			`INSERT INTO policies(name, repo_id, service, data_types, mode, resource_ids, schedule, enabled, created_at)
			 VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			p.Name, p.RepoID, p.Service, p.DataTypes, p.Mode, p.ResourceIDs, p.Schedule, p.Enabled, Now())
		if err != nil {
			return 0, err
		}

		return res.LastInsertId()
	}

	_, err := s.DB.ExecContext(ctx,
		`UPDATE policies SET name = ?, repo_id = ?, service = ?, data_types = ?, mode = ?, resource_ids = ?,
		 schedule = ?, enabled = ? WHERE id = ?`,
		p.Name, p.RepoID, p.Service, p.DataTypes, p.Mode, p.ResourceIDs, p.Schedule, p.Enabled, p.ID)

	return p.ID, err
}

func (s *Store) DeletePolicy(ctx context.Context, id int64) error {
	_, err := s.DB.ExecContext(ctx, `DELETE FROM policies WHERE id = ?`, id)
	return err
}

// ---------------------------------------------------------------------------
// jobs
// ---------------------------------------------------------------------------

type Job struct {
	ID         int64  `json:"id"`
	Kind       string `json:"kind"`
	PolicyID   *int64 `json:"policyId"`
	RepoID     *int64 `json:"repoId"`
	TenantID   *int64 `json:"tenantId"`
	ResourceID *int64 `json:"resourceId"`
	Label      string `json:"label"`
	Trigger    string `json:"trigger"`
	State      string `json:"state"`
	QueuedAt   string `json:"queuedAt"`
	StartedAt  string `json:"startedAt"`
	FinishedAt string `json:"finishedAt"`
	ExitCode   *int   `json:"exitCode"`
	BackupID   string `json:"backupId"`
	Items      int64  `json:"items"`
	Bytes      int64  `json:"bytes"`
	Errors     int64  `json:"errors"`
	Skipped    int64  `json:"skipped"`
	Summary    string `json:"summary"`
	LogPath    string `json:"-"`
	Debug      bool   `json:"debug"`
	Pinned     bool   `json:"pinned"`
}

const jobCols = `id, kind, policy_id, repo_id, tenant_id, resource_id, label, trigger, state, queued_at, started_at,
	finished_at, exit_code, backup_id, items, bytes, errors, skipped, summary, log_path, debug, pinned`

func scanJob(row interface{ Scan(...any) error }) (Job, error) {
	var j Job

	err := row.Scan(&j.ID, &j.Kind, &j.PolicyID, &j.RepoID, &j.TenantID, &j.ResourceID, &j.Label, &j.Trigger,
		&j.State, &j.QueuedAt, &j.StartedAt, &j.FinishedAt, &j.ExitCode, &j.BackupID, &j.Items, &j.Bytes,
		&j.Errors, &j.Skipped, &j.Summary, &j.LogPath, &j.Debug, &j.Pinned)
	if errors.Is(err, sql.ErrNoRows) {
		return j, ErrNotFound
	}

	return j, err
}

func (s *Store) CreateJob(ctx context.Context, j Job) (int64, error) {
	res, err := s.DB.ExecContext(ctx,
		`INSERT INTO jobs(kind, policy_id, repo_id, tenant_id, resource_id, label, trigger, state, queued_at, debug)
		 VALUES(?, ?, ?, ?, ?, ?, ?, 'queued', ?, ?)`,
		j.Kind, j.PolicyID, j.RepoID, j.TenantID, j.ResourceID, j.Label, orDefault(j.Trigger, "manual"), Now(), j.Debug)
	if err != nil {
		return 0, err
	}

	return res.LastInsertId()
}

func (s *Store) Job(ctx context.Context, id int64) (Job, error) {
	return scanJob(s.DB.QueryRowContext(ctx, `SELECT `+jobCols+` FROM jobs WHERE id = ?`, id))
}

type JobFilter struct {
	State    string
	PolicyID int64
	RepoID   int64
	Kind     string
	Limit    int
	// Oldest returns the oldest jobs first (the dispatcher's order).
	Oldest bool
}

func (s *Store) Jobs(ctx context.Context, f JobFilter) ([]Job, error) {
	q := `SELECT ` + jobCols + ` FROM jobs WHERE 1=1`

	var args []any

	if f.State != "" {
		states := strings.Split(f.State, ",")
		q += ` AND state IN (?` + strings.Repeat(`, ?`, len(states)-1) + `)`

		for _, st := range states {
			args = append(args, st)
		}
	}

	if f.PolicyID != 0 {
		q += ` AND policy_id = ?`
		args = append(args, f.PolicyID)
	}

	if f.RepoID != 0 {
		q += ` AND repo_id = ?`
		args = append(args, f.RepoID)
	}

	if f.Kind != "" {
		q += ` AND kind = ?`
		args = append(args, f.Kind)
	}

	if f.Limit <= 0 {
		f.Limit = 200
	}

	order := "DESC"
	if f.Oldest {
		order = "ASC"
	}

	q += ` ORDER BY id ` + order + ` LIMIT ?`
	args = append(args, f.Limit)

	rows, err := s.DB.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []Job

	for rows.Next() {
		j, err := scanJob(rows)
		if err != nil {
			return nil, err
		}

		out = append(out, j)
	}

	return out, rows.Err()
}

func (s *Store) JobStarted(ctx context.Context, id int64, logPath string) error {
	_, err := s.DB.ExecContext(ctx, `UPDATE jobs SET state = 'running', started_at = ?, log_path = ? WHERE id = ?`,
		Now(), logPath, id)

	return err
}

func (s *Store) JobFinished(ctx context.Context, j Job) error {
	_, err := s.DB.ExecContext(ctx,
		`UPDATE jobs SET state = ?, finished_at = ?, exit_code = ?, backup_id = ?, items = ?, bytes = ?, errors = ?,
		 skipped = ?, summary = ? WHERE id = ?`,
		j.State, Now(), j.ExitCode, j.BackupID, j.Items, j.Bytes, j.Errors, j.Skipped, j.Summary, j.ID)

	return err
}

func (s *Store) SetJobPinned(ctx context.Context, id int64, pinned bool) error {
	_, err := s.DB.ExecContext(ctx, `UPDATE jobs SET pinned = ? WHERE id = ?`, pinned, id)
	return err
}

// CountJobs counts jobs in a state.
func (s *Store) CountJobs(ctx context.Context, state string) int {
	var n int
	_ = s.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM jobs WHERE state = ?`, state).Scan(&n)

	return n
}

// MarkInterrupted marks jobs left running by a previous process.
func (s *Store) MarkInterrupted(ctx context.Context) (int64, error) {
	res, err := s.DB.ExecContext(ctx,
		`UPDATE jobs SET state = 'interrupted', finished_at = ?, summary = 'server restarted while the job ran'
		 WHERE state = 'running'`, Now())
	if err != nil {
		return 0, err
	}

	return res.RowsAffected()
}

// LastFinished returns the most recent finished job for a policy+resource.
func (s *Store) LastFinished(ctx context.Context, policyID int64, resourceID *int64, state string) (Job, error) {
	q := `SELECT ` + jobCols + ` FROM jobs WHERE policy_id = ? AND state IN ('succeeded','skipped','failed','cancelled','interrupted')`
	args := []any{policyID}

	if state != "" {
		q = `SELECT ` + jobCols + ` FROM jobs WHERE policy_id = ? AND state = ?`
		args = append(args, state)
	}

	if resourceID != nil {
		q += ` AND resource_id = ?`
		args = append(args, *resourceID)
	}

	q += ` ORDER BY id DESC LIMIT 1`

	return scanJob(s.DB.QueryRowContext(ctx, q, args...))
}

// OldLogs returns log paths of unpinned finished jobs older than the cutoff.
func (s *Store) OldLogs(ctx context.Context, before time.Time) ([]string, error) {
	rows, err := s.DB.QueryContext(ctx,
		`SELECT log_path FROM jobs WHERE pinned = 0 AND log_path != '' AND finished_at != '' AND finished_at < ?`,
		before.UTC().Format(time.RFC3339))
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []string

	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			return nil, err
		}

		out = append(out, p)
	}

	return out, rows.Err()
}

func (s *Store) ClearLogPath(ctx context.Context, path string) {
	_, _ = s.DB.ExecContext(ctx, `UPDATE jobs SET log_path = '' WHERE log_path = ?`, path)
}

// ---------------------------------------------------------------------------
// backups index
// ---------------------------------------------------------------------------

type Backup struct {
	RepoID    int64  `json:"repoId"`
	BackupID  string `json:"backupId"`
	Service   string `json:"service"`
	Resource  string `json:"resource"`
	StartedAt string `json:"startedAt"`
	Status    string `json:"status"`
	Bytes     int64  `json:"bytes"`
	Items     int64  `json:"items"`
	Errors    int64  `json:"errors"`
}

func (s *Store) ReplaceBackups(ctx context.Context, repoID int64, service string, bs []Backup) error {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}

	if _, err := tx.ExecContext(ctx, `DELETE FROM backups WHERE repo_id = ? AND service = ?`, repoID, service); err != nil {
		tx.Rollback()
		return err
	}

	for _, b := range bs {
		if _, err := tx.ExecContext(ctx,
			`INSERT OR REPLACE INTO backups(repo_id, backup_id, service, resource, started_at, status, bytes, items, errors)
			 VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			repoID, b.BackupID, service, b.Resource, b.StartedAt, b.Status, b.Bytes, b.Items, b.Errors); err != nil {
			tx.Rollback()
			return err
		}
	}

	return tx.Commit()
}

func (s *Store) Backups(ctx context.Context, repoID int64, resource string) ([]Backup, error) {
	q := `SELECT repo_id, backup_id, service, resource, started_at, status, bytes, items, errors FROM backups WHERE 1=1`

	var args []any

	if repoID != 0 {
		q += ` AND repo_id = ?`
		args = append(args, repoID)
	}

	if resource != "" {
		q += ` AND resource LIKE ?`
		args = append(args, "%"+resource+"%")
	}

	q += ` ORDER BY started_at DESC LIMIT 1000`

	rows, err := s.DB.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []Backup

	for rows.Next() {
		var b Backup
		if err := rows.Scan(&b.RepoID, &b.BackupID, &b.Service, &b.Resource, &b.StartedAt, &b.Status, &b.Bytes, &b.Items, &b.Errors); err != nil {
			return nil, err
		}

		out = append(out, b)
	}

	return out, rows.Err()
}

func (s *Store) DeleteBackupRow(ctx context.Context, repoID int64, backupID string) error {
	_, err := s.DB.ExecContext(ctx, `DELETE FROM backups WHERE repo_id = ? AND backup_id = ?`, repoID, backupID)
	return err
}

func orDefault(v, d string) string {
	if v == "" {
		return d
	}

	return v
}
