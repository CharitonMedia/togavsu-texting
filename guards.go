package texting

import (
	"context"
	"errors"
	"strings"
)

// The database itself refuses to lose a text on a matter, as a second line behind the
// checks in Texting's code (Patrick's direction of December 9, 2026). The core's
// migration check allows only tables, indexes and views in a migration, so Texting adds
// these guards through its own database login, which owns its schema, each time it
// starts. They refuse:
//   - taking a conversation that is on a matter off it (matter_id to null), and
//     deleting it. Moving it from one matter to another is allowed, because a core
//     matter merge moves the merged matter's rows to the surviving matter (as the
//     module's own role), and the texts go with it, still never deleted. A record
//     file's matter moves with the merge for the same reason.
//   - deleting a text, a picture, a status, a carrier record or a record file whose
//     conversation is on a matter (a record file row always is);
//   - changing a text's words or moving it to another conversation, and, once its
//     conversation is on a matter, its direction, provider, times or who sent it
//     (provider_message_id, sent_at and the copy of the firm number, firm_e164 and
//     firm_label, may only be set where they were empty);
//   - changing the firm number or the outside number of a conversation on a matter;
//   - changing a carrier record's bytes or the status it came with, a status as received
//     (with when it arrived, where from and its event id), or a record file's frozen
//     content or its core file once set; a status's or carrier record's record file may
//     only be set where it was empty, and a record file only goes from queued to filed;
//   - letting go of a picture on a matter (expiring, releasing or emptying it before it
//     is filed, or changing the core file it was filed as), or changing its bytes, type,
//     name, size or text once saved; the only changes to its state are pending to staged,
//     pending to failed and staged to filed, and the only change to its bytes is the one
//     Texting makes when it files the picture (staged to filed, with the core file set);
//   - emptying any of these tables while a conversation is on a matter.
//
// Deleting spam on a conversation with no matter, by hand or by the sweep, is untouched.
// Every statement uses CREATE OR REPLACE, so a process that starts on an existing install
// replaces the older guard functions with these.

// guardSQL is run in one transaction. {schema} is the module's schema, quoted.
var guardSQL = []string{
	`CREATE OR REPLACE FUNCTION texting_guard_conversation() RETURNS trigger LANGUAGE plpgsql SET search_path = {schema} AS $$
BEGIN
  IF OLD.matter_id IS NULL THEN
    IF TG_OP = 'DELETE' THEN RETURN OLD; END IF;
    RETURN NEW;
  END IF;
  IF TG_OP = 'DELETE' THEN
    RAISE EXCEPTION 'texting: this conversation is on a matter, so its texts are kept as records and it can''t be deleted' USING ERRCODE = 'restrict_violation';
  END IF;
  IF NEW.matter_id IS NULL THEN
    RAISE EXCEPTION 'texting: this conversation is on a matter, so its texts are kept as records and it can''t be taken off it' USING ERRCODE = 'restrict_violation';
  END IF;
  IF NEW.outside_e164 IS DISTINCT FROM OLD.outside_e164 OR NEW.number_id IS DISTINCT FROM OLD.number_id THEN
    RAISE EXCEPTION 'texting: this conversation is on a matter, so the numbers its texts went between never change' USING ERRCODE = 'restrict_violation';
  END IF;
  RETURN NEW;
END $$`,
	`CREATE OR REPLACE FUNCTION texting_guard_message() RETURNS trigger LANGUAGE plpgsql SET search_path = {schema} AS $$
BEGIN
  IF TG_OP = 'DELETE' THEN
    IF EXISTS (SELECT 1 FROM conversations c WHERE c.id = OLD.conversation_id AND c.matter_id IS NOT NULL) THEN
      RAISE EXCEPTION 'texting: this text is on a matter, so it is kept as a record and can''t be deleted' USING ERRCODE = 'restrict_violation';
    END IF;
    RETURN OLD;
  END IF;
  IF NEW.body IS DISTINCT FROM OLD.body THEN
    RAISE EXCEPTION 'texting: a text''s words never change' USING ERRCODE = 'restrict_violation';
  END IF;
  IF NEW.conversation_id IS DISTINCT FROM OLD.conversation_id THEN
    RAISE EXCEPTION 'texting: a text never moves to another conversation' USING ERRCODE = 'restrict_violation';
  END IF;
  IF (NEW.direction IS DISTINCT FROM OLD.direction OR NEW.provider IS DISTINCT FROM OLD.provider
      OR NEW.created_at IS DISTINCT FROM OLD.created_at OR NEW.received_at IS DISTINCT FROM OLD.received_at
      OR NEW.sent_by IS DISTINCT FROM OLD.sent_by OR NEW.sent_by_user_id IS DISTINCT FROM OLD.sent_by_user_id
      OR NEW.sent_by_module IS DISTINCT FROM OLD.sent_by_module
      OR (NEW.provider_message_id IS DISTINCT FROM OLD.provider_message_id AND COALESCE(OLD.provider_message_id, '') <> '')
      OR (NEW.sent_at IS DISTINCT FROM OLD.sent_at AND OLD.sent_at IS NOT NULL)
      OR (NEW.firm_e164 IS DISTINCT FROM OLD.firm_e164 AND OLD.firm_e164 IS NOT NULL)
      OR (NEW.firm_label IS DISTINCT FROM OLD.firm_label AND OLD.firm_label IS NOT NULL))
    AND EXISTS (SELECT 1 FROM conversations c WHERE c.id = OLD.conversation_id AND c.matter_id IS NOT NULL) THEN
    RAISE EXCEPTION 'texting: this text is on a matter, so who sent it, when, from which firm number, and how it went never change' USING ERRCODE = 'restrict_violation';
  END IF;
  RETURN NEW;
END $$`,
	`CREATE OR REPLACE FUNCTION texting_guard_part() RETURNS trigger LANGUAGE plpgsql SET search_path = {schema} AS $$
BEGIN
  IF TG_TABLE_NAME = 'record_files' OR EXISTS (SELECT 1 FROM messages m JOIN conversations c ON c.id = m.conversation_id
      WHERE m.id = OLD.message_id AND c.matter_id IS NOT NULL) THEN
    RAISE EXCEPTION 'texting: this belongs to a text on a matter, which is kept as a record, so it can''t be deleted' USING ERRCODE = 'restrict_violation';
  END IF;
  RETURN OLD;
END $$`,
	`CREATE OR REPLACE FUNCTION texting_guard_frozen() RETURNS trigger LANGUAGE plpgsql SET search_path = {schema} AS $$
BEGIN
  IF TG_TABLE_NAME = 'carrier_records' THEN
    IF NEW.record IS DISTINCT FROM OLD.record OR NEW.message_id IS DISTINCT FROM OLD.message_id OR NEW.kind IS DISTINCT FROM OLD.kind
      OR NEW.status_event_id IS DISTINCT FROM OLD.status_event_id
      OR (OLD.record_file_id IS NOT NULL AND NEW.record_file_id IS DISTINCT FROM OLD.record_file_id) THEN
      RAISE EXCEPTION 'texting: a carrier record is kept as the provider passed it on and never changes' USING ERRCODE = 'restrict_violation';
    END IF;
  ELSIF TG_TABLE_NAME = 'status_events' THEN
    IF NEW.message_id IS DISTINCT FROM OLD.message_id OR NEW.status IS DISTINCT FROM OLD.status OR NEW.status_at IS DISTINCT FROM OLD.status_at
      OR NEW.error_code IS DISTINCT FROM OLD.error_code OR NEW.error_text IS DISTINCT FROM OLD.error_text
      OR NEW.cost IS DISTINCT FROM OLD.cost OR NEW.currency IS DISTINCT FROM OLD.currency
      OR NEW.created_at IS DISTINCT FROM OLD.created_at OR NEW.source IS DISTINCT FROM OLD.source OR NEW.event_id IS DISTINCT FROM OLD.event_id
      OR (OLD.record_file_id IS NOT NULL AND NEW.record_file_id IS DISTINCT FROM OLD.record_file_id) THEN
      RAISE EXCEPTION 'texting: a delivery status is kept as received and never changes' USING ERRCODE = 'restrict_violation';
    END IF;
  ELSIF TG_TABLE_NAME = 'media' THEN
    IF ((NEW.state IS DISTINCT FROM OLD.state
         AND NOT ((OLD.state = 'pending' AND NEW.state IN ('staged', 'failed')) OR (OLD.state = 'staged' AND NEW.state = 'filed')))
        OR (OLD.staged IS NOT NULL AND NEW.staged IS NULL AND (NEW.state <> 'filed' OR OLD.state <> 'staged' OR NEW.file_id IS NULL))
        OR (OLD.staged IS NOT NULL AND NEW.staged IS NOT NULL AND NEW.staged IS DISTINCT FROM OLD.staged)
        OR (OLD.staged IS NULL AND NEW.staged IS NOT NULL AND OLD.state <> 'pending')
        OR (OLD.state <> 'pending' AND (NEW.content_type IS DISTINCT FROM OLD.content_type OR NEW.file_name IS DISTINCT FROM OLD.file_name
            OR NEW.size_bytes IS DISTINCT FROM OLD.size_bytes))
        OR NEW.message_id IS DISTINCT FROM OLD.message_id
        OR (OLD.file_id IS NOT NULL AND NEW.file_id IS DISTINCT FROM OLD.file_id))
      AND EXISTS (SELECT 1 FROM messages m JOIN conversations c ON c.id = m.conversation_id WHERE m.id = OLD.message_id AND c.matter_id IS NOT NULL) THEN
      RAISE EXCEPTION 'texting: a picture on a matter is kept until it is filed and never let go' USING ERRCODE = 'restrict_violation';
    END IF;
  ELSIF TG_TABLE_NAME = 'record_files' THEN
    IF NEW.message_id IS DISTINCT FROM OLD.message_id OR NEW.matter_id IS NULL
      OR (OLD.content IS NOT NULL AND (NEW.content IS DISTINCT FROM OLD.content OR NEW.name IS DISTINCT FROM OLD.name OR NEW.sha256 IS DISTINCT FROM OLD.sha256))
      OR (OLD.file_id IS NOT NULL AND NEW.file_id IS DISTINCT FROM OLD.file_id)
      OR (NEW.state IS DISTINCT FROM OLD.state AND NOT (OLD.state = 'queued' AND NEW.state = 'filed')) THEN
      RAISE EXCEPTION 'texting: a text''s record file is frozen once built and never changes' USING ERRCODE = 'restrict_violation';
    END IF;
  END IF;
  RETURN NEW;
END $$`,
	`CREATE OR REPLACE FUNCTION texting_guard_truncate() RETURNS trigger LANGUAGE plpgsql SET search_path = {schema} AS $$
BEGIN
  IF EXISTS (SELECT 1 FROM conversations WHERE matter_id IS NOT NULL) THEN
    RAISE EXCEPTION 'texting: texts on a matter are kept as records, so this table can''t be emptied' USING ERRCODE = 'restrict_violation';
  END IF;
  RETURN NULL;
END $$`,
	`CREATE OR REPLACE TRIGGER texting_guard BEFORE UPDATE OR DELETE ON conversations FOR EACH ROW EXECUTE FUNCTION texting_guard_conversation()`,
	`CREATE OR REPLACE TRIGGER texting_guard BEFORE UPDATE OR DELETE ON messages FOR EACH ROW EXECUTE FUNCTION texting_guard_message()`,
	`CREATE OR REPLACE TRIGGER texting_guard BEFORE DELETE ON media FOR EACH ROW EXECUTE FUNCTION texting_guard_part()`,
	`CREATE OR REPLACE TRIGGER texting_guard BEFORE DELETE ON status_events FOR EACH ROW EXECUTE FUNCTION texting_guard_part()`,
	`CREATE OR REPLACE TRIGGER texting_guard BEFORE DELETE ON carrier_records FOR EACH ROW EXECUTE FUNCTION texting_guard_part()`,
	`CREATE OR REPLACE TRIGGER texting_guard BEFORE DELETE ON record_files FOR EACH ROW EXECUTE FUNCTION texting_guard_part()`,
	`CREATE OR REPLACE TRIGGER texting_guard_frozen BEFORE UPDATE ON carrier_records FOR EACH ROW EXECUTE FUNCTION texting_guard_frozen()`,
	`CREATE OR REPLACE TRIGGER texting_guard_frozen BEFORE UPDATE ON status_events FOR EACH ROW EXECUTE FUNCTION texting_guard_frozen()`,
	`CREATE OR REPLACE TRIGGER texting_guard_frozen BEFORE UPDATE ON record_files FOR EACH ROW EXECUTE FUNCTION texting_guard_frozen()`,
	`CREATE OR REPLACE TRIGGER texting_guard_frozen BEFORE UPDATE ON media FOR EACH ROW EXECUTE FUNCTION texting_guard_frozen()`,
}

// guardedTables can't be emptied with TRUNCATE while a conversation is on a matter.
var guardedTables = []string{"conversations", "messages", "media", "status_events", "carrier_records", "record_files"}

// ensureGuards adds the guards once per process. Two processes starting together take
// turns, and a failure is tried again on the next pass of the processor.
func (s *Server) ensureGuards(ctx context.Context) error {
	s.guardMu.Lock()
	defer s.guardMu.Unlock()
	if s.guarded {
		return nil
	}
	tx, err := s.c.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtext('texting.guards'))`); err != nil {
		return err
	}
	var schema string
	if err := tx.QueryRowContext(ctx, `SELECT current_schema()`).Scan(&schema); err != nil {
		return err
	}
	if schema == "" {
		return errors.New("texting: no current schema for the record guards")
	}
	quoted := `"` + strings.ReplaceAll(schema, `"`, `""`) + `"`
	// Texts written before messages kept a copy of their firm number get it from numbers
	// here, since a migration can't hold an UPDATE. The guards allow filling it where empty.
	if _, err := tx.ExecContext(ctx, `UPDATE messages m SET firm_e164=COALESCE(m.firm_e164,n.e164),firm_label=COALESCE(m.firm_label,n.label) FROM conversations c JOIN numbers n ON n.id=c.number_id
		WHERE c.id=m.conversation_id AND (m.firm_e164 IS NULL OR m.firm_label IS NULL)`); err != nil {
		return err
	}
	stmts := append([]string{}, guardSQL...)
	for _, t := range guardedTables {
		stmts = append(stmts, `CREATE OR REPLACE TRIGGER texting_guard_truncate BEFORE TRUNCATE ON `+t+` FOR EACH STATEMENT EXECUTE FUNCTION texting_guard_truncate()`)
	}
	for _, q := range stmts {
		if _, err := tx.ExecContext(ctx, strings.ReplaceAll(q, "{schema}", quoted)); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.guarded = true
	return nil
}
