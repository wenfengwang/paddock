CREATE TABLE gw_links (
  agent_id           text COLLATE "C" PRIMARY KEY,
  gateway_instance   text        NOT NULL,
  address            text        NOT NULL,
  epoch              bigint      NOT NULL,
  instance_id        text        NOT NULL,
  last_heard         timestamptz NOT NULL,
  disconnected_since timestamptz
);
