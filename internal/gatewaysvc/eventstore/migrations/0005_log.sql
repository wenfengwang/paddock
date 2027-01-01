CREATE TABLE gw_agents (
  agent_id         text        COLLATE "C" PRIMARY KEY,
  last_seq         bigint      NOT NULL DEFAULT 0,
  last_recorded_at timestamptz NOT NULL,
  epoch            bigint      NOT NULL DEFAULT 0,
  deleted_at       timestamptz,
  pending          boolean     NOT NULL DEFAULT false,
  fork_source      text        COLLATE "C"
);

CREATE TABLE gw_events (
  agent_id   text COLLATE "C" NOT NULL,
  seq        bigint           NOT NULL,
  id         text COLLATE "C" NOT NULL UNIQUE,
  type       text             NOT NULL,
  session_id text COLLATE "C",
  place      text COLLATE "C" NOT NULL,
  event      bytea            NOT NULL,
  PRIMARY KEY (agent_id, seq)
);

CREATE INDEX gw_events_session ON gw_events (agent_id, session_id, seq);
CREATE INDEX gw_events_type    ON gw_events (agent_id, type, seq);
CREATE INDEX gw_events_place   ON gw_events (agent_id, session_id, place, seq);

CREATE SEQUENCE gw_live_pos;

CREATE UNLOGGED TABLE gw_live (
  agent_id     text COLLATE "C" NOT NULL,
  key          text             NOT NULL,
  pos          bigint           NOT NULL,
  published_at timestamptz      NOT NULL,
  type         text             NOT NULL,
  session_id   text COLLATE "C",
  thread_id    text COLLATE "C",
  turn_id      text COLLATE "C",
  event        bytea            NOT NULL,
  PRIMARY KEY (agent_id, key)
);

CREATE INDEX gw_live_published ON gw_live (agent_id, published_at);
