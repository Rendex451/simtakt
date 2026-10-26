-- Схема как в data-model.md. Таблица users совпадает с v1, чтобы её можно было
-- перенести дампом.
CREATE TABLE IF NOT EXISTS users (
    username      TEXT PRIMARY KEY,
    password_hash TEXT NOT NULL,
    role          TEXT NOT NULL DEFAULT 'developer',
    env           TEXT NOT NULL DEFAULT 'dev',
    created_at    TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE TABLE gpus (
    uuid            TEXT PRIMARY KEY,
    node            TEXT NOT NULL,
    index           INT NOT NULL CHECK (index >= 0),
    name            TEXT NOT NULL,
    memory_total_mb INT NOT NULL CHECK (memory_total_mb >= 0),
    slots           INT NOT NULL CHECK (slots > 0),
    state           TEXT NOT NULL DEFAULT 'active' CHECK (state IN ('active', 'missing')),
    discovered_at   TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
-- Индекс уникален только среди активных карт: карта, пропавшая при
-- обнаружении, остаётся строкой missing, а её место может занять новая.
CREATE UNIQUE INDEX gpus_node_index_active ON gpus (node, index) WHERE state = 'active';

CREATE TABLE snapshots (
    id            TEXT PRIMARY KEY CHECK (id ~ '^[A-Za-z0-9_-]{1,64}$'),
    instance_id   TEXT NOT NULL,
    owner         TEXT NOT NULL,
    env           TEXT NOT NULL,
    isaac_version TEXT NOT NULL DEFAULT '',
    image         TEXT NOT NULL DEFAULT '',
    s3_prefix     TEXT NOT NULL,
    size_bytes    BIGINT NOT NULL DEFAULT 0,
    created_at    TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE TABLE jobs (
    id          TEXT PRIMARY KEY CHECK (id ~ '^[0-9a-f]{8}$'),
    name        TEXT NOT NULL,
    owner       TEXT NOT NULL,
    env         TEXT NOT NULL,
    image       TEXT NOT NULL,
    code_sha256 TEXT NOT NULL CHECK (code_sha256 ~ '^[0-9a-f]{64}$'),
    command     JSONB NOT NULL,
    env_vars    JSONB NOT NULL DEFAULT '{}',
    assets      JSONB NOT NULL DEFAULT '[]',
    datasets    JSONB NOT NULL DEFAULT '[]',
    resume_from TEXT,
    node        TEXT NOT NULL,
    gpu_uuid    TEXT NOT NULL,
    status      TEXT NOT NULL,
    exit_code   INT,
    oom_killed  BOOLEAN NOT NULL DEFAULT FALSE,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    started_at  TIMESTAMPTZ,
    finished_at TIMESTAMPTZ
);
CREATE INDEX jobs_owner_created ON jobs (owner, created_at DESC);

CREATE TABLE events (
    id        BIGSERIAL PRIMARY KEY,
    ts        TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    kind      TEXT NOT NULL CHECK (kind IN ('instance', 'job', 'gpu', 'snapshot')),
    object_id TEXT NOT NULL,
    type      TEXT NOT NULL,
    node      TEXT,
    gpu_uuid  TEXT,
    payload   JSONB NOT NULL DEFAULT '{}'
);
CREATE INDEX events_object ON events (kind, object_id, ts);
