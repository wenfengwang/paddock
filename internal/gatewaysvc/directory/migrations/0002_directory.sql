CREATE TABLE gw_agent_commits (
  agent_id         text COLLATE "C" NOT NULL,
  number           bigint      NOT NULL,
  commit_id        text COLLATE "C" NOT NULL,
  previous         text COLLATE "C" NOT NULL,
  message          text        NOT NULL,
  author           text        NOT NULL CHECK (author IN ('agent', 'developer', 'paddock')),
  session_id       text COLLATE "C" NOT NULL,
  files            text[]      NOT NULL,
  status           text        NOT NULL CHECK (status IN ('live', 'replaced', 'rolled_back')),
  proved           boolean     NOT NULL,
  accepted_at      timestamptz NOT NULL,
  template_version bigint      NOT NULL,
  definition       jsonb       NOT NULL,
  digests          jsonb       NOT NULL,
  answer           jsonb       NOT NULL,
  PRIMARY KEY (agent_id, number),
  UNIQUE (agent_id, commit_id)
);

CREATE TABLE gw_agent_skills (
  agent_id text COLLATE "C" NOT NULL,
  digest   text  NOT NULL,
  files    jsonb NOT NULL,
  PRIMARY KEY (agent_id, digest)
);

CREATE TABLE gw_agent_packs (
  agent_id  text COLLATE "C" NOT NULL,
  number    bigint NOT NULL,
  checksum  text   NOT NULL,
  templates jsonb,
  size      bigint NOT NULL,
  data      bytea  NOT NULL,
  PRIMARY KEY (agent_id, number)
);

ALTER TABLE gw_agent_packs ALTER COLUMN data SET STORAGE EXTERNAL;
