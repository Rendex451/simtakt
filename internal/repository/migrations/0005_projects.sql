CREATE TABLE projects (
    id TEXT PRIMARY KEY,
    name TEXT NOT NULL,
    owner TEXT NOT NULL,
    created_at TIMESTAMPTZ NOT NULL
);
CREATE TABLE project_versions (
    id TEXT PRIMARY KEY,
    project_id TEXT NOT NULL REFERENCES projects(id),
    code_sha256 TEXT NOT NULL,
    manifest JSONB NOT NULL,
    input_snapshot TEXT NOT NULL,
    inputs JSONB NOT NULL,
    created_at TIMESTAMPTZ NOT NULL,
    UNIQUE(project_id, id)
);
ALTER TABLE jobs ADD COLUMN project_id TEXT REFERENCES projects(id);
ALTER TABLE jobs ADD COLUMN project_version TEXT REFERENCES project_versions(id);
ALTER TABLE jobs ADD COLUMN input_snapshot TEXT NOT NULL DEFAULT '';
ALTER TABLE jobs ADD COLUMN image_id TEXT NOT NULL DEFAULT '';
CREATE TABLE playbacks (
    id TEXT PRIMARY KEY,
    job_id TEXT NOT NULL REFERENCES jobs(id),
    owner TEXT NOT NULL,
    status TEXT NOT NULL,
    payload JSONB NOT NULL,
    created_at TIMESTAMPTZ NOT NULL
);
CREATE INDEX project_versions_project ON project_versions(project_id, created_at DESC);
CREATE INDEX playbacks_status ON playbacks(status);

ALTER TABLE jobs ADD COLUMN secret_refs JSONB NOT NULL DEFAULT '{}';
