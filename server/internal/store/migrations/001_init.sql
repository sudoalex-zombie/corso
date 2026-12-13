CREATE TABLE settings (
  key   TEXT PRIMARY KEY,
  value TEXT NOT NULL
);

CREATE TABLE users (
  id          INTEGER PRIMARY KEY,
  username    TEXT NOT NULL UNIQUE,
  pw_hash     TEXT NOT NULL,
  totp_secret TEXT NOT NULL DEFAULT '',  -- sealed
  role        TEXT NOT NULL DEFAULT 'admin', -- admin | operator | viewer
  created_at  TEXT NOT NULL
);

CREATE TABLE sessions (
  token      TEXT PRIMARY KEY,
  user_id    INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  csrf       TEXT NOT NULL,
  expires_at TEXT NOT NULL
);

CREATE TABLE tenants (
  id             INTEGER PRIMARY KEY,
  name           TEXT NOT NULL,
  azure_tenant   TEXT NOT NULL,
  client_id      TEXT NOT NULL,
  client_secret  TEXT NOT NULL DEFAULT '', -- sealed
  prev_secret    TEXT NOT NULL DEFAULT '', -- sealed, kept until the new one works once
  secret_set_at  TEXT NOT NULL DEFAULT '',
  secret_expires TEXT NOT NULL DEFAULT '', -- YYYY-MM-DD
  created_at     TEXT NOT NULL
);

CREATE TABLE repos (
  id             INTEGER PRIMARY KEY,
  tenant_id      INTEGER NOT NULL REFERENCES tenants(id),
  name           TEXT NOT NULL,
  kind           TEXT NOT NULL,            -- s3 | filesystem
  endpoint       TEXT NOT NULL DEFAULT '',
  bucket         TEXT NOT NULL DEFAULT '',
  prefix         TEXT NOT NULL DEFAULT '',
  region         TEXT NOT NULL DEFAULT '',
  disable_tls    INTEGER NOT NULL DEFAULT 0,
  skip_verify    INTEGER NOT NULL DEFAULT 0,
  path           TEXT NOT NULL DEFAULT '',
  access_key     TEXT NOT NULL DEFAULT '', -- sealed
  secret_key     TEXT NOT NULL DEFAULT '', -- sealed
  passphrase     TEXT NOT NULL DEFAULT '', -- sealed
  corso_repo_id  TEXT NOT NULL DEFAULT '',
  maint_user     TEXT NOT NULL DEFAULT '',
  maint_host     TEXT NOT NULL DEFAULT '',
  archive        INTEGER NOT NULL DEFAULT 0,
  status         TEXT NOT NULL DEFAULT 'new', -- new | connected | error
  status_detail  TEXT NOT NULL DEFAULT '',
  created_at     TEXT NOT NULL
);

CREATE TABLE resources (
  id         INTEGER PRIMARY KEY,
  tenant_id  INTEGER NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
  kind       TEXT NOT NULL,   -- user | site | group
  graph_id   TEXT NOT NULL,
  name       TEXT NOT NULL,
  email      TEXT NOT NULL DEFAULT '',
  url        TEXT NOT NULL DEFAULT '',
  last_seen  TEXT NOT NULL,
  excluded   INTEGER NOT NULL DEFAULT 0,
  UNIQUE (tenant_id, kind, graph_id)
);

CREATE TABLE policies (
  id           INTEGER PRIMARY KEY,
  name         TEXT NOT NULL,
  repo_id      INTEGER NOT NULL REFERENCES repos(id),
  service      TEXT NOT NULL,             -- exchange | onedrive | sharepoint | groups
  data_types   TEXT NOT NULL DEFAULT '',  -- comma separated, empty = all
  mode         TEXT NOT NULL DEFAULT 'list', -- all | list
  resource_ids TEXT NOT NULL DEFAULT '[]', -- JSON array of resources.id
  schedule     TEXT NOT NULL DEFAULT '',  -- cron expression, empty = manual only
  enabled      INTEGER NOT NULL DEFAULT 1,
  created_at   TEXT NOT NULL
);

CREATE TABLE jobs (
  id          INTEGER PRIMARY KEY,
  kind        TEXT NOT NULL,   -- backup | maintenance | repo-connect | repo-init | discovery | list-backups
  policy_id   INTEGER,
  repo_id     INTEGER,
  tenant_id   INTEGER,
  resource_id INTEGER,
  label       TEXT NOT NULL DEFAULT '',
  trigger     TEXT NOT NULL DEFAULT 'manual', -- manual | schedule
  state       TEXT NOT NULL,   -- queued | running | succeeded | failed | cancelled | interrupted
  queued_at   TEXT NOT NULL,
  started_at  TEXT NOT NULL DEFAULT '',
  finished_at TEXT NOT NULL DEFAULT '',
  exit_code   INTEGER,
  backup_id   TEXT NOT NULL DEFAULT '',
  items       INTEGER NOT NULL DEFAULT 0,
  bytes       INTEGER NOT NULL DEFAULT 0,
  errors      INTEGER NOT NULL DEFAULT 0,
  skipped     INTEGER NOT NULL DEFAULT 0,
  summary     TEXT NOT NULL DEFAULT '',
  log_path    TEXT NOT NULL DEFAULT '',
  debug       INTEGER NOT NULL DEFAULT 0,
  pinned      INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX jobs_state ON jobs(state);
CREATE INDEX jobs_policy ON jobs(policy_id, queued_at);

CREATE TABLE backups (
  repo_id     INTEGER NOT NULL REFERENCES repos(id) ON DELETE CASCADE,
  backup_id   TEXT NOT NULL,
  service     TEXT NOT NULL,
  resource    TEXT NOT NULL,
  started_at  TEXT NOT NULL,
  status      TEXT NOT NULL,
  bytes       INTEGER NOT NULL DEFAULT 0,
  items       INTEGER NOT NULL DEFAULT 0,
  errors      INTEGER NOT NULL DEFAULT 0,
  PRIMARY KEY (repo_id, backup_id)
);

CREATE TABLE change_log (
  id     INTEGER PRIMARY KEY,
  at     TEXT NOT NULL,
  who    TEXT NOT NULL,
  what   TEXT NOT NULL
);
