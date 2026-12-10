package texting

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/CharitonMedia/togavsu-texting/internal/ids"
	"github.com/CharitonMedia/togavsu/pkg/modulekit"
)

// Every text sent or received on a matter is filed in full on that matter as a core
// record file (REC-01), which nobody can change, trash or purge. One plain text file holds
// the text, its pictures' file names, its delivery status history and every carrier record
// the provider passed on. A status or carrier record that comes after the text is filed
// goes into a small "Text status update" record file that names the first one. Filing that
// fails stays queued here and is tried again; nothing is lost and nothing is filed twice.

const (
	recordText   = "text"
	recordUpdate = "update"
	recordQueued = "queued"
	recordFiled  = "filed"

	carrierReceived = "received"
	carrierSend     = "send"
	carrierStatus   = "status"

	statusFromSend  = "send"
	statusFromEvent = "event"

	// carrierWithheld marks a send answer whose carrier record Texting stored as null
	// because it held a share link Texting had sent.
	carrierWithheld = "withheld"

	recordMediaType = "text/plain; charset=utf-8"
	originReceived  = "received"
	originFirm      = "firm"
)

// finalStatus is a delivery status after which a text's status rarely changes.
func finalStatus(st string) bool {
	return st == statusDelivered || st == statusFailed || st == statusUndeliver
}

// --- Carrier records ---

// carrierRecord is the shape sms.provider.v1 gives a carrier record. It is read only to
// show the record in a readable form; the record itself is stored and filed unchanged.
type carrierRecord struct {
	Source            string            `json:"source"`
	ReceivedAt        string            `json:"received_at"`
	Headers           map[string]string `json:"headers"`
	PayloadBase64     string            `json:"payload_base64"`
	PayloadSHA256     string            `json:"payload_sha256"`
	Redacted          []string          `json:"redacted"`
	SignatureVerified bool              `json:"signature_verified"`
}

func hashOf(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// isNull says whether a carrier_record is missing or null, which the contract treats
// the same way.
func isNull(raw json.RawMessage) bool {
	t := bytes.TrimSpace(raw)
	return len(t) == zero || string(t) == "null"
}

// dbQuery is a database handle or a transaction that can also read rows.
type dbQuery interface {
	dbExec
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

// storeCarrier keeps one carrier record for a message as the provider passed it
// on. A missing or null record stores nothing, and the filed record says null. The
// record's bytes never go to a log.
func (s *Server) storeCarrier(ctx context.Context, q dbExec, msgID, kind, statusEventID string, raw json.RawMessage) error {
	if isNull(raw) {
		return nil
	}
	_, err := q.ExecContext(ctx, `INSERT INTO carrier_records(id,created_at,message_id,status_event_id,kind,record) VALUES($1,$2,$3,$4,$5,$6)`,
		ids.New(), s.now(), msgID, nullable(statusEventID), kind, string(bytes.TrimSpace(raw)))
	return err
}

// addStatus keeps one delivery status of a text in its history. arrived is when the
// status reached Texting, and status_at is that time when the provider gave none. A
// message.status event already in the history (its delivery worked a second time) adds
// nothing and returns added false.
func (s *Server) addStatus(ctx context.Context, q dbExec, msgID, source, eventID, status, statusAt string, arrived time.Time, errCode, errText, cost, currency *string) (string, bool, error) {
	if strings.TrimSpace(statusAt) == "" {
		statusAt = arrived.UTC().Format(time.RFC3339Nano)
	}
	var c any
	if cost != nil && strings.TrimSpace(*cost) != "" {
		c = strings.TrimSpace(*cost)
	}
	var id string
	err := q.QueryRowContext(ctx, `INSERT INTO status_events(id,created_at,message_id,source,event_id,status,status_at,error_code,error_text,cost,currency)
		VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10::numeric,$11) ON CONFLICT (message_id,event_id) WHERE source='event' AND event_id<>'' DO NOTHING RETURNING id`,
		ids.New(), arrived, msgID, source, eventID, status, statusAt, errCode, errText, c, currency).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	return id, err == nil, err
}

// --- When a text is filed ---

// textFacts is what the record file of a text says about it.
type textFacts struct {
	ID, ConvID, Direction, Body, Status, Provider, ProviderMsgID string
	SentBy, SentByUser, SentByModule, CarrierAt                  string
	Created                                                      time.Time
	SentAt                                                       sql.NullTime
	MatterID, ContactID, Outside, NumberE164, NumberLabel        string
	ErrorCode                                                    string
}

// firmNumberCopy is the SQL for the two values firm_e164 and firm_label of a new text:
// the conversation's firm number ($3 is the conversation id) as it is now. The record names
// this copy, never the number as it reads later.
const firmNumberCopy = `(SELECT n.e164 FROM conversations c JOIN numbers n ON n.id=c.number_id WHERE c.id=$3),
		(SELECT n.label FROM conversations c JOIN numbers n ON n.id=c.number_id WHERE c.id=$3)`

// loadFacts reads what a text's record says. The firm number is the copy taken when the
// text was written; only a row written before that copy existed, and not yet filled by the
// guard install, reads the number as it is now.
func (s *Server) loadFacts(ctx context.Context, msgID string) (textFacts, error) {
	var f textFacts
	err := s.c.DB.QueryRowContext(ctx, `SELECT m.id,m.conversation_id,m.direction,m.body,m.status,m.provider,COALESCE(m.provider_message_id,''),m.sent_by,
		COALESCE(m.sent_by_user_id,''),COALESCE(m.sent_by_module,''),COALESCE(m.received_at,''),m.created_at,m.sent_at,
		COALESCE(c.matter_id,''),COALESCE(c.contact_id,''),c.outside_e164,COALESCE(m.firm_e164,n.e164),COALESCE(m.firm_label,n.label),COALESCE(m.error_code,'')
		FROM messages m JOIN conversations c ON c.id=m.conversation_id JOIN numbers n ON n.id=c.number_id WHERE m.id=$1`, msgID).
		Scan(&f.ID, &f.ConvID, &f.Direction, &f.Body, &f.Status, &f.Provider, &f.ProviderMsgID, &f.SentBy, &f.SentByUser, &f.SentByModule,
			&f.CarrierAt, &f.Created, &f.SentAt, &f.MatterID, &f.ContactID, &f.Outside, &f.NumberE164, &f.NumberLabel, &f.ErrorCode)
	return f, err
}

// answerLost says a sent text may have reached the provider though Texting never got the
// provider's answer: the send failed with codeNoAnswer (no answer came back, or the call
// failed with a 5xx after it was sent) and no provider message id was stored. A send the
// provider refused as unavailable, or the core refused with a 429, sent nothing and isn't
// one of these. Texting never sends
// it again on its own; it is filed with a note that it may have been sent.
func answerLost(f textFacts) bool {
	return f.Direction == "out" && f.ProviderMsgID == "" && f.Status == statusFailed && f.ErrorCode == codeNoAnswer
}

// lostAnswerSQL is answerLost for a messages row m.
const lostAnswerSQL = `(m.direction='out' AND COALESCE(m.provider_message_id,'')='' AND m.status='failed' AND m.error_code='no_answer')`

// due says whether a text on a matter is ready to file: a received text once its pictures
// are fetched, a sent text once it has a final status or the wait in outbound_file_hours
// is over. A text that never reached the provider (held, cancelled, refused) isn't filed.
// A text whose provider answer was lost (answerLost) is filed once the wait is over, in
// case a retry by the person who sent it gets the answer first.
func (s *Server) due(ctx context.Context, f textFacts) (bool, error) {
	if f.MatterID == "" {
		return false, nil
	}
	if f.Direction == "in" {
		var pending int
		err := s.c.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM media WHERE message_id=$1 AND state='pending'`, f.ID).Scan(&pending)
		return pending == zero, err
	}
	lost := answerLost(f)
	if f.ProviderMsgID == "" && !lost {
		return false, nil
	}
	if finalStatus(f.Status) && !lost {
		return true, nil
	}
	hours, err := s.fileHours(ctx)
	if err != nil {
		return false, err
	}
	at := f.Created
	if f.SentAt.Valid {
		at = f.SentAt.Time
	}
	return !s.now().Before(at.Add(time.Duration(hours) * oneHour)), nil
}

func (s *Server) fileHours(ctx context.Context) (int, error) {
	values, _, err := s.settings(ctx)
	if err != nil {
		return zero, err
	}
	return intSetting(values, "outbound_file_hours")
}

// fileMessage files a text on its matter when it is due, then any status update that
// came after it. tok is a viewer's context token, or "" for Texting's own. A failure is
// kept on the queued record with its reason and returned.
func (s *Server) fileMessage(ctx context.Context, tok, msgID string) error {
	f, err := s.loadFacts(ctx, msgID)
	if err != nil {
		return err
	}
	if f.MatterID == "" {
		return nil
	}
	// Once the text's own record exists, it was due, and anything that comes later (a
	// status, a carrier record) goes into an update record whatever the text's status now
	// says. due isn't asked again, so a late non-final status or a settings read that
	// fails can't leave a later status unfiled.
	var started bool
	if err := s.c.DB.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM record_files WHERE message_id=$1 AND seq=$2)`, msgID, zero).Scan(&started); err != nil {
		return err
	}
	if !started {
		ok, err := s.due(ctx, f)
		if err != nil || !ok {
			return err
		}
	}
	if _, err := s.c.DB.ExecContext(ctx, `INSERT INTO record_files(id,created_at,updated_at,message_id,seq,kind,matter_id) VALUES($1,$2,$2,$3,$4,$5,$6)
		ON CONFLICT (message_id,seq) DO NOTHING`, ids.New(), s.now(), msgID, zero, recordText, f.MatterID); err != nil {
		return err
	}
	if f.Direction == "in" {
		// Pictures are filed first, so the text's record names the core file each became.
		picErr := s.fileStaged(ctx, tok, f.ConvID)
		var waiting int
		if err := s.c.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM media WHERE message_id=$1 AND state IN ('pending','staged')`, msgID).Scan(&waiting); err != nil {
			return err
		}
		if waiting > zero {
			// This counts as a try of the text's record, so a text whose pictures the core
			// keeps refusing moves to the back of the retry queue.
			reason := "Its pictures aren't filed yet. " + s.mediaReason(ctx, msgID)
			kind := ""
			if picErr != nil {
				kind = failureKind(picErr)
			}
			_, err := s.c.DB.ExecContext(ctx, `UPDATE record_files SET last_error=$2,last_code=$3,attempts=attempts+1,last_attempt_at=$4,updated_at=$4
				WHERE message_id=$1 AND seq=$5 AND state='queued'`, msgID, strings.TrimSpace(reason), kind, s.now(), zero)
			if err != nil {
				return err
			}
			return errors.New("pictures not filed")
		}
	}
	var mainID, mainState string
	if err := s.c.DB.QueryRowContext(ctx, `SELECT id,state FROM record_files WHERE message_id=$1 AND seq=$2`, msgID, zero).Scan(&mainID, &mainState); err != nil {
		return err
	}
	if mainState == recordQueued {
		if err := s.attempt(ctx, tok, f, mainID); err != nil {
			return err
		}
	}
	if err := s.openUpdate(ctx, f); err != nil {
		return err
	}
	rows, err := s.c.DB.QueryContext(ctx, `SELECT id FROM record_files WHERE message_id=$1 AND state='queued' AND seq>$2 ORDER BY seq`, msgID, zero)
	if err != nil {
		return err
	}
	queued := []string{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		queued = append(queued, id)
	}
	rows.Close()
	for _, id := range queued {
		if err := s.attempt(ctx, tok, f, id); err != nil {
			return err
		}
	}
	return nil
}

func (s *Server) mediaReason(ctx context.Context, msgID string) string {
	var detail string
	_ = s.c.DB.QueryRowContext(ctx, `SELECT detail FROM media WHERE message_id=$1 AND state='staged' AND detail<>'' ORDER BY created_at,id LIMIT 1`, msgID).Scan(&detail)
	return detail
}

// openUpdate starts a status update record for statuses and carrier records that came
// after the text was filed. It names the first file, so it waits until that is filed.
func (s *Server) openUpdate(ctx context.Context, f textFacts) error {
	tx, err := s.c.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `SELECT id FROM messages WHERE id=$1 FOR UPDATE`, f.ID); err != nil {
		return err
	}
	var mainState string
	if err := tx.QueryRowContext(ctx, `SELECT state FROM record_files WHERE message_id=$1 AND seq=$2`, f.ID, zero).Scan(&mainState); err != nil || mainState != recordFiled {
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return err
	}
	var loose int
	if err := tx.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM status_events WHERE message_id=$1 AND record_file_id IS NULL)+
		(SELECT COUNT(*) FROM carrier_records WHERE message_id=$1 AND record_file_id IS NULL)`, f.ID).Scan(&loose); err != nil {
		return err
	}
	if loose == zero {
		return nil
	}
	var seq int
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(seq),0)+1 FROM record_files WHERE message_id=$1`, f.ID).Scan(&seq); err != nil {
		return err
	}
	id := ids.New()
	if _, err := tx.ExecContext(ctx, `INSERT INTO record_files(id,created_at,updated_at,message_id,seq,kind,matter_id) VALUES($1,$2,$2,$3,$4,$5,$6)`,
		id, s.now(), f.ID, seq, recordUpdate, f.MatterID); err != nil {
		return err
	}
	for _, q := range []string{
		`UPDATE status_events SET record_file_id=$2 WHERE message_id=$1 AND record_file_id IS NULL`,
		`UPDATE carrier_records SET record_file_id=$2 WHERE message_id=$1 AND record_file_id IS NULL`,
	} {
		if _, err := tx.ExecContext(ctx, q, f.ID, id); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// attempt builds a queued record's content once, then files it. Only one worker files a
// record at a time.
func (s *Server) attempt(ctx context.Context, tok string, f textFacts, recID string) error {
	conn, err := s.c.DB.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	var got bool
	if err := conn.QueryRowContext(ctx, `SELECT pg_try_advisory_lock(hashtext('texting.record:'||$1))`, recID).Scan(&got); err != nil {
		return err
	}
	if !got {
		return errors.New("another worker is filing this record")
	}
	defer func() {
		_, _ = conn.ExecContext(context.WithoutCancel(ctx), `SELECT pg_advisory_unlock(hashtext('texting.record:'||$1))`, recID)
	}()
	var kind, state, name, sum, matter string
	var content []byte
	var attempts int
	var maybeFiled bool
	if err := s.c.DB.QueryRowContext(ctx, `SELECT kind,state,name,content,sha256,attempts,matter_id,maybe_filed FROM record_files WHERE id=$1`, recID).
		Scan(&kind, &state, &name, &content, &sum, &attempts, &matter, &maybeFiled); err != nil {
		return err
	}
	if state != recordQueued {
		return nil
	}
	// Every try counts, a failed build included, so a record that keeps failing moves to
	// the back of the retry queue instead of holding its place at the front.
	if _, err := s.c.DB.ExecContext(ctx, `UPDATE record_files SET attempts=attempts+1,last_attempt_at=$2,updated_at=$2 WHERE id=$1`, recID, s.now()); err != nil {
		return err
	}
	if content == nil {
		build := s.buildText
		if kind == recordUpdate {
			build = s.buildUpdate
		}
		if err := build(ctx, tok, f, recID); err != nil {
			s.recordFailed(ctx, recID, err)
			return err
		}
		if err := s.c.DB.QueryRowContext(ctx, `SELECT name,content,sha256 FROM record_files WHERE id=$1`, recID).Scan(&name, &content, &sum); err != nil {
			return err
		}
	}
	origin := originFirm
	if f.Direction == "in" {
		origin = originReceived
	}
	fileID := ""
	if attempts > zero && maybeFiled {
		// An earlier try may have reached the core before its answer was lost.
		var complete bool
		if fileID, complete, err = s.findEarlier(ctx, s.c.DB, tableRecordFiles, recID, tok, matter, origin, sum, name); err != nil {
			s.recordFailed(ctx, recID, err)
			return err
		}
		if fileID == "" && !complete {
			s.recordFailed(ctx, recID, errStillLooking)
			return errStillLooking
		}
		// Every candidate was read: an earlier copy is fileID, or there is none.
		maybeFiled = false
	}
	if fileID == "" {
		if _, err := s.c.DB.ExecContext(ctx, `UPDATE record_files SET maybe_filed=true WHERE id=$1`, recID); err != nil {
			return err
		}
		if fileID, err = s.publishRecord(ctx, tok, "record:"+recID, matter, name, recordMediaType, origin, content); err != nil {
			// Only a try whose answer may have been lost (no answer, or the core failed on
			// its side) can have filed a copy. An earlier lost try still counts until a
			// search has read every candidate, so the flag is cleared only then.
			_, _ = s.c.DB.ExecContext(ctx, `UPDATE record_files SET maybe_filed=$2 WHERE id=$1`, recID, maybeFiled || mayHaveFiled(err))
			s.recordFailed(ctx, recID, err)
			return err
		}
	}
	_, err = s.c.DB.ExecContext(ctx, `UPDATE record_files SET state='filed',file_id=$2,filed_at=$3,last_error='',last_code='',updated_at=$3 WHERE id=$1 AND state='queued'`, recID, fileID, s.now())
	return err
}

// recordFailed keeps the reason a record isn't filed yet, and whether the core refused
// Texting's own token. It never holds a token or a link.
func (s *Server) recordFailed(ctx context.Context, recID string, cause error) {
	reason := filingReason(cause)
	s.c.Log.Printf("texting: record %s not filed yet: %s", recID, filingCode(cause))
	_, _ = s.c.DB.ExecContext(ctx, `UPDATE record_files SET last_error=$2,last_code=$3,updated_at=$4 WHERE id=$1 AND state='queued'`, recID, reason, failureKind(cause), s.now())
}

// mayHaveFiled says whether a failed publish may still have filed a copy: the core didn't
// answer or failed on its side, or answered with a code Texting doesn't know. A plain
// refusal (no access, bad input, too large, a conflict, slow down) filed nothing.
func mayHaveFiled(err error) bool {
	switch filingCode(err) {
	case "forbidden", "not_found", "unauthorized", "validation", "invalid", "invalid_input", "unprocessable",
		"too_large", "conflict", "kept_as_record", "rate_limited", "too_many_requests":
		return false
	}
	var ae *apiError
	if errors.As(err, &ae) && ae.Status >= http.StatusBadRequest && ae.Status < http.StatusInternalServerError && ae.Code != "" {
		return false
	}
	return true
}

// codeRefused marks a failure where the core refused Texting (a walled matter): only a
// viewer inside the wall can file it.
const codeRefused = "refused"

func failureKind(err error) string {
	code := filingCode(err)
	if code == "forbidden" || code == "not_found" || isRefused(err) {
		return codeRefused
	}
	return code
}

func filingCode(err error) string {
	if c := modulekit.Code(err); c != "" {
		return c
	}
	return errCode(err)
}

// filingReason is the plain sentence shown beside a text that isn't filed yet.
func filingReason(err error) string {
	code := filingCode(err)
	var ae *apiError
	switch {
	case errors.Is(err, errStillLooking):
		return "An earlier try may have filed it without Togavsu's answer coming back, so Texting is checking the matter's files for that copy, a few at a time. It's filed once that check is done."
	case code == "forbidden" || code == "not_found" || isRefused(err):
		return "Togavsu didn't let Texting file it on the matter, which happens on a walled matter. It's filed when someone who works on the matter opens this conversation."
	case code == "core_unavailable" || code == "unavailable" || (errors.As(err, &ae) && ae.Status >= http.StatusInternalServerError):
		return "Togavsu didn't answer. Texting tries again with the next text or status, and once a day."
	case code != "" && code != "error":
		return "Togavsu refused the file (" + code + "). Texting tries again with the next text or status, and once a day."
	}
	return "Togavsu didn't take the file. Texting tries again with the next text or status, and once a day."
}

// keyedTransport adds a stable Idempotency-Key to every write of one filing, so the
// core can tell a retry from a new file.
type keyedTransport struct {
	base http.RoundTripper
	key  string
}

func (t keyedTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Method != http.MethodGet {
		r = r.Clone(r.Context())
		r.Header.Set("Idempotency-Key", stableID(t.key+r.Method+r.URL.Path+r.Header.Get("Content-Range")))
	}
	return t.base.RoundTrip(r)
}

// publishRecord files data on the matter as a record file and returns its core id.
func (s *Server) publishRecord(ctx context.Context, tok, key, matter, name, mediaType, origin string, data []byte) (string, error) {
	base := s.c.HTTP.Transport
	if base == nil {
		base = http.DefaultTransport
	}
	cl := &http.Client{Transport: keyedTransport{base: base, key: key}, Timeout: s.c.HTTP.Timeout}
	pub, err := modulekit.PublishFile(ctx, cl, s.c.Core, s.c.Token, tok, modulekit.PublishFileRequest{
		Name: name, MatterID: matter, MediaType: mediaType, Origin: origin, Record: true, Data: data,
	})
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			return "", &apiError{Code: "core_unavailable", Message: "Togavsu didn't answer.", Status: http.StatusServiceUnavailable}
		}
		return "", err
	}
	return pub.ID, nil
}

// errStillLooking is a try that read as many earlier copies as one try may without
// finding one or reading them all, so it files nothing this time and goes on next time.
var errStillLooking = errors.New("texting: still looking for an earlier copy")

const (
	tableRecordFiles = "record_files"
	tableMedia       = "media"
)

// findEarlier is alreadyFiled for one queued record_files or media row (table is one of
// the two constants above): it skips the core files that row's earlier searches already
// read, and keeps the ones this search read. complete is true when every candidate has
// been read, so no earlier copy exists unless fileID names it.
func (s *Server) findEarlier(ctx context.Context, q dbExec, table, id, tok, matter, origin, sum, name string) (string, bool, error) {
	var raw string
	if err := q.QueryRowContext(ctx, `SELECT scanned_files::text FROM `+table+` WHERE id=$1`, id).Scan(&raw); err != nil {
		return "", false, err
	}
	var done []string
	if err := json.Unmarshal([]byte(raw), &done); err != nil {
		return "", false, err
	}
	fileID, read, complete, err := s.alreadyFiled(ctx, tok, matter, origin, sum, name, done)
	if len(read) > zero {
		add, merr := json.Marshal(read)
		if merr != nil {
			return "", false, merr
		}
		if _, uerr := q.ExecContext(ctx, `UPDATE `+table+` SET scanned_files=scanned_files||$2::jsonb WHERE id=$1`, id, string(add)); uerr != nil && err == nil {
			err = uerr
		}
	}
	return fileID, complete, err
}

// alreadyFiled finds a record file an earlier try put on the matter: a record file with
// the same origin and the same bytes (sha256) that isn't already Texting's for another text
// or picture. It is asked only after a try whose answer may have been lost. It goes by the
// bytes, never the name, so a copy someone renamed since is still found, but it reads the
// versions of the copies named as the earlier try named them first, then the newest, and
// at most alreadyFiledScan of them in one try. It passes by the files in done (read by an
// earlier search and found to hold other bytes; a record file never takes a new version),
// and returns the ones it read without a match, and whether it read every candidate.
func (s *Server) alreadyFiled(ctx context.Context, tok, matter, origin, sum, name string, done []string) (string, []string, bool, error) {
	rows, err := s.coreList(ctx, "/api/v1/files?matter_id="+url.QueryEscape(matter), tok)
	if err != nil {
		return "", nil, false, err
	}
	type candidate struct {
		ID        string `json:"id"`
		Name      string `json:"name"`
		CreatedAt string `json:"created_at"`
		Origin    string `json:"origin"`
		Record    bool   `json:"record"`
	}
	skip := map[string]bool{}
	for _, d := range done {
		skip[d] = true
	}
	list := []candidate{}
	for _, raw := range rows {
		var f candidate
		if err := json.Unmarshal(raw, &f); err != nil {
			return "", nil, false, err
		}
		if f.Record && f.Origin == origin && !skip[f.ID] {
			list = append(list, f)
		}
	}
	sort.SliceStable(list, func(i, j int) bool {
		if a, b := list[i].Name == name, list[j].Name == name; a != b {
			return a
		}
		return list[i].CreatedAt > list[j].CreatedAt
	})
	read := []string{}
	for _, f := range list {
		var claimed int
		if err := s.c.DB.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM record_files WHERE file_id=$1)+(SELECT COUNT(*) FROM media WHERE file_id=$1)`, f.ID).Scan(&claimed); err != nil {
			return "", read, false, err
		}
		if claimed > zero {
			continue
		}
		if len(read) >= alreadyFiledScan {
			return "", read, false, nil
		}
		var vs struct {
			Data []struct {
				SHA256 string `json:"sha256"`
			} `json:"data"`
		}
		if err := s.call(ctx, http.MethodGet, "/api/v1/files/"+url.PathEscape(f.ID)+"/versions", tok, nil, &vs); err != nil {
			return "", read, false, err
		}
		for _, v := range vs.Data {
			if v.SHA256 == sum {
				return f.ID, read, true, nil
			}
		}
		read = append(read, f.ID)
	}
	return "", read, true, nil
}

// --- Record file content ---

// recordName is a file name the core accepts: no slashes or control characters, at most
// 255 bytes, ending in .txt.
func recordName(base string) string {
	var b strings.Builder
	for _, r := range base {
		switch {
		case r == '/' || r == '\\':
			b.WriteRune('-')
		case r < ' ' || r == utf8.RuneError || r == '\u007f':
		default:
			b.WriteRune(r)
		}
	}
	name := strings.TrimSpace(b.String())
	const ext = ".txt"
	limit := (one << (ten - two)) - one - len(ext)
	for len(name) > limit {
		_, size := utf8.DecodeLastRuneInString(name)
		name = name[:len(name)-size]
	}
	return name + ext
}

type recordCtx struct {
	firm  firmProfile
	loc   *time.Location
	who   string
	label string
}

// recordContext reads the firm, the matter and the contact with tok, so a walled matter
// is read only by someone inside the wall.
func (s *Server) recordContext(ctx context.Context, tok string, f textFacts) (recordCtx, error) {
	var rc recordCtx
	var err error
	if rc.firm, rc.loc, err = s.firm(ctx); err != nil {
		return rc, err
	}
	m, err := s.getMatter(ctx, tok, f.MatterID)
	if err != nil {
		return rc, err
	}
	rc.label = m.Label()
	rc.who = "No contact on file"
	if f.ContactID != "" {
		c, err := s.getContact(ctx, tok, f.ContactID)
		switch {
		case err == nil:
			rc.who = c.Name()
		case isRefused(err):
			rc.who = "A contact Texting can't read"
		default:
			return rc, err
		}
	}
	return rc, nil
}

func stamp(t time.Time, loc *time.Location) string {
	return t.In(loc).Format("2006-01-02 15:04:05 MST")
}

func (s *Server) senderLine(ctx context.Context, tok string, f textFacts) string {
	switch f.SentBy {
	case byUser:
		name := s.access(tok).userName(ctx, f.SentByUser)
		return name + " (user)"
	case byModule:
		return "The " + f.SentByModule + " module (module)"
	case byReminder:
		return "A Texting reminder (reminder)"
	case bySystem:
		return "Texting's automatic reply to a carrier keyword (system)"
	}
	return f.SentBy
}

// buildText writes the text's own record file and freezes it: every status and carrier
// record held for the text so far goes in it.
func (s *Server) buildText(ctx context.Context, tok string, f textFacts, recID string) error {
	rc, err := s.recordContext(ctx, tok, f)
	if err != nil {
		return err
	}
	when := f.Created
	if f.Direction == "out" && f.SentAt.Valid {
		when = f.SentAt.Time
	}
	party := rc.who
	if f.ContactID == "" || strings.HasPrefix(party, "A contact") {
		party = displayPhone(f.Outside)
	}
	verb := "Text from "
	if f.Direction == "out" {
		verb = "Text to "
	}
	name := recordName(verb + party + " " + when.In(rc.loc).Format("2006-01-02 1504"))
	attach, err := s.attachmentLines(ctx, tok, f)
	if err != nil {
		return err
	}
	var b strings.Builder
	line := func(parts ...string) { b.WriteString(strings.Join(parts, "") + "\n") }
	line(strings.TrimSuffix(name, ".txt"))
	line("Filed by Texting for ", rc.firm.Name, ". This file is kept as a record on the matter: it can't be changed or deleted.")
	line()
	if f.Direction == "in" {
		line("Direction: received (a text to the firm)")
	} else {
		line("Direction: sent (a text from the firm)")
	}
	line("Matter: ", rc.label)
	line("Contact: ", rc.who)
	firmNum := displayPhone(f.NumberE164) + " (" + f.NumberE164 + "), firm number"
	if f.NumberLabel != "" {
		firmNum += " labeled \"" + f.NumberLabel + "\""
	} else {
		firmNum += " with no label"
	}
	outside := displayPhone(f.Outside) + " (" + f.Outside + ")"
	if f.Direction == "in" {
		line("From: ", outside)
		line("To: ", firmNum)
	} else {
		line("From: ", firmNum)
		line("To: ", outside)
	}
	tz := "UTC"
	if rc.loc != nil {
		tz = rc.loc.String()
	}
	if f.Direction == "in" {
		line("Received by Texting, firm time (", tz, "): ", stamp(f.Created, rc.loc))
		line("Received by Texting, UTC: ", stamp(f.Created, time.UTC))
		line("Carrier time as the provider gave it: ", orNone(f.CarrierAt))
	} else {
		line("Written, firm time (", tz, "): ", stamp(f.Created, rc.loc))
		line("Written, UTC: ", stamp(f.Created, time.UTC))
		if f.SentAt.Valid {
			line("Taken by the provider, firm time (", tz, "): ", stamp(f.SentAt.Time, rc.loc))
			line("Taken by the provider, UTC: ", stamp(f.SentAt.Time, time.UTC))
		}
		line("Sent by: ", s.senderLine(ctx, tok, f))
	}
	line("Provider module: ", f.Provider)
	line("Provider message id: ", orNone(f.ProviderMsgID))
	line("Texting message id: ", f.ID)
	if answerLost(f) {
		line("Note: this text may have been sent; the provider's answer was lost. Texting asked the provider to send it and no answer came back, so Texting can't tell whether it went out, and it didn't send it again on its own. There is no provider message id or delivery status for it here. A delivery status names only the provider's message id, so one the provider reports for this text can't be matched to it; Texting keeps those statuses, and any that join this text later are filed as status updates.")
	}
	line()
	line("Message, exactly as ", map[bool]string{true: "received", false: "sent"}[f.Direction == "in"], ", between the two marker lines:")
	line("=== start of message ===")
	b.WriteString(f.Body)
	if !strings.HasSuffix(f.Body, "\n") {
		b.WriteString("\n")
	}
	line("=== end of message ===")
	line()
	line("Attachments")
	if len(attach) == zero {
		line("None.")
	}
	for _, a := range attach {
		line(a)
	}
	return s.freeze(ctx, f, recID, name, &b, rc.loc, "")
}

func orNone(s string) string {
	if strings.TrimSpace(s) == "" {
		return "none"
	}
	return s
}

// attachmentLines lists the text's pictures and files with the core name each was filed as.
func (s *Server) attachmentLines(ctx context.Context, tok string, f textFacts) ([]string, error) {
	rows, err := s.c.DB.QueryContext(ctx, `SELECT direction,file_name,content_type,size_bytes,state,COALESCE(file_id,''),detail FROM media WHERE message_id=$1 ORDER BY created_at,id`, f.ID)
	if err != nil {
		return nil, err
	}
	type att struct {
		dir, name, ct, state, file, detail string
		size                               int64
	}
	list := []att{}
	for rows.Next() {
		var a att
		if err := rows.Scan(&a.dir, &a.name, &a.ct, &a.size, &a.state, &a.file, &a.detail); err != nil {
			rows.Close()
			return nil, err
		}
		list = append(list, a)
	}
	rows.Close()
	out := []string{}
	for i, a := range list {
		n := itoa(i+one) + ". "
		switch {
		case a.dir == "out":
			name := a.name
			if name == "" && a.file != "" {
				var cf coreFile
				if err := s.call(ctx, http.MethodGet, "/api/v1/files/"+url.PathEscape(a.file), tok, nil, &cf); err == nil {
					name = cf.Name
				}
			}
			if name == "" {
				out = append(out, n+"A file on the matter sent with the text as a share link, Togavsu file id "+a.file+".")
				continue
			}
			out = append(out, n+"\""+name+"\", a file on the matter sent with the text as a share link (Togavsu file id "+a.file+").")
		case a.state == mediaFiled:
			out = append(out, n+"Picture filed on the matter as \""+a.name+"\" ("+orNone(a.ct)+", "+itoa(int(a.size))+" bytes, Togavsu file id "+a.file+").")
		default:
			detail := a.detail
			if a.state == mediaExpired {
				detail = pictureExpired
			}
			out = append(out, n+"A picture the provider couldn't send to Texting, so it isn't filed: "+orNone(detail))
		}
	}
	return out, nil
}

// buildUpdate writes a status update record file naming the text's first record file.
func (s *Server) buildUpdate(ctx context.Context, tok string, f textFacts, recID string) error {
	f2, loc, err := s.firm(ctx)
	if err != nil {
		return err
	}
	var first, firstFile string
	if err := s.c.DB.QueryRowContext(ctx, `SELECT name,COALESCE(file_id,'') FROM record_files WHERE message_id=$1 AND seq=$2`, f.ID, zero).Scan(&first, &firstFile); err != nil {
		return err
	}
	inner := strings.TrimSuffix(first, ".txt")
	name := recordName("Text status update " + s.now().In(loc).Format("2006-01-02 1504") + " (" + inner + ")")
	var b strings.Builder
	line := func(parts ...string) { b.WriteString(strings.Join(parts, "") + "\n") }
	line(strings.TrimSuffix(name, ".txt"))
	line("Filed by Texting for ", f2.Name, ". This file is kept as a record on the matter: it can't be changed or deleted.")
	line()
	line("This adds to \"", first, "\", filed earlier on this matter (Togavsu file id ", firstFile, ").")
	line("Provider module: ", f.Provider)
	line("Provider message id: ", orNone(f.ProviderMsgID))
	line("Texting message id: ", f.ID)
	line("Written, firm time (", loc.String(), "): ", stamp(s.now(), loc))
	line("Written, UTC: ", stamp(s.now(), time.UTC))
	return s.freeze(ctx, f, recID, name, &b, loc, " that came after the first file")
}

// freeze adds the status history and the transmission record held for this record to
// the header in b, then stores the content once.
func (s *Server) freeze(ctx context.Context, f textFacts, recID, name string, b *strings.Builder, loc *time.Location, since string) error {
	tx, err := s.c.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `SELECT id FROM messages WHERE id=$1 FOR UPDATE`, f.ID); err != nil {
		return err
	}
	var built bool
	if err := tx.QueryRowContext(ctx, `SELECT content IS NOT NULL FROM record_files WHERE id=$1`, recID).Scan(&built); err != nil || built {
		return err
	}
	if since == "" {
		// The text's own file takes everything held so far.
		for _, q := range []string{
			`UPDATE status_events SET record_file_id=$2 WHERE message_id=$1 AND record_file_id IS NULL`,
			`UPDATE carrier_records SET record_file_id=$2 WHERE message_id=$1 AND record_file_id IS NULL`,
		} {
			if _, err := tx.ExecContext(ctx, q, f.ID, recID); err != nil {
				return err
			}
		}
	}
	carriers, err := heldCarriers(ctx, tx, recID)
	if err != nil {
		return err
	}
	byEvent := map[string]int{}
	for i, c := range carriers {
		if c.event != "" {
			byEvent[c.event] = i + one
		}
	}
	line := func(parts ...string) { b.WriteString(strings.Join(parts, "") + "\n") }
	line()
	line("Delivery status history", since)
	statuses, err := tx.QueryContext(ctx, `SELECT id,source,status,status_at,created_at,COALESCE(error_code,''),COALESCE(error_text,''),COALESCE(cost::text,''),COALESCE(currency,''),carrier_note
		FROM status_events WHERE record_file_id=$1 ORDER BY created_at,id`, recID)
	if err != nil {
		return err
	}
	n := zero
	for statuses.Next() {
		var id, src, st, at, code, text, cost, cur, note string
		var arrived time.Time
		if err := statuses.Scan(&id, &src, &st, &at, &arrived, &code, &text, &cost, &cur, &note); err != nil {
			statuses.Close()
			return err
		}
		n++
		from := "from a message.status event from the provider"
		if src == statusFromSend {
			from = "from the provider's answer to the send"
		}
		costText := "none"
		if cost != "" {
			costText = trimCost(cost) + " " + orNone(cur)
		}
		carrier := "null (the provider passed on none)"
		if note == carrierWithheld {
			carrier = "null (the provider passed one on, but it held a file share link Texting sent with the text, so Texting didn't keep it)"
		}
		if k, ok := byEvent[id]; ok {
			carrier = "carrier record " + itoa(k) + " below"
		}
		line(itoa(n), ". ", st, ", status_at ", at, " (", from, ", reached Texting ", stamp(arrived, time.UTC), "). Error code: ", orNone(code),
			". Error text: ", orNone(text), ". Cost: ", costText, ". Carrier record: ", carrier, ".")
	}
	statuses.Close()
	if n == zero {
		switch {
		case f.Direction == "in" && since == "":
			line("A received text has no delivery status.")
		default:
			line("None reported.")
		}
	}
	line()
	line("Transmission record", since)
	line("Each carrier record below is copied as the provider passed it on, with every value unchanged. Before making a record the provider replaces every file share link and carrier media address in the carrier's bytes with [removed] and lists each one under redacted. It checks the carrier's signature on the original bytes, and payload_sha256 is the SHA-256 of those original bytes.")
	if f.Direction == "in" && since == "" {
		got := false
		for _, c := range carriers {
			got = got || c.kind == carrierReceived
		}
		if !got {
			line()
			line("Carrier record with the received text: null (the provider passed on none).")
		}
	}
	for i, c := range carriers {
		line()
		writeCarrier(b, i+one, c)
	}
	if len(carriers) == zero && !(f.Direction == "in" && since == "") {
		line()
		line("The provider passed on no carrier record", since, ".")
	}
	content := []byte(b.String())
	if _, err := tx.ExecContext(ctx, `UPDATE record_files SET name=$2,content=$3,sha256=$4,updated_at=$5 WHERE id=$1 AND content IS NULL`,
		recID, name, content, hashOf(string(content)), s.now()); err != nil {
		return err
	}
	return tx.Commit()
}

// heldCarrier is one stored carrier record that goes in a record file.
type heldCarrier struct {
	kind, event, raw string
}

func heldCarriers(ctx context.Context, q dbQuery, recID string) ([]heldCarrier, error) {
	rows, err := q.QueryContext(ctx, `SELECT kind,COALESCE(status_event_id,''),record FROM carrier_records WHERE record_file_id=$1 ORDER BY created_at,id`, recID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []heldCarrier{}
	for rows.Next() {
		var c heldCarrier
		if err := rows.Scan(&c.kind, &c.event, &c.raw); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// writeCarrier writes one carrier record: a readable account of its fields, then the
// record itself as the provider passed it on, every value unchanged.
func writeCarrier(b *strings.Builder, k int, c heldCarrier) {
	line := func(parts ...string) { b.WriteString(strings.Join(parts, "") + "\n") }
	what := "with the received text"
	switch c.kind {
	case carrierSend:
		what = "with the provider's answer to the send"
	case carrierStatus:
		what = "with a message.status event"
	}
	line("Carrier record ", itoa(k), " (", what, ")")
	var rec carrierRecord
	if err := json.Unmarshal([]byte(c.raw), &rec); err != nil {
		line("This record isn't in the shape sms.provider.v1 gives, so it is shown only as the provider passed it on, below.")
	} else {
		line("Source: ", orNone(rec.Source))
		line("Received by the provider at: ", orNone(rec.ReceivedAt))
		line("Carrier signature verified by the provider on the original bytes: ", map[bool]string{true: "yes", false: "no"}[rec.SignatureVerified])
		line("SHA-256 of the original bytes (payload_sha256): ", orNone(rec.PayloadSHA256))
		if len(rec.Redacted) == zero {
			line("Values the provider removed (redacted): none")
		} else {
			line("Values the provider removed (redacted), each replaced with [removed]:")
			for _, r := range rec.Redacted {
				line("  ", r)
			}
		}
		keys := make([]string, zero, len(rec.Headers))
		for h := range rec.Headers {
			keys = append(keys, h)
		}
		sort.Strings(keys)
		if len(keys) == zero {
			line("Headers: none")
		} else {
			line("Headers:")
		}
		for _, h := range keys {
			line("  ", h, ": ", rec.Headers[h])
		}
		body, err := base64.StdEncoding.DecodeString(rec.PayloadBase64)
		switch {
		case err != nil:
			line("Payload: payload_base64 isn't valid base64; it is in the record below as given.")
		default:
			sum := hashOf(string(body))
			match := "it doesn't match payload_sha256"
			switch {
			case strings.EqualFold(sum, rec.PayloadSHA256):
				match = "it matches payload_sha256, so these are the carrier's bytes exactly"
			case len(rec.Redacted) > zero:
				match = "it differs from payload_sha256 because of the values the provider removed, listed above"
			}
			line("SHA-256 of the stored payload: ", sum, "; ", match, ".")
			if utf8.Valid(body) {
				line("Payload, decoded as UTF-8 (", itoa(len(body)), " bytes), between the two marker lines:")
				line("=== start of payload ===")
				b.Write(body)
				if len(body) == zero || body[len(body)-one] != '\n' {
					b.WriteString("\n")
				}
				line("=== end of payload ===")
			} else {
				line("The payload isn't UTF-8 text; its base64 is in the record below.")
			}
		}
	}
	line("The carrier record as the provider passed it on, every value unchanged (JSON; the order of its keys and its spacing may differ), between the two marker lines:")
	line("=== start of carrier record ===")
	line(c.raw)
	line("=== end of carrier record ===")
}

// --- Filing passes ---

// fileConversation files every due text of a conversation and retries its queued
// records, with tok so a walled matter takes them from someone inside the wall.
func (s *Server) fileConversation(ctx context.Context, tok, convID string) {
	rows, err := s.c.DB.QueryContext(ctx, `SELECT m.id FROM messages m WHERE m.conversation_id=$1 AND (m.direction='in' OR m.provider_message_id IS NOT NULL)
		AND (NOT EXISTS (SELECT 1 FROM record_files r WHERE r.message_id=m.id AND r.seq=0)
		  OR EXISTS (SELECT 1 FROM record_files r WHERE r.message_id=m.id AND r.state='queued')
		  OR EXISTS (SELECT 1 FROM status_events e WHERE e.message_id=m.id AND e.record_file_id IS NULL)
		  OR EXISTS (SELECT 1 FROM carrier_records cr WHERE cr.message_id=m.id AND cr.record_file_id IS NULL))
		ORDER BY m.created_at,m.id`, convID)
	if err != nil {
		return
	}
	list := []string{}
	for rows.Next() {
		var id string
		if rows.Scan(&id) == nil {
			list = append(list, id)
		}
	}
	rows.Close()
	for _, id := range list {
		_ = s.fileMessage(ctx, tok, id)
	}
}

// fileDue starts filing the texts that became due since the last pass: received texts
// whose pictures are in and sent texts past their wait.
//
// It also files, as update records, the statuses and carrier records left unclaimed on a
// text whose own record is already filed. Those normally go into an update record as they
// arrive; this catches any that a failed step left behind, so none stays unfiled.
func (s *Server) fileDue(ctx context.Context) error {
	ctx = withSettingsCache(ctx)
	loose, err := queryIDs(ctx, s.c.DB, `SELECT m.id FROM messages m JOIN conversations c ON c.id=m.conversation_id
		WHERE c.matter_id IS NOT NULL
		AND m.id IN (SELECT message_id FROM status_events WHERE record_file_id IS NULL UNION SELECT message_id FROM carrier_records WHERE record_file_id IS NULL)
		AND EXISTS (SELECT 1 FROM record_files r WHERE r.message_id=m.id AND r.seq=0 AND r.state='filed')
		ORDER BY m.created_at,m.id LIMIT $1`, inboxBatch)
	if err != nil {
		return err
	}
	for _, id := range loose {
		if err := s.fileMessage(ctx, "", id); err != nil {
			s.c.Log.Printf("texting: filing a status update of text %s waits: %s", id, filingCode(err))
		}
	}
	hours, err := s.fileHours(ctx)
	if err != nil {
		return err
	}
	rows, err := s.c.DB.QueryContext(ctx, `SELECT m.id FROM messages m JOIN conversations c ON c.id=m.conversation_id
		WHERE c.matter_id IS NOT NULL AND NOT EXISTS (SELECT 1 FROM record_files r WHERE r.message_id=m.id AND r.seq=0)
		AND ((m.direction='in' AND NOT EXISTS (SELECT 1 FROM media md WHERE md.message_id=m.id AND md.state='pending'))
		  OR (m.direction='out' AND m.provider_message_id IS NOT NULL AND (m.status IN ('delivered','failed','undelivered') OR COALESCE(m.sent_at,m.created_at) <= $1))
		  OR (`+lostAnswerSQL+` AND m.created_at <= $1))
		ORDER BY m.created_at,m.id LIMIT $2`, s.now().Add(-time.Duration(hours)*oneHour), inboxBatch)
	if err != nil {
		return err
	}
	list := []string{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		list = append(list, id)
	}
	rows.Close()
	for _, id := range list {
		if err := s.fileMessage(ctx, "", id); err != nil {
			s.c.Log.Printf("texting: filing text %s waits: %s", id, filingCode(err))
		}
	}
	return nil
}

// retryQueued tries again the texts whose records aren't filed, least recently tried
// first; limit 0 means all of them. Every try sets last_attempt_at, so one that keeps
// failing moves to the back. The frequent pass (limit above 0) also passes by records the
// core refused to Texting's own token (a walled matter): only someone inside the wall can
// file them, and they are filed when such a person opens the conversation or assigns it.
// The once-a-day pass (limit 0) still tries them, in case the wall is gone.
func (s *Server) retryQueued(ctx context.Context, limit int) {
	ctx = withSettingsCache(ctx)
	q := `SELECT message_id FROM record_files WHERE state='queued' GROUP BY message_id`
	args := []any{}
	if limit > zero {
		q += ` HAVING bool_or(last_code <> $1)`
		args = append(args, codeRefused)
	}
	q += ` ORDER BY MIN(COALESCE(last_attempt_at,created_at)),message_id`
	if limit > zero {
		q += ` LIMIT $2`
		args = append(args, limit)
	}
	list, err := queryIDs(ctx, s.c.DB, q, args...)
	if err != nil {
		s.c.Log.Printf("texting: retry filing: %v", err)
		return
	}
	for _, id := range list {
		if err := s.fileMessage(ctx, "", id); err != nil {
			s.c.Log.Printf("texting: filing text %s waits: %s", id, filingCode(err))
		}
	}
}

// --- Once a day ---

// daily runs once a firm calendar day: every record that isn't filed yet is tried again.
// A clock set back runs it again.
func (s *Server) daily(ctx context.Context) error {
	_, loc, err := s.firm(ctx)
	if err != nil {
		return err
	}
	now := s.now()
	today := time.Date(now.In(loc).Year(), now.In(loc).Month(), now.In(loc).Day(), zero, zero, zero, zero, loc)
	var name string
	err = s.c.DB.QueryRowContext(ctx, `INSERT INTO job_runs(name,last_run_at) VALUES('daily',$1)
		ON CONFLICT (name) DO UPDATE SET last_run_at=EXCLUDED.last_run_at WHERE job_runs.last_run_at < $2 OR job_runs.last_run_at > $1 RETURNING name`,
		now, today).Scan(&name)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	s.retryQueued(withSettingsCache(ctx), zero)
	return nil
}

// --- Deleting spam ---

var errKeptAsRecord = conflict("kept_as_record", "This conversation is on a matter, so its texts are kept as records on the matter and can't be deleted.")

// deleteUnlinked deletes one message, or the whole conversation when msgID is "", but
// only while the conversation is on no matter. The conversation row is locked, so a link
// made at the same moment waits and then finds nothing, or wins and the delete is refused.
// A text or a whole conversation deleted with a request key leaves a mark, so the same
// person's repeat of that request is answered as done.
func (s *Server) deleteUnlinked(ctx context.Context, convID, msgID, userID, requestKey string) (int, error) {
	tx, err := s.c.DB.BeginTx(ctx, nil)
	if err != nil {
		return zero, err
	}
	defer tx.Rollback()
	var matter sql.NullString
	if err := tx.QueryRowContext(ctx, `SELECT matter_id FROM conversations WHERE id=$1 FOR UPDATE`, convID).Scan(&matter); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return zero, notFound()
		}
		return zero, err
	}
	if matter.Valid {
		return zero, errKeptAsRecord
	}
	q := `SELECT id FROM messages WHERE conversation_id=$1`
	args := []any{convID}
	if msgID != "" {
		q += ` AND id=$2`
		args = append(args, msgID)
	}
	msgs, err := queryIDs(ctx, tx, q, args...)
	if err != nil {
		return zero, err
	}
	if msgID != "" && len(msgs) == zero {
		return zero, notFound()
	}
	if err := s.purgeMessages(ctx, tx, msgs); err != nil {
		return zero, err
	}
	if msgID != "" && requestKey != "" {
		if _, err := tx.ExecContext(ctx, `INSERT INTO deleted_messages(id,conversation_id,deleted_at,user_id,request_key) VALUES($1,$2,$3,$4,$5)
			ON CONFLICT (id) DO NOTHING`, msgID, convID, s.now(), userID, requestKey); err != nil {
			return zero, err
		}
	}
	if msgID == "" {
		if _, err := tx.ExecContext(ctx, `DELETE FROM conversations WHERE id=$1 AND matter_id IS NULL`, convID); err != nil {
			return zero, err
		}
		if requestKey != "" {
			if _, err := tx.ExecContext(ctx, `INSERT INTO deleted_conversations(id,deleted_at,user_id,request_key) VALUES($1,$2,$3,$4)
				ON CONFLICT (id) DO NOTHING`, convID, s.now(), userID, requestKey); err != nil {
				return zero, err
			}
		}
	}
	return len(msgs), tx.Commit()
}

func queryIDs(ctx context.Context, q dbQuery, query string, args ...any) ([]string, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// purgeMessages deletes messages on an unlinked conversation with their pictures, status
// history, carrier records and worked provider deliveries. The caller holds the
// conversation's lock and has checked it is on no matter. Consent stays: an opt-out
// outlives any text.
func (s *Server) purgeMessages(ctx context.Context, tx *sql.Tx, msgs []string) error {
	if len(msgs) == zero {
		return nil
	}
	var filed int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM record_files WHERE message_id = ANY($1)`, msgs).Scan(&filed); err != nil {
		return err
	}
	if filed > zero {
		return errKeptAsRecord
	}
	for _, q := range []string{
		`DELETE FROM inbox WHERE state<>'pending' AND contract='` + contractProvider + `' AND (sender,payload->>'provider_message_id') IN
			(SELECT provider,provider_message_id FROM messages WHERE id = ANY($1) AND provider_message_id IS NOT NULL)`,
		`UPDATE reminder_schedule SET message_id=NULL WHERE message_id = ANY($1)`,
		`DELETE FROM carrier_records WHERE message_id = ANY($1)`,
		`DELETE FROM status_events WHERE message_id = ANY($1)`,
		`DELETE FROM media WHERE message_id = ANY($1)`,
		`DELETE FROM messages WHERE id = ANY($1)`,
	} {
		if _, err := tx.ExecContext(ctx, q, msgs); err != nil {
			return err
		}
	}
	return nil
}

// deleteOldUnlinked deletes texts on a conversation still on no matter
// unlinked_text_days after they arrived, and conversations left with no texts. It runs
// on every pass of the processor, so a text goes within minutes of its day.
func (s *Server) deleteOldUnlinked(ctx context.Context) error {
	values, _, err := s.settings(withSettingsCache(ctx))
	if err != nil {
		return err
	}
	days, err := intSetting(values, "unlinked_text_days")
	if err != nil {
		return err
	}
	if days < one {
		return nil
	}
	cutoff := s.now().AddDate(zero, zero, -days)
	convs, err := queryIDs(ctx, s.c.DB, `SELECT c.id FROM conversations c WHERE c.matter_id IS NULL AND c.created_at < $1
		AND (EXISTS (SELECT 1 FROM messages m WHERE m.conversation_id=c.id AND m.created_at < $1)
		  OR NOT EXISTS (SELECT 1 FROM messages m WHERE m.conversation_id=c.id)) ORDER BY c.id`, cutoff)
	if err != nil {
		return err
	}
	for _, conv := range convs {
		if err := s.deleteOldIn(ctx, conv, cutoff); err != nil && !errors.Is(err, errKeptAsRecord) {
			return err
		}
	}
	return nil
}

func (s *Server) deleteOldIn(ctx context.Context, convID string, cutoff time.Time) error {
	tx, err := s.c.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var matter sql.NullString
	if err := tx.QueryRowContext(ctx, `SELECT matter_id FROM conversations WHERE id=$1 FOR UPDATE`, convID).Scan(&matter); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return err
	}
	if matter.Valid {
		return nil
	}
	msgs, err := queryIDs(ctx, tx, `SELECT id FROM messages WHERE conversation_id=$1 AND created_at < $2`, convID, cutoff)
	if err != nil {
		return err
	}
	if err := s.purgeMessages(ctx, tx, msgs); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM conversations c WHERE c.id=$1 AND c.matter_id IS NULL AND c.created_at < $2
		AND NOT EXISTS (SELECT 1 FROM messages m WHERE m.conversation_id=c.id)`, convID, cutoff); err != nil {
		return err
	}
	return tx.Commit()
}
