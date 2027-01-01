CREATE TABLE gw_receipts (
  scope       text COLLATE "C" NOT NULL,
  idem_key    text COLLATE "C" NOT NULL,
  fingerprint text             NOT NULL,
  seed        text             NOT NULL,
  status      integer,
  body        bytea,
  held_until  timestamptz,
  created_at  timestamptz      NOT NULL,
  PRIMARY KEY (scope, idem_key)
);

CREATE INDEX gw_receipts_created ON gw_receipts (created_at);
