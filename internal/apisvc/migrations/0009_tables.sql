-- SPDX-License-Identifier: AGPL-3.0-only

CREATE TABLE api_projects (
  id         VARCHAR(32) COLLATE "C" PRIMARY KEY,
  name       VARCHAR(200)   NOT NULL,
  created_at TIMESTAMPTZ(3) NOT NULL,
  updated_at TIMESTAMPTZ(3) NOT NULL DEFAULT now()
);
CREATE INDEX api_projects_by_created ON api_projects (created_at DESC, id DESC);

CREATE TABLE api_template_versions (
  project_id  VARCHAR(32) COLLATE "C" NOT NULL REFERENCES api_projects (id),
  name        VARCHAR(64)    NOT NULL,
  version     INT            NOT NULL,
  harness     VARCHAR(16)    NOT NULL,
  model       VARCHAR(128)   NOT NULL,
  small_model TEXT,
  description TEXT,
  message     TEXT,
  digest      CHAR(71)       NOT NULL,
  document    JSONB          NOT NULL,
  bundle      BYTEA          NOT NULL,
  created_at  TIMESTAMPTZ(3) NOT NULL,
  PRIMARY KEY (project_id, name, version)
);

CREATE TABLE api_template_numbers (
  project_id   VARCHAR(32) COLLATE "C" NOT NULL REFERENCES api_projects (id),
  name         VARCHAR(64) NOT NULL,
  last_version INT         NOT NULL,
  PRIMARY KEY (project_id, name)
);

CREATE TABLE api_agent_registry (
  id               VARCHAR(32) COLLATE "C" PRIMARY KEY,
  project_id       VARCHAR(32) COLLATE "C" NOT NULL,
  template_name    VARCHAR(64),
  sandbox_provider VARCHAR(32) COLLATE "C" NOT NULL,
  created_event    VARCHAR(32) COLLATE "C" NOT NULL,
  state            TEXT           NOT NULL CHECK (state IN ('creating', 'active', 'deleting', 'deleted')),
  created_at       TIMESTAMPTZ(3) NOT NULL,
  deleted_at       TIMESTAMPTZ(3),
  wanted           BYTEA,
  due_at           TIMESTAMPTZ(3)
);
CREATE INDEX api_agent_registry_by_project ON api_agent_registry (project_id, created_at DESC, id DESC) WHERE state = 'active';
CREATE INDEX api_agent_registry_due ON api_agent_registry (due_at) WHERE due_at IS NOT NULL;

CREATE TABLE api_things (
  project_id VARCHAR(32) COLLATE "C" NOT NULL REFERENCES api_projects (id),
  kind       TEXT COLLATE "C" NOT NULL,
  agent_id   TEXT COLLATE "C" NOT NULL DEFAULT '',
  id         TEXT COLLATE "C" NOT NULL,
  doc        JSONB            NOT NULL,
  sealed     BYTEA,
  PRIMARY KEY (project_id, kind, agent_id, id)
);
CREATE INDEX api_things_by_id ON api_things (kind, id);
CREATE UNIQUE INDEX api_things_by_name ON api_things (project_id, kind, agent_id, (doc->>'name'));

CREATE TABLE api_receipts (
  scope       TEXT COLLATE "C" NOT NULL,
  idem_key    TEXT COLLATE "C" NOT NULL,
  fingerprint TEXT             NOT NULL,
  seed        TEXT             NOT NULL,
  status      INTEGER,
  body        BYTEA,
  held_until  TIMESTAMPTZ,
  created_at  TIMESTAMPTZ      NOT NULL,
  PRIMARY KEY (scope, idem_key)
);
CREATE INDEX api_receipts_by_created ON api_receipts (created_at);

CREATE TABLE api_usage (
  project_id         TEXT COLLATE "C" NOT NULL,
  minute             TIMESTAMPTZ      NOT NULL,
  agent_id           TEXT COLLATE "C" NOT NULL,
  session_id         TEXT COLLATE "C" NOT NULL,
  scope              TEXT COLLATE "C" NOT NULL CHECK (scope IN ('deployment', 'project')),
  provider           TEXT COLLATE "C" NOT NULL,
  model              TEXT COLLATE "C" NOT NULL,
  mode               TEXT COLLATE "C" NOT NULL,
  served_speed       TEXT COLLATE "C" NOT NULL CHECK (served_speed IN ('', 'standard', 'fast')),
  report_kind        TEXT COLLATE "C" NOT NULL CHECK (report_kind IN ('', 'final', 'partial', 'missing')),
  outcome            TEXT COLLATE "C" NOT NULL CHECK (outcome IN ('', 'success', 'failure')),
  input_tokens       BIGINT           NOT NULL,
  output_tokens      BIGINT           NOT NULL,
  cache_read_tokens  BIGINT           NOT NULL,
  cache_write_tokens BIGINT           NOT NULL,
  requests           BIGINT           NOT NULL,
  errors             BIGINT           NOT NULL,
  duration_ms        BIGINT           NOT NULL,
  seconds            DOUBLE PRECISION NOT NULL,
  vcpu_seconds       DOUBLE PRECISION NOT NULL,
  gib_seconds        DOUBLE PRECISION NOT NULL,
  PRIMARY KEY (project_id, minute, agent_id, session_id, scope, provider, model, mode, served_speed, report_kind, outcome)
);
CREATE INDEX api_usage_by_agent ON api_usage (agent_id, minute);

CREATE TABLE api_usage_records (
  id         TEXT COLLATE "C" PRIMARY KEY,
  at         TIMESTAMPTZ      NOT NULL,
  project_id TEXT COLLATE "C" NOT NULL,
  doc        JSONB            NOT NULL
);
CREATE INDEX api_usage_records_by_at ON api_usage_records (at);
CREATE INDEX api_usage_records_by_project ON api_usage_records (project_id);
