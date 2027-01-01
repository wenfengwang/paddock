CREATE TABLE gw_session_live (
  session_id text COLLATE "C" PRIMARY KEY,
  agent_id   text COLLATE "C" NOT NULL,
  facts      jsonb       NOT NULL,
  checked_at timestamptz NOT NULL,
  epoch      bigint      NOT NULL DEFAULT 0
);

CREATE INDEX gw_session_live_agent ON gw_session_live (agent_id);
