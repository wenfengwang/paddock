CREATE TABLE gw_agent_harness (
  agent_id   text COLLATE "C" NOT NULL,
  harness    text COLLATE "C" NOT NULL,
  facts      jsonb       NOT NULL,
  checked_at timestamptz NOT NULL,
  epoch      bigint      NOT NULL DEFAULT 0,
  PRIMARY KEY (agent_id, harness)
);
