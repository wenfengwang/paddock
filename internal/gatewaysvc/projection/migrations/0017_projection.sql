CREATE TABLE gw_agent_state (
  agent_id          text COLLATE "C" PRIMARY KEY,
  deleted           boolean     NOT NULL DEFAULT false,
  metadata          jsonb       NOT NULL,
  slept_seq         bigint      NOT NULL DEFAULT 0,
  activity_at       timestamptz NOT NULL DEFAULT '0001-01-01 00:00:00+00',
  inbox_at          timestamptz NOT NULL DEFAULT '0001-01-01 00:00:00+00',
  woke_for_inbox_at timestamptz NOT NULL DEFAULT '0001-01-01 00:00:00+00',
  lost_event        text        NOT NULL DEFAULT '',
  reboot_event      text        NOT NULL DEFAULT '',
  reboot_reason     text        NOT NULL DEFAULT ''
);
CREATE INDEX gw_agent_state_deleted ON gw_agent_state (agent_id) WHERE deleted;

CREATE TABLE gw_agent_lifecycle (
  agent_id        text COLLATE "C" PRIMARY KEY,
  delivery_paused boolean     NOT NULL DEFAULT false,
  work_at         timestamptz NOT NULL DEFAULT '0001-01-01 00:00:00+00',
  bound_reboot    text        NOT NULL DEFAULT '',
  bound_instance  text        NOT NULL DEFAULT '',
  staged_wake     bytea,
  last_wake       text        NOT NULL DEFAULT '',
  idle_sleep      integer,
  own_idle_sleep  integer,
  forking_op      text        NOT NULL DEFAULT ''
);

CREATE TABLE gw_agent_directory (
  agent_id      text COLLATE "C" PRIMARY KEY,
  live_commit   text    NOT NULL,
  good_commit   text    NOT NULL DEFAULT '',
  self_edit     boolean NOT NULL DEFAULT true,
  template_name text    NOT NULL DEFAULT ''
);

CREATE TABLE gw_agent_projects (
  agent_id   text COLLATE "C" PRIMARY KEY,
  project_id text COLLATE "C" NOT NULL
);

CREATE TABLE gw_sessions (
  session_id        text COLLATE "C" PRIMARY KEY,
  agent_id          text COLLATE "C" NOT NULL,
  project_id        text COLLATE "C",
  key               text,
  harness           text        NOT NULL,
  cwd               text,
  system_prompt     text,
  metadata          jsonb       NOT NULL,
  settings          jsonb       NOT NULL,
  last_applied      jsonb,
  deleted           boolean     NOT NULL DEFAULT false,
  created_seq       bigint      NOT NULL,
  created_at        timestamptz NOT NULL,
  last_seq          bigint      NOT NULL,
  last_activity_at  timestamptz NOT NULL,
  fold              integer     NOT NULL DEFAULT 0,
  state             bytea       NOT NULL DEFAULT ''
);
CREATE UNIQUE INDEX gw_sessions_key ON gw_sessions (agent_id, key) WHERE key IS NOT NULL AND NOT deleted;
CREATE INDEX gw_sessions_agent ON gw_sessions (agent_id, created_seq);
CREATE INDEX gw_sessions_changes ON gw_sessions (agent_id, last_seq);
CREATE INDEX gw_sessions_agent_created ON gw_sessions (agent_id, created_at DESC, session_id DESC) WHERE NOT deleted;
CREATE INDEX gw_sessions_agent_activity ON gw_sessions (agent_id, last_activity_at DESC, session_id DESC) WHERE NOT deleted;
CREATE INDEX gw_sessions_project_created ON gw_sessions (project_id, created_at DESC, session_id DESC) WHERE NOT deleted;
CREATE INDEX gw_sessions_project_activity ON gw_sessions (project_id, last_activity_at DESC, session_id DESC) WHERE NOT deleted;

CREATE TABLE gw_view_objects (
  session_id text COLLATE "C" NOT NULL,
  agent_id   text COLLATE "C" NOT NULL,
  kind       text COLLATE "C" NOT NULL,
  id         text COLLATE "C" NOT NULL,
  parent     text COLLATE "C" NOT NULL,
  start      bigint  NOT NULL,
  seq        bigint  NOT NULL,
  open       boolean NOT NULL,
  data       bytea,
  PRIMARY KEY (session_id, kind, id)
);
CREATE INDEX gw_view_objects_list ON gw_view_objects (session_id, parent, kind, start);
CREATE INDEX gw_view_objects_changed ON gw_view_objects (session_id, seq);
CREATE INDEX gw_view_objects_open ON gw_view_objects (session_id) WHERE open;
CREATE INDEX gw_view_objects_waiting ON gw_view_objects (kind, agent_id) WHERE open;
CREATE INDEX gw_view_objects_agent ON gw_view_objects (agent_id);

CREATE TABLE gw_message_ids (
  agent_id        text COLLATE "C" NOT NULL,
  message_id      text COLLATE "C" NOT NULL,
  event_id        text COLLATE "C" NOT NULL,
  session_id      text COLLATE "C" NOT NULL,
  seq             bigint  NOT NULL,
  session_created boolean NOT NULL,
  PRIMARY KEY (agent_id, message_id)
);

CREATE TABLE gw_fork_ended (
  agent_id text COLLATE "C" NOT NULL,
  op_id    text COLLATE "C" NOT NULL,
  ended_at timestamptz NOT NULL,
  PRIMARY KEY (agent_id, op_id)
);
CREATE INDEX gw_fork_ended_at ON gw_fork_ended (ended_at);
