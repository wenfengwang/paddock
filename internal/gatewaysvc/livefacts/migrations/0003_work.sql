ALTER TABLE gw_session_live
  ALTER COLUMN facts DROP NOT NULL,
  ALTER COLUMN checked_at DROP NOT NULL,
  ADD COLUMN work jsonb,
  ADD COLUMN as_of text COLLATE "C";
