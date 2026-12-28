-- Initial schema: one project = one compose.yaml.
-- Dates: RFC 3339 text (UTC). *_enc columns: encrypted (AES-256-GCM, secret.key key).

CREATE TABLE settings (key TEXT PRIMARY KEY, value TEXT NOT NULL);

-- expires_at: old key still accepted for a few minutes after a rotation.
CREATE TABLE api_keys (id TEXT PRIMARY KEY, hash TEXT NOT NULL UNIQUE, created_at TEXT NOT NULL, expires_at TEXT);

CREATE TABLE projects (
    id           TEXT PRIMARY KEY,
    name         TEXT NOT NULL UNIQUE,
    description  TEXT NOT NULL DEFAULT '',
    compose_enc  BLOB NOT NULL,              -- the saved compose.yaml
    revision     INTEGER NOT NULL DEFAULT 1, -- +1 on every save (compose file or variables)
    env_enc      BLOB,                       -- shared variables (.env of the project)
    deployed_top_enc BLOB,                   -- compose file of the last deployment (volumes, networks…)
    deployed_env_enc BLOB,                   -- shared variables of the last full deployment
    groups_json  TEXT NOT NULL DEFAULT '[]',
    git_json     TEXT NOT NULL DEFAULT '',   -- link to the compose file of a repository
    git_base_enc BLOB,                       -- last repository version applied or ignored
    git_changes  INTEGER NOT NULL DEFAULT 0, -- pending differences (last check)
    created_at   TEXT NOT NULL,
    updated_at   TEXT NOT NULL
);

CREATE TABLE services (
    id            TEXT PRIMARY KEY,
    project_id    TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    name          TEXT NOT NULL,             -- name in the saved compose file
    removed       INTEGER NOT NULL DEFAULT 0,-- removed from the compose file, containers deleted at the next deployment
    stopped       INTEGER NOT NULL DEFAULT 0,
    deployed_name TEXT NOT NULL DEFAULT '',
    deployed_enc  BLOB,                      -- live YAML block
    deployed_env_enc BLOB,                   -- shared variables used by the live container
    deployed_hash TEXT NOT NULL DEFAULT '',  -- fingerprint of what is live
    deployment_id TEXT NOT NULL DEFAULT '',  -- live deployment
    hook_token    TEXT NOT NULL UNIQUE,
    update_json   TEXT NOT NULL DEFAULT '',  -- image update available
    created_at    TEXT NOT NULL,
    updated_at    TEXT NOT NULL
);
CREATE UNIQUE INDEX services_name ON services (project_id, name) WHERE removed = 0;

CREATE TABLE jobs (
    id TEXT PRIMARY KEY, type TEXT NOT NULL, status TEXT NOT NULL,
    title TEXT NOT NULL DEFAULT '', project_id TEXT NOT NULL DEFAULT '', service_ids TEXT NOT NULL DEFAULT '[]',
    actor TEXT NOT NULL DEFAULT '', trigger TEXT NOT NULL DEFAULT 'manual',
    steps_json TEXT NOT NULL DEFAULT '[]', result_json TEXT NOT NULL DEFAULT '', error TEXT NOT NULL DEFAULT '',
    created_at TEXT NOT NULL, started_at TEXT, finished_at TEXT
);
CREATE INDEX jobs_type ON jobs (type, id);

CREATE TABLE job_logs (
    job_id TEXT NOT NULL REFERENCES jobs(id) ON DELETE CASCADE, seq INTEGER NOT NULL, ts TEXT NOT NULL,
    level TEXT NOT NULL, service TEXT NOT NULL DEFAULT '', message TEXT NOT NULL,
    PRIMARY KEY (job_id, seq)
) WITHOUT ROWID;

CREATE TABLE deployments (
    id TEXT PRIMARY KEY, job_id TEXT NOT NULL DEFAULT '', project_id TEXT NOT NULL, service_id TEXT NOT NULL REFERENCES services(id) ON DELETE CASCADE,
    service_name TEXT NOT NULL, status TEXT NOT NULL, trigger TEXT NOT NULL, actor TEXT NOT NULL DEFAULT '',
    image TEXT NOT NULL DEFAULT '', image_id TEXT NOT NULL DEFAULT '', image_digest TEXT NOT NULL DEFAULT '',
    repository TEXT NOT NULL DEFAULT '', branch TEXT NOT NULL DEFAULT '', commit_sha TEXT NOT NULL DEFAULT '',
    commit_message TEXT NOT NULL DEFAULT '', commit_author TEXT NOT NULL DEFAULT '',
    rollback_of TEXT NOT NULL DEFAULT '', error TEXT NOT NULL DEFAULT '',
    created_at TEXT NOT NULL, started_at TEXT, finished_at TEXT
);
CREATE INDEX deployments_service ON deployments (service_id, id);

CREATE TABLE events (
    seq INTEGER PRIMARY KEY AUTOINCREMENT, ts TEXT NOT NULL, type TEXT NOT NULL, severity TEXT NOT NULL,
    project_id TEXT NOT NULL DEFAULT '', service_id TEXT NOT NULL DEFAULT '', job_id TEXT NOT NULL DEFAULT '',
    actor TEXT NOT NULL DEFAULT '', message TEXT NOT NULL, data_json TEXT NOT NULL DEFAULT '{}'
);

-- Objects shared between servers: same id everywhere, chosen by the interface.
CREATE TABLE registries (
    id TEXT PRIMARY KEY, name TEXT NOT NULL, url TEXT NOT NULL, username TEXT NOT NULL DEFAULT '', password_enc BLOB,
    shared INTEGER NOT NULL DEFAULT 0, expires_at TEXT, status TEXT NOT NULL DEFAULT 'unknown', error TEXT NOT NULL DEFAULT '',
    checked_at TEXT, quota_json TEXT NOT NULL DEFAULT '', created_at TEXT NOT NULL, updated_at TEXT NOT NULL
);
CREATE TABLE git_accounts (
    id TEXT PRIMARY KEY, provider TEXT NOT NULL, name TEXT NOT NULL, url TEXT NOT NULL, token_enc BLOB,
    shared INTEGER NOT NULL DEFAULT 0, expires_at TEXT, status TEXT NOT NULL DEFAULT 'unknown', error TEXT NOT NULL DEFAULT '',
    checked_at TEXT, created_at TEXT NOT NULL, updated_at TEXT NOT NULL
);
CREATE TABLE backup_destinations (
    id TEXT PRIMARY KEY, name TEXT NOT NULL, endpoint TEXT NOT NULL, region TEXT NOT NULL DEFAULT '', bucket TEXT NOT NULL,
    prefix TEXT NOT NULL DEFAULT '', access_key TEXT NOT NULL, secret_key_enc BLOB NOT NULL, path_style INTEGER NOT NULL DEFAULT 0,
    shared INTEGER NOT NULL DEFAULT 0, status TEXT NOT NULL DEFAULT 'unknown', error TEXT NOT NULL DEFAULT '', checked_at TEXT,
    created_at TEXT NOT NULL, updated_at TEXT NOT NULL
);

CREATE TABLE image_pulls (
    id INTEGER PRIMARY KEY AUTOINCREMENT, ts TEXT NOT NULL, image TEXT NOT NULL, registry TEXT NOT NULL, service TEXT NOT NULL DEFAULT '',
    ok INTEGER NOT NULL, error TEXT NOT NULL DEFAULT '', duration_ms INTEGER NOT NULL
);

CREATE TABLE networks (name TEXT PRIMARY KEY, created_at TEXT NOT NULL);

CREATE TABLE backup_plans (
    id TEXT PRIMARY KEY, kind TEXT NOT NULL, -- database | volume | folder | config
    project_id TEXT NOT NULL DEFAULT '', service_id TEXT NOT NULL DEFAULT '', volume TEXT NOT NULL DEFAULT '',
    path TEXT NOT NULL DEFAULT '', scope TEXT NOT NULL DEFAULT '', -- config : all | compose
    destination_id TEXT NOT NULL REFERENCES backup_destinations(id),
    frequency TEXT NOT NULL, at_time TEXT NOT NULL, weekday INTEGER NOT NULL DEFAULT 1, month_day INTEGER NOT NULL DEFAULT 1,
    retention_days INTEGER NOT NULL, encrypt INTEGER NOT NULL DEFAULT 1, stop_service INTEGER NOT NULL DEFAULT 0,
    enabled INTEGER NOT NULL DEFAULT 1, next_run_at TEXT, created_at TEXT NOT NULL, updated_at TEXT NOT NULL
);
CREATE TABLE backup_runs (
    id TEXT PRIMARY KEY, plan_id TEXT NOT NULL DEFAULT '', job_id TEXT NOT NULL DEFAULT '', kind TEXT NOT NULL,
    project_id TEXT NOT NULL DEFAULT '', service_id TEXT NOT NULL DEFAULT '', volume TEXT NOT NULL DEFAULT '', path TEXT NOT NULL DEFAULT '',
    scope TEXT NOT NULL DEFAULT '', label TEXT NOT NULL, engine TEXT NOT NULL DEFAULT '', destination_id TEXT NOT NULL,
    trigger TEXT NOT NULL, actor TEXT NOT NULL DEFAULT '', status TEXT NOT NULL, object_key TEXT NOT NULL DEFAULT '',
    size_bytes INTEGER NOT NULL DEFAULT 0, encrypted INTEGER NOT NULL DEFAULT 0, error TEXT NOT NULL DEFAULT '',
    started_at TEXT NOT NULL, finished_at TEXT
);
CREATE INDEX backup_runs_plan ON backup_runs (plan_id, id);
CREATE TABLE backup_ignored (key TEXT PRIMARY KEY, created_at TEXT NOT NULL);
