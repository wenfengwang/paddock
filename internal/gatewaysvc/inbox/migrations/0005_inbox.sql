CREATE SEQUENCE gw_inbox_changes;

-- One row for each entry; its columns are the fields of entry, but for tokens, which requests take without the agent's lock.
CREATE TABLE gw_inbox_entries (
  agent_id      text COLLATE "C" NOT NULL,
  name          text COLLATE "C" NOT NULL,
  address       text COLLATE "C" NOT NULL UNIQUE,
  status        text             NOT NULL CHECK (status IN ('open', 'closed', 'removed')),
  file          text             NOT NULL,
  commit_id     text COLLATE "C" NOT NULL,
  kind          text             NOT NULL CHECK (kind IN ('', 'webhook', 'schedule')),
  loaded        boolean          NOT NULL,
  load_error    text             NOT NULL,
  found         jsonb,
  connected     boolean          NOT NULL,
  connect_error text             NOT NULL,
  next_run_at   timestamptz,
  removed_at    timestamptz,
  last_number   bigint           NOT NULL,
  tell_at       timestamptz,
  told_commit   text COLLATE "C" NOT NULL,
  told_since    timestamptz,
  tokens        double precision NOT NULL DEFAULT 0,
  tokens_at     timestamptz      NOT NULL DEFAULT 'epoch',
  PRIMARY KEY (agent_id, name)
);

CREATE INDEX gw_inbox_entries_removed ON gw_inbox_entries (removed_at) WHERE status = 'removed';
CREATE INDEX gw_inbox_entries_due ON gw_inbox_entries (next_run_at) WHERE status = 'open' AND next_run_at IS NOT NULL;
CREATE INDEX gw_inbox_entries_tell ON gw_inbox_entries (tell_at) WHERE tell_at IS NOT NULL;
CREATE INDEX gw_inbox_entries_unloaded ON gw_inbox_entries (agent_id) WHERE status = 'open' AND kind = '' AND load_error = '';

-- One row for each event; its columns are the fields of event, but for what is large and what the feed needs.
CREATE TABLE gw_inbox_events (
  agent_id       text COLLATE "C" NOT NULL,
  name           text COLLATE "C" NOT NULL,
  number         bigint           NOT NULL,
  kind           text             NOT NULL CHECK (kind IN ('request', 'tick')),
  question       boolean          NOT NULL,
  status         text             NOT NULL CHECK (status IN ('queued', 'running', 'done', 'failed', 'dropped')),
  reason         text             NOT NULL DEFAULT '',
  received_event text COLLATE "C",
  received_at    timestamptz      NOT NULL,
  scheduled_at   timestamptz,
  size           bigint           NOT NULL,
  run            bigint           NOT NULL DEFAULT 0,
  commit_id      text COLLATE "C",
  ended_at       timestamptz,
  ended_event    text COLLATE "C",
  result         jsonb,
  rerun_request  text,
  rerun_run      bigint,
  awaited_until  timestamptz,
  request        bytea,
  body           bytea,
  response       bytea,
  changed        bigint           NOT NULL DEFAULT nextval('gw_inbox_changes'),
  PRIMARY KEY (agent_id, name, number)
);

CREATE INDEX gw_inbox_events_waiting ON gw_inbox_events (agent_id, name, number) WHERE status IN ('queued', 'running');
CREATE INDEX gw_inbox_events_failed ON gw_inbox_events (agent_id, name, number) WHERE status = 'failed';
CREATE INDEX gw_inbox_events_questions ON gw_inbox_events (received_at) WHERE status = 'queued' AND question;
CREATE INDEX gw_inbox_events_answered ON gw_inbox_events (ended_at) WHERE response IS NOT NULL;
CREATE INDEX gw_inbox_events_expiring ON gw_inbox_events (ended_at) WHERE status = 'failed';
CREATE INDEX gw_inbox_events_changed ON gw_inbox_events (agent_id, changed) WHERE status IN ('queued', 'dropped');

CREATE TABLE gw_inbox_ids (
  agent_id   text COLLATE "C" NOT NULL,
  name       text COLLATE "C" NOT NULL,
  key        bytea            NOT NULL,
  session_id text COLLATE "C" NOT NULL,
  PRIMARY KEY (agent_id, name, key)
);
