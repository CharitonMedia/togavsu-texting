-- Texts kept as records (Patrick's direction of December 9, 2026). A text on a matter is
-- filed in full as a core record file and is never deleted; texts on a conversation with
-- no matter can be deleted as spam. Every carrier record and every status event is kept,
-- keyed to its message, for as long as the message exists.

-- sent_at is when the provider took an outbound text; the outbound filing wait counts from it.
ALTER TABLE messages ADD COLUMN sent_at timestamptz;

-- A sent text whose send may have reached the provider though no answer came back is
-- stored failed with error_code 'no_answer' and no provider message id (no answer, or the
-- call failed with a 5xx after it was sent). It is never sent again on its own and is
-- filed after the wait with a note that it may have been sent. A send refused as
-- 'unavailable' or 'share_link_unavailable' sent nothing. This index finds the texts whose
-- answer was lost, for the filing pass and for the statuses kept in case they are theirs.
CREATE INDEX messages_answer_lost ON messages (provider, created_at)
  WHERE direction = 'out' AND status = 'failed' AND error_code = 'no_answer';

-- A mark for each share link Texting sent with a text (its first bytes, length and
-- SHA-256, never the link), so a later message.status whose carrier record still holds
-- one is stored as null, as the send answer is.
ALTER TABLE messages ADD COLUMN share_link_marks jsonb NOT NULL DEFAULT '[]';

-- The firm number a text went from or to, as it was when the text was written: its E.164
-- and its label, copied from numbers. The record file names this copy, so a later change
-- to the number (the provider's list, or an admin renaming it) never changes what a text's
-- record says. A migration can't hold an UPDATE, so rows written before this column was
-- added are filled from numbers when Texting adds its database guards (guards.go); the
-- guards then keep both columns as set once the conversation is on a matter.
ALTER TABLE messages ADD COLUMN firm_e164 text;
ALTER TABLE messages ADD COLUMN firm_label text;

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
  -- last_code is the kind of the last failure: 'refused' when the core refused Texting's
  -- own token (a walled matter), so the frequent retry leaves it for a viewer.
  last_code text NOT NULL DEFAULT '',
  -- maybe_filed is true while a try to file it may have reached the core without its
  -- answer coming back; only then does the next try look for that earlier copy.
  maybe_filed boolean NOT NULL DEFAULT false,
  -- scanned_files lists the core files the search for an earlier copy has already read
  -- and found to hold other bytes. A record file never takes a new version, so each is
  -- read once, and a search too long for one try goes on where it stopped.
  scanned_files jsonb NOT NULL DEFAULT '[]',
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
  -- carrier_note is 'withheld' when Texting stored null for the carrier record because it
  -- held a share link Texting had sent; the filed record says so.
  carrier_note text NOT NULL DEFAULT '',
  CONSTRAINT status_events_source CHECK (source IN ('send', 'event'))
);
CREATE INDEX status_events_message ON status_events (message_id, created_at);
-- A message.status delivery worked twice (its inbox row replayed after a later step
-- failed) adds its status once.
-- Statuses not yet in a record file, for the pass that files those left on a filed text.
CREATE INDEX status_events_unfiled ON status_events (message_id) WHERE record_file_id IS NULL;
CREATE UNIQUE INDEX status_events_event ON status_events (message_id, event_id) WHERE source = 'event' AND event_id <> '';

-- A message.status for a provider message id Texting doesn't hold yet: it came before the
-- provider's answer to the send was stored (a webhook during the send, or a lost answer
-- that a retry recovers). It is kept as delivered and added to the text's status history
-- when the send answer stores that id.
CREATE TABLE early_statuses (
  id TEXT PRIMARY KEY,
  created_at timestamptz NOT NULL,
  provider text NOT NULL,
  provider_message_id text NOT NULL,
  event_id text NOT NULL DEFAULT '',
  payload text NOT NULL
);
CREATE INDEX early_statuses_message ON early_statuses (provider, provider_message_id, created_at);
CREATE UNIQUE INDEX early_statuses_event ON early_statuses (provider, event_id) WHERE event_id <> '';

-- Every carrier record as the provider passed it on (sms.provider.v1 Carrier
-- records): the JSON value unchanged, with its payload_sha256 and redacted list. The
-- provider has already replaced every share link and carrier media address with
-- [removed] before the record was made. A null carrier_record stores no row.
CREATE TABLE carrier_records (
  id TEXT PRIMARY KEY,
  created_at timestamptz NOT NULL,
  message_id TEXT NOT NULL REFERENCES messages (id) ON DELETE RESTRICT,
  status_event_id TEXT REFERENCES status_events (id) ON DELETE RESTRICT,
  kind text NOT NULL,
  record text NOT NULL,
  record_file_id TEXT REFERENCES record_files (id) ON DELETE RESTRICT,
  CONSTRAINT carrier_records_kind CHECK (kind IN ('received', 'send', 'status'))
);
CREATE INDEX carrier_records_message ON carrier_records (message_id, created_at);
CREATE INDEX carrier_records_unfiled ON carrier_records (message_id) WHERE record_file_id IS NULL;

-- Tries to file a picture as a record; after the first, a try first looks for a copy an
-- earlier try may have filed before its answer was lost.
ALTER TABLE media ADD COLUMN file_attempts integer NOT NULL DEFAULT 0;
-- As record_files.maybe_filed: a try may have reached the core without its answer.
ALTER TABLE media ADD COLUMN maybe_filed boolean NOT NULL DEFAULT false;
-- As record_files.scanned_files.
ALTER TABLE media ADD COLUMN scanned_files jsonb NOT NULL DEFAULT '[]';

-- Whether Texting still owes the provider its media_filed word for a picture: 'owed' once
-- the bytes are saved in Texting, 'done' once the provider answered ok (or offers no
-- media_filed), '' when nothing was saved. The processor repeats owed ones each pass.
ALTER TABLE media ADD COLUMN provider_confirm text NOT NULL DEFAULT '';
CREATE INDEX media_provider_confirm ON media (provider_confirm) WHERE provider_confirm = 'owed';

-- A conversation deleted as spam by hand, so a repeat of the same delete request (same
-- request_key, same person) is answered as done. Anyone else gets not found.
CREATE TABLE deleted_conversations (
  id TEXT PRIMARY KEY,
  deleted_at timestamptz NOT NULL,
  user_id text NOT NULL DEFAULT '',
  request_key text NOT NULL
);

-- One text deleted as spam by hand with a request key, so the same person's repeat of
-- that request is answered as done. Anyone else, and any other id, gets not found.
CREATE TABLE deleted_messages (
  id TEXT PRIMARY KEY,
  conversation_id text NOT NULL,
  deleted_at timestamptz NOT NULL,
  user_id text NOT NULL DEFAULT '',
  request_key text NOT NULL
);

-- When each once-a-day pass of the processor last ran, kept by the firm's calendar day.
CREATE TABLE job_runs (
  name text PRIMARY KEY,
  last_run_at timestamptz NOT NULL
);

-- A note on a conversation's thread that texts to this client now go from another firm
-- number (sms.provider.v1 Setup): the provider that owns this conversation's firm number
-- was no longer linked when someone replied, so the reply went through the provider the
-- provider setting picks, in the conversation between that provider's number and the same
-- outside number, on the same contact and matter. One note per pair of conversations.
CREATE TABLE conversation_moves (
  id TEXT PRIMARY KEY,
  created_at timestamptz NOT NULL,
  conversation_id TEXT NOT NULL REFERENCES conversations (id) ON DELETE CASCADE,
  to_conversation_id TEXT NOT NULL REFERENCES conversations (id) ON DELETE CASCADE,
  firm_e164 text NOT NULL,
  firm_label text NOT NULL DEFAULT '',
  UNIQUE (conversation_id, to_conversation_id)
);
CREATE INDEX conversation_moves_to ON conversation_moves (to_conversation_id);
