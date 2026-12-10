-- Texts kept as records (Patrick's direction of December 9, 2026). A text on a matter is
-- filed in full as a core record file and is never deleted; texts on a conversation with
-- no matter can be deleted as spam. Every carrier record and every status event is kept,
-- keyed to its message, for as long as the message exists.

-- sent_at is when the provider took an outbound text; the outbound filing wait counts from it.
ALTER TABLE messages ADD COLUMN sent_at timestamptz;

-- One file filed on the matter: the text itself (seq 0) or a later status update (seq 1 on).
-- content is frozen when it is first built, so a retry files the same bytes.
CREATE TABLE record_files (
  id TEXT PRIMARY KEY,
  created_at timestamptz NOT NULL,
  updated_at timestamptz NOT NULL,
  message_id TEXT NOT NULL REFERENCES messages (id) ON DELETE RESTRICT,
  seq integer NOT NULL,
  kind text NOT NULL,
  matter_id TEXT NOT NULL REFERENCES core.matters (id) ON DELETE RESTRICT,
  name text NOT NULL DEFAULT '',
  content bytea,
  sha256 text NOT NULL DEFAULT '',
  state text NOT NULL DEFAULT 'queued',
  file_id TEXT REFERENCES core.files (id) ON DELETE RESTRICT,
  attempts integer NOT NULL DEFAULT 0,
  last_error text NOT NULL DEFAULT '',
  last_attempt_at timestamptz,
  filed_at timestamptz,
  UNIQUE (message_id, seq),
  UNIQUE (file_id),
  CONSTRAINT record_files_kind CHECK (kind IN ('text', 'update')),
  CONSTRAINT record_files_state CHECK (state IN ('queued', 'filed')),
  CONSTRAINT record_files_filed CHECK (state <> 'filed' OR file_id IS NOT NULL)
);
CREATE INDEX record_files_queue ON record_files (state, last_attempt_at);

-- Every delivery status a text had: the send answer and each message.status event.
-- status_at is the carrier's time as given, or the arrival time when it gave none.
CREATE TABLE status_events (
  id TEXT PRIMARY KEY,
  created_at timestamptz NOT NULL,
  message_id TEXT NOT NULL REFERENCES messages (id) ON DELETE RESTRICT,
  source text NOT NULL,
  event_id text NOT NULL DEFAULT '',
  status text NOT NULL,
  status_at text NOT NULL,
  error_code text,
  error_text text,
  cost numeric(14, 6),
  currency text,
  record_file_id TEXT REFERENCES record_files (id) ON DELETE RESTRICT,
  CONSTRAINT status_events_source CHECK (source IN ('send', 'event'))
);
CREATE INDEX status_events_message ON status_events (message_id, created_at);

-- Every carrier record exactly as the provider passed it on, less any credential header
-- or file share link, which never reach this table (redacted says what was taken out).
CREATE TABLE carrier_records (
  id TEXT PRIMARY KEY,
  created_at timestamptz NOT NULL,
  message_id TEXT NOT NULL REFERENCES messages (id) ON DELETE RESTRICT,
  status_event_id TEXT REFERENCES status_events (id) ON DELETE RESTRICT,
  kind text NOT NULL,
  source text NOT NULL,
  received_at text NOT NULL DEFAULT '',
  signature_verified boolean NOT NULL DEFAULT false,
  headers jsonb NOT NULL DEFAULT '{}',
  payload_base64 text NOT NULL DEFAULT '',
  redacted text NOT NULL DEFAULT '',
  record_file_id TEXT REFERENCES record_files (id) ON DELETE RESTRICT,
  CONSTRAINT carrier_records_kind CHECK (kind IN ('received', 'send', 'status'))
);
CREATE INDEX carrier_records_message ON carrier_records (message_id, created_at);

-- Hashes of the share links a text was sent with, so a later carrier record that repeats
-- one can have it taken out. The links themselves are never stored.
CREATE TABLE share_link_hashes (
  message_id TEXT NOT NULL REFERENCES messages (id) ON DELETE RESTRICT,
  sha256 text NOT NULL,
  PRIMARY KEY (message_id, sha256)
);

-- When each once-a-day pass of the processor last ran.
CREATE TABLE job_runs (
  name text PRIMARY KEY,
  last_run_at timestamptz NOT NULL
);
