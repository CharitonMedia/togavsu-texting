-- Texting schema (mod_texting). Times are timestamptz; links to core records are
-- RESTRICT keys, so the core refuses to purge a record a text still files.

-- Firm numbers a linked provider can text from, shared or assigned to one user.
CREATE TABLE numbers (
  id TEXT PRIMARY KEY,
  created_at timestamptz NOT NULL,
  updated_at timestamptz NOT NULL,
  provider text NOT NULL,
  provider_number_id text NOT NULL,
  e164 text NOT NULL,
  label text NOT NULL DEFAULT '',
  provider_user_id text,
  shared boolean NOT NULL DEFAULT true,
  user_id TEXT REFERENCES core.users (id) ON DELETE RESTRICT,
  UNIQUE (provider, provider_number_id),
  CONSTRAINT numbers_assigned_has_user CHECK (shared OR user_id IS NOT NULL)
);

-- One firm number and one outside number.
CREATE TABLE conversations (
  id TEXT PRIMARY KEY,
  created_at timestamptz NOT NULL,
  updated_at timestamptz NOT NULL,
  number_id TEXT NOT NULL REFERENCES numbers (id) ON DELETE RESTRICT,
  outside_e164 text NOT NULL,
  contact_id TEXT REFERENCES core.contacts (id) ON DELETE RESTRICT,
  matter_id TEXT REFERENCES core.matters (id) ON DELETE RESTRICT,
  state text NOT NULL DEFAULT 'triage',
  linked_by text NOT NULL DEFAULT 'none',
  assigned_user_id TEXT REFERENCES core.users (id) ON DELETE RESTRICT,
  last_message_at timestamptz,
  unread_count integer NOT NULL DEFAULT 0,
  UNIQUE (number_id, outside_e164),
  CONSTRAINT conversations_state CHECK (state IN ('open', 'triage', 'done', 'not_client')),
  CONSTRAINT conversations_linked_by CHECK (linked_by IN ('none', 'matcher', 'staff', 'send')),
  CONSTRAINT conversations_unread CHECK (unread_count >= 0)
);
CREATE INDEX conversations_matter ON conversations (matter_id);
CREATE INDEX conversations_contact ON conversations (contact_id);

CREATE TABLE messages (
  id TEXT PRIMARY KEY,
  created_at timestamptz NOT NULL,
  updated_at timestamptz NOT NULL,
  conversation_id TEXT NOT NULL REFERENCES conversations (id) ON DELETE RESTRICT,
  direction text NOT NULL,
  body text NOT NULL,
  kind text NOT NULL DEFAULT 'message',
  provider text NOT NULL,
  provider_message_id text,
  status text NOT NULL,
  hold_reason text NOT NULL DEFAULT '',
  send_at timestamptz,
  error_code text,
  error_text text,
  sent_by text NOT NULL,
  sent_by_user_id TEXT REFERENCES core.users (id) ON DELETE RESTRICT,
  sent_by_module text,
  received_at text,
  cost numeric(14, 6),
  currency text,
  request_key text UNIQUE,
  timeline_state text NOT NULL DEFAULT 'pending',
  UNIQUE (provider, provider_message_id),
  CONSTRAINT messages_direction CHECK (direction IN ('in', 'out')),
  CONSTRAINT messages_kind CHECK (kind IN ('message', 'reminder', 'link_notice', 'auto_reply')),
  CONSTRAINT messages_sent_by CHECK (sent_by IN ('contact', 'user', 'module', 'reminder', 'system')),
  CONSTRAINT messages_status CHECK (status IN ('received', 'held', 'scheduled', 'sending', 'queued', 'sent', 'delivered', 'failed', 'undelivered', 'cancelled')),
  CONSTRAINT messages_timeline CHECK (timeline_state IN ('pending', 'written', 'none'))
);
CREATE INDEX messages_conversation ON messages (conversation_id, created_at);
CREATE INDEX messages_due ON messages (status, send_at);

-- Pictures and files, inbound (fetched from the provider) and outbound (matter files).
-- Staged bytes wait here for an unmatched conversation to be linked.
CREATE TABLE media (
  id TEXT PRIMARY KEY,
  created_at timestamptz NOT NULL,
  updated_at timestamptz NOT NULL,
  message_id TEXT NOT NULL REFERENCES messages (id) ON DELETE RESTRICT,
  direction text NOT NULL,
  provider_media_ref text,
  content_type text NOT NULL DEFAULT '',
  file_name text NOT NULL DEFAULT '',
  size_bytes bigint NOT NULL DEFAULT 0,
  staged bytea,
  staged_at timestamptz,
  file_id TEXT REFERENCES core.files (id) ON DELETE RESTRICT,
  state text NOT NULL,
  detail text NOT NULL DEFAULT '',
  file_trashed_at timestamptz,
  CONSTRAINT media_direction CHECK (direction IN ('in', 'out')),
  CONSTRAINT media_state CHECK (state IN ('pending', 'staged', 'filed', 'attached', 'expired', 'failed', 'released'))
);
CREATE INDEX media_message ON media (message_id);
CREATE INDEX media_file ON media (file_id);

-- Consent per phone number, with who recorded it and how.
CREATE TABLE consent (
  e164 text PRIMARY KEY,
  state text NOT NULL,
  source text NOT NULL,
  recorded_by_user_id TEXT REFERENCES core.users (id) ON DELETE RESTRICT,
  recorded_by_module text,
  how text NOT NULL DEFAULT '',
  at timestamptz NOT NULL,
  CONSTRAINT consent_state CHECK (state IN ('none', 'opted_in', 'opted_out')),
  CONSTRAINT consent_source CHECK (source IN ('staff', 'intake', 'inbound_text', 'portal', 'keyword'))
);

CREATE TABLE consent_history (
  id TEXT PRIMARY KEY,
  e164 text NOT NULL,
  state text NOT NULL,
  source text NOT NULL,
  recorded_by_user_id TEXT REFERENCES core.users (id) ON DELETE RESTRICT,
  recorded_by_module text,
  how text NOT NULL DEFAULT '',
  at timestamptz NOT NULL
);
CREATE INDEX consent_history_e164 ON consent_history (e164, at);

-- Reminder and notice schedule. record_id is the core event, invoice or plan id.
CREATE TABLE reminder_schedule (
  id TEXT PRIMARY KEY,
  created_at timestamptz NOT NULL,
  updated_at timestamptz NOT NULL,
  kind text NOT NULL,
  record_id text NOT NULL,
  offset_key text NOT NULL,
  matter_id TEXT REFERENCES core.matters (id) ON DELETE RESTRICT,
  contact_id TEXT REFERENCES core.contacts (id) ON DELETE RESTRICT,
  due_at timestamptz NOT NULL,
  state text NOT NULL,
  message_id TEXT REFERENCES messages (id) ON DELETE RESTRICT,
  detail text NOT NULL DEFAULT '',
  UNIQUE (kind, record_id, offset_key),
  CONSTRAINT reminder_kind CHECK (kind IN ('event', 'invoice', 'invoice_sent', 'plan_offered', 'plan_failed')),
  CONSTRAINT reminder_state CHECK (state IN ('scheduled', 'sent', 'cancelled', 'skipped', 'failed'))
);
CREATE INDEX reminder_due ON reminder_schedule (state, due_at);

CREATE TABLE snippets (
  id TEXT PRIMARY KEY,
  created_at timestamptz NOT NULL,
  updated_at timestamptz NOT NULL,
  title text NOT NULL,
  body text NOT NULL,
  created_by TEXT REFERENCES core.users (id) ON DELETE RESTRICT
);

-- Every signed delivery, stored before the processor works it.
CREATE TABLE inbox (
  id TEXT PRIMARY KEY,
  received_at timestamptz NOT NULL,
  event_id text NOT NULL UNIQUE,
  sender text NOT NULL,
  contract text NOT NULL DEFAULT '',
  action text NOT NULL,
  record_type text NOT NULL DEFAULT '',
  record_id text NOT NULL DEFAULT '',
  payload jsonb NOT NULL,
  state text NOT NULL DEFAULT 'pending',
  attempts integer NOT NULL DEFAULT 0,
  processed_at timestamptz,
  detail text NOT NULL DEFAULT '',
  CONSTRAINT inbox_state CHECK (state IN ('pending', 'done', 'failed'))
);
CREATE INDEX inbox_pending ON inbox (state, received_at);

-- Event ids are deduplicated permanently, even after the inbox row is gone.
CREATE TABLE seen_events (
  event_id text PRIMARY KEY,
  at timestamptz NOT NULL
);

-- sms.send.v1 answers by caller and request_id, so a repeat repeats no side effect.
CREATE TABLE contract_requests (
  sender text NOT NULL,
  request_id text NOT NULL,
  created_at timestamptz NOT NULL,
  response jsonb NOT NULL,
  PRIMARY KEY (sender, request_id)
);

CREATE TABLE monthly_usage (
  month date NOT NULL,
  provider text NOT NULL,
  messages_out integer NOT NULL DEFAULT 0,
  messages_in integer NOT NULL DEFAULT 0,
  cost numeric(14, 6),
  currency text NOT NULL DEFAULT '',
  updated_at timestamptz NOT NULL,
  PRIMARY KEY (month, provider)
);
