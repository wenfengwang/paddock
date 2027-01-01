CREATE TABLE runtime_sandboxes (
  agent_id text COLLATE "C" PRIMARY KEY,
  record   jsonb NOT NULL DEFAULT '{}',
  due_at   timestamptz
);

CREATE INDEX runtime_sandboxes_due ON runtime_sandboxes (due_at);

CREATE UNIQUE INDEX runtime_sandboxes_sandbox ON runtime_sandboxes ((record ->> 'sandboxId'));

CREATE TABLE runtime_usage_runs (
  agent_id   text COLLATE "C" NOT NULL,
  started_at timestamptz      NOT NULL,
  ended_at   timestamptz      NOT NULL,
  provider   text             NOT NULL,
  vcpus      double precision,
  memory_gib double precision,
  scope      text             NOT NULL CHECK (scope IN ('deployment', 'project')),
  PRIMARY KEY (agent_id, started_at)
);
