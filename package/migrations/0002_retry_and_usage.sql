-- Review fixes. An inbound text keeps its follow-up work (carrier keyword reply, pictures,
-- timeline, notice) pending until it all succeeds, so a retry finishes it. A conversation
-- remembers whether the matcher has run and which matters it was refused. The month's
-- usage is kept per provider and currency, so different currencies are never summed.
ALTER TABLE messages ADD COLUMN inbound_work text NOT NULL DEFAULT 'done';
ALTER TABLE messages ADD COLUMN reply_owed text NOT NULL DEFAULT '';
ALTER TABLE messages ADD CONSTRAINT messages_inbound_work CHECK (inbound_work IN ('pending', 'done'));
ALTER TABLE messages ADD CONSTRAINT messages_reply_owed CHECK (reply_owed IN ('', 'stop', 'start', 'help'));

ALTER TABLE conversations ADD COLUMN matcher_done boolean NOT NULL DEFAULT true;
ALTER TABLE conversations ADD COLUMN hidden_matter_ids text[] NOT NULL DEFAULT '{}';

ALTER TABLE monthly_usage DROP CONSTRAINT monthly_usage_pkey;
ALTER TABLE monthly_usage ADD CONSTRAINT monthly_usage_pkey PRIMARY KEY (month, provider, currency);
