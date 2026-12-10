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
	"regexp"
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

	recordMediaType = "text/plain; charset=utf-8"
	originReceived  = "received"
	originFirm      = "firm"

	linkRemoved = "[file share link removed]"
)

// credentialHeaders never reach a stored carrier record, whatever a provider sends.
var credentialHeaders = []string{"authorization", "proxy-authorization", "cookie", "set-cookie", "x-api-key", "api-key"}

// finalStatus is a delivery status after which a text's status rarely changes.
func finalStatus(st string) bool {
	return st == statusDelivered || st == statusFailed || st == statusUndeliver
}

// --- Carrier records ---

// carrierRecord is one carrier record as sms.provider.v1 passes it on.
type carrierRecord struct {
	Source            string                     `json:"source"`
	ReceivedAt        string                     `json:"received_at"`
	Headers           map[string]json.RawMessage `json:"headers"`
	PayloadBase64     string                     `json:"payload_base64"`
	SignatureVerified bool                       `json:"signature_verified"`
}

// storedCarrier is a carrier record ready for carrier_records.
type storedCarrier struct {
	source, receivedAt string
	verified           bool
	headers            map[string]string
	payload            string
	redacted           []string
	linkCut            bool
}

var urlish = regexp.MustCompile(`https?(?::|%3[aA])(?:\\?/|%2[fF]){2}[^\s"'<>]+`)

func hashOf(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// redactLinks replaces every share link in text whose hash is in hashes, in any of the
// forms a carrier might repeat it: as sent, JSON-escaped or URL-encoded.
func redactLinks(text string, hashes map[string]bool) (string, int) {
	if len(hashes) == zero {
		return text, zero
	}
	matches := urlish.FindAllStringIndex(text, -one)
	n := zero
	for i := len(matches) - one; i >= zero; i-- {
		start, end := matches[i][zero], matches[i][one]
		m := text[start:end]
		for e := len(m); e > zero; e-- {
			c := m[:e]
			if linkHashed(c, hashes) {
				text = text[:start] + linkRemoved + text[start+e:]
				n++
				break
			}
		}
	}
	return text, n
}

func linkHashed(c string, hashes map[string]bool) bool {
	if hashes[hashOf(c)] {
		return true
	}
	if strings.Contains(c, `\`) {
		var un string
		if json.Unmarshal([]byte(`"`+c+`"`), &un) == nil && hashes[hashOf(un)] {
			return true
		}
	}
	if strings.Contains(c, "%") {
		if un, err := url.QueryUnescape(c); err == nil && hashes[hashOf(un)] {
			return true
		}
	}
	return false
}

// scrubCarrier keeps the record as given except for credential headers and share links,
// which are taken out and named in redacted.
func scrubCarrier(raw json.RawMessage, hashes map[string]bool) (*storedCarrier, error) {
	if len(bytes.TrimSpace(raw)) == zero || string(bytes.TrimSpace(raw)) == "null" {
		return nil, nil
	}
	var rec carrierRecord
	if err := json.Unmarshal(raw, &rec); err != nil {
		// A record not in the contract's shape is still kept, as the JSON the provider sent.
		body, n := redactLinks(string(raw), hashes)
		st := &storedCarrier{source: "unreadable", headers: map[string]string{}, payload: base64.StdEncoding.EncodeToString([]byte(body)),
			redacted: []string{"The provider's carrier record wasn't in the contract's shape, so its JSON is kept here as the payload."}}
		if n > zero {
			st.redacted = append(st.redacted, "A file share link was taken out of the payload.")
			st.linkCut = true
		}
		return st, nil
	}
	st := &storedCarrier{source: rec.Source, receivedAt: rec.ReceivedAt, verified: rec.SignatureVerified, headers: map[string]string{}, payload: rec.PayloadBase64}
	names := make([]string, zero, len(rec.Headers))
	for k := range rec.Headers {
		names = append(names, k)
	}
	sort.Strings(names)
	for _, k := range names {
		v := rec.Headers[k]
		if contains(credentialHeaders, strings.ToLower(k)) {
			st.redacted = append(st.redacted, "The header "+strings.ToLower(k)+" was left out because it carries a credential.")
			continue
		}
		var s string
		if json.Unmarshal(v, &s) != nil {
			s = string(v)
		}
		clean, n := redactLinks(s, hashes)
		if n > zero {
			st.redacted = append(st.redacted, "A file share link was taken out of the header "+k+".")
			st.linkCut = true
		}
		st.headers[k] = clean
	}
	if body, err := base64.StdEncoding.DecodeString(rec.PayloadBase64); err == nil {
		clean, n := redactLinks(string(body), hashes)
		if n > zero {
			st.payload = base64.StdEncoding.EncodeToString([]byte(clean))
			st.redacted = append(st.redacted, "A file share link was taken out of the payload, so the carrier's signature no longer matches these bytes.")
			st.linkCut = true
		}
	} else if clean, n := redactLinks(rec.PayloadBase64, hashes); n > zero {
		st.payload = clean
		st.redacted = append(st.redacted, "A file share link was taken out of the payload.")
		st.linkCut = true
	}
	return st, nil
}

// linkHashes are the hashes of the share links a message was sent with.
func linkHashes(ctx context.Context, q dbQuery, msgID string) (map[string]bool, error) {
	rows, err := q.QueryContext(ctx, `SELECT sha256 FROM share_link_hashes WHERE message_id=$1`, msgID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var h string
		if err := rows.Scan(&h); err != nil {
			return nil, err
		}
		out[h] = true
	}
	return out, rows.Err()
}

// dbQuery is a database handle or a transaction that can also read rows.
type dbQuery interface {
	dbExec
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

// storeCarrier keeps one carrier record for a message. Nothing is stored for null. When a
// share link was taken out and the record came in a provider delivery (inboxID), the
// cleaned record goes back to processOne, which puts it in the raw delivery it holds.
func (s *Server) storeCarrier(ctx context.Context, q dbQuery, msgID, kind, statusEventID, inboxID string, raw json.RawMessage) error {
	hashes, err := linkHashes(ctx, q, msgID)
	if err != nil {
		return err
	}
	st, err := scrubCarrier(raw, hashes)
	if err != nil || st == nil {
		return err
	}
	headers, err := json.Marshal(st.headers)
	if err != nil {
		return err
	}
	_, err = q.ExecContext(ctx, `INSERT INTO carrier_records(id,created_at,message_id,status_event_id,kind,source,received_at,signature_verified,headers,payload_base64,redacted)
		VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11)`,
		ids.New(), s.now(), msgID, nullable(statusEventID), kind, st.source, st.receivedAt, st.verified, headers, st.payload, strings.Join(st.redacted, "\n"))
	if err != nil || !st.linkCut || inboxID == "" {
		return err
	}
	clean, err := json.Marshal(map[string]any{"source": st.source, "received_at": st.receivedAt, "headers": st.headers,
		"payload_base64": st.payload, "signature_verified": st.verified})
	if err != nil {
		return err
	}
	if h, ok := ctx.Value(cleanCarrierKey{}).(*cleanCarrier); ok {
		h.json = string(clean)
	}
	return nil
}

// cleanCarrierKey carries, from storeCarrier back to processOne, the cleaned carrier
// record that replaces the raw one in the inbox row processOne holds locked.
type cleanCarrierKey struct{}

type cleanCarrier struct{ json string }

// addStatus keeps one delivery status of a text in its history.
func (s *Server) addStatus(ctx context.Context, q dbExec, msgID, source, eventID, status, statusAt string, errCode, errText, cost, currency *string) (string, error) {
	id := ids.New()
	if strings.TrimSpace(statusAt) == "" {
		statusAt = s.now().Format(time.RFC3339Nano)
	}
	var c any
	if cost != nil && strings.TrimSpace(*cost) != "" {
		c = strings.TrimSpace(*cost)
	}
	_, err := q.ExecContext(ctx, `INSERT INTO status_events(id,created_at,message_id,source,event_id,status,status_at,error_code,error_text,cost,currency)
		VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10::numeric,$11)`, id, s.now(), msgID, source, eventID, status, statusAt, errCode, errText, c, currency)
	return id, err
}

// --- When a text is filed ---

// textFacts is what the record file of a text says about it.
type textFacts struct {
	ID, ConvID, Direction, Body, Status, Provider, ProviderMsgID string
	SentBy, SentByUser, SentByModule, CarrierAt                  string
	Created                                                      time.Time
	SentAt                                                       sql.NullTime
	MatterID, ContactID, Outside, NumberE164, NumberLabel        string
}

func (s *Server) loadFacts(ctx context.Context, msgID string) (textFacts, error) {
	var f textFacts
	err := s.c.DB.QueryRowContext(ctx, `SELECT m.id,m.conversation_id,m.direction,m.body,m.status,m.provider,COALESCE(m.provider_message_id,''),m.sent_by,
		COALESCE(m.sent_by_user_id,''),COALESCE(m.sent_by_module,''),COALESCE(m.received_at,''),m.created_at,m.sent_at,
		COALESCE(c.matter_id,''),COALESCE(c.contact_id,''),c.outside_e164,n.e164,n.label
		FROM messages m JOIN conversations c ON c.id=m.conversation_id JOIN numbers n ON n.id=c.number_id WHERE m.id=$1`, msgID).
		Scan(&f.ID, &f.ConvID, &f.Direction, &f.Body, &f.Status, &f.Provider, &f.ProviderMsgID, &f.SentBy, &f.SentByUser, &f.SentByModule,
			&f.CarrierAt, &f.Created, &f.SentAt, &f.MatterID, &f.ContactID, &f.Outside, &f.NumberE164, &f.NumberLabel)
	return f, err
}

// due says whether a text on a matter is ready to file: a received text once its pictures
// are fetched, a sent text once it has a final status or the wait in outbound_file_hours
// is over. A text that never reached the provider (held, cancelled, refused) isn't filed.
func (s *Server) due(ctx context.Context, f textFacts) (bool, error) {
	if f.MatterID == "" {
		return false, nil
	}
	if f.Direction == "in" {
		var pending int
		err := s.c.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM media WHERE message_id=$1 AND state='pending'`, f.ID).Scan(&pending)
		return pending == zero, err
	}
	if f.ProviderMsgID == "" {
		return false, nil
	}
	if finalStatus(f.Status) {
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
	ok, err := s.due(ctx, f)
	if err != nil || !ok {
		return err
	}
	if _, err := s.c.DB.ExecContext(ctx, `INSERT INTO record_files(id,created_at,updated_at,message_id,seq,kind,matter_id) VALUES($1,$2,$2,$3,$4,$5,$6)
		ON CONFLICT (message_id,seq) DO NOTHING`, ids.New(), s.now(), msgID, zero, recordText, f.MatterID); err != nil {
		return err
	}
	if f.Direction == "in" {
		// Pictures are filed first, so the text's record names the core file each became.
		s.fileStaged(ctx, tok, f.ConvID)
		var waiting int
		if err := s.c.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM media WHERE message_id=$1 AND state IN ('pending','staged')`, msgID).Scan(&waiting); err != nil {
			return err
		}
		if waiting > zero {
			reason := "Its pictures aren't filed yet. " + s.mediaReason(ctx, msgID)
			_, err := s.c.DB.ExecContext(ctx, `UPDATE record_files SET last_error=$2,updated_at=$3 WHERE message_id=$1 AND seq=$4 AND state='queued'`, msgID, strings.TrimSpace(reason), s.now(), zero)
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
	if err := s.c.DB.QueryRowContext(ctx, `SELECT kind,state,name,content,sha256,attempts,matter_id FROM record_files WHERE id=$1`, recID).
		Scan(&kind, &state, &name, &content, &sum, &attempts, &matter); err != nil {
		return err
	}
	if state != recordQueued {
		return nil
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
	if attempts > zero {
		// An earlier try may have reached the core before its answer was lost.
		if fileID, err = s.alreadyFiled(ctx, tok, matter, name, sum); err != nil {
			s.recordFailed(ctx, recID, err)
			return err
		}
	}
	if _, err := s.c.DB.ExecContext(ctx, `UPDATE record_files SET attempts=attempts+1,last_attempt_at=$2,updated_at=$2 WHERE id=$1`, recID, s.now()); err != nil {
		return err
	}
	if fileID == "" {
		if fileID, err = s.publishRecord(ctx, tok, "record:"+recID, matter, name, recordMediaType, origin, content); err != nil {
			s.recordFailed(ctx, recID, err)
			return err
		}
	}
	_, err = s.c.DB.ExecContext(ctx, `UPDATE record_files SET state='filed',file_id=$2,filed_at=$3,last_error='',updated_at=$3 WHERE id=$1 AND state='queued'`, recID, fileID, s.now())
	return err
}

// recordFailed keeps the reason a record isn't filed yet. It never holds a token or a link.
func (s *Server) recordFailed(ctx context.Context, recID string, cause error) {
	reason := filingReason(cause)
	s.c.Log.Printf("texting: record %s not filed yet: %s", recID, filingCode(cause))
	_, _ = s.c.DB.ExecContext(ctx, `UPDATE record_files SET last_error=$2,updated_at=$3 WHERE id=$1 AND state='queued'`, recID, reason, s.now())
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
	case code == "forbidden" || code == "not_found" || isRefused(err):
		return "Togavsu didn't let Texting file it on the matter, which happens on a walled matter. It's filed when someone who works on the matter opens this conversation."
	case code == "core_unavailable" || (errors.As(err, &ae) && ae.Status >= http.StatusInternalServerError):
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

// alreadyFiled finds a record file an earlier try put on the matter: the same name and
// the same bytes, and not already Texting's for another text or picture.
func (s *Server) alreadyFiled(ctx context.Context, tok, matter, name, sum string) (string, error) {
	rows, err := s.coreList(ctx, "/api/v1/files?matter_id="+url.QueryEscape(matter)+"&q="+url.QueryEscape(name), tok)
	if err != nil {
		return "", err
	}
	for _, raw := range rows {
		var f struct {
			ID     string `json:"id"`
			Name   string `json:"name"`
			Record bool   `json:"record"`
		}
		if err := json.Unmarshal(raw, &f); err != nil {
			return "", err
		}
		if f.Name != name || !f.Record {
			continue
		}
		var claimed int
		if err := s.c.DB.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM record_files WHERE file_id=$1)+(SELECT COUNT(*) FROM media WHERE file_id=$1)`, f.ID).Scan(&claimed); err != nil {
			return "", err
		}
		if claimed > zero {
			continue
		}
		var vs struct {
			Data []struct {
				SHA256 string `json:"sha256"`
			} `json:"data"`
		}
		if err := s.call(ctx, http.MethodGet, "/api/v1/files/"+url.PathEscape(f.ID)+"/versions", tok, nil, &vs); err != nil {
			return "", err
		}
		for _, v := range vs.Data {
			if v.SHA256 == sum {
				return f.ID, nil
			}
		}
	}
	return "", nil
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
	line := func(parts ...string) { b.WriteString(strings.Join(parts, "") + "\n") }
	line()
	line("Delivery status history", since)
	statuses, err := tx.QueryContext(ctx, `SELECT id,source,status,status_at,created_at,COALESCE(error_code,''),COALESCE(error_text,''),COALESCE(cost::text,''),COALESCE(currency,'')
		FROM status_events WHERE record_file_id=$1 ORDER BY created_at,id`, recID)
	if err != nil {
		return err
	}
	order := map[string]int{}
	n := zero
	for statuses.Next() {
		var id, src, st, at, code, text, cost, cur string
		var arrived time.Time
		if err := statuses.Scan(&id, &src, &st, &at, &arrived, &code, &text, &cost, &cur); err != nil {
			statuses.Close()
			return err
		}
		n++
		order[id] = n
		from := "from a status event from the provider"
		if src == statusFromSend {
			from = "from the provider's answer to the send"
		}
		costText := "none"
		if cost != "" {
			costText = trimCost(cost) + " " + orNone(cur)
		}
		line(itoa(n), ". ", st, ", status_at ", at, " (", from, ", reached Texting ", stamp(arrived, time.UTC), "). Error code: ", orNone(code),
			". Error text: ", orNone(text), ". Cost: ", costText, ".")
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
	line("Each carrier record below is copied as the provider passed it on. Credentials and file share links are never kept; where one was taken out, the record says so.")
	recs, err := tx.QueryContext(ctx, `SELECT kind,COALESCE(status_event_id,''),source,received_at,signature_verified,headers::text,payload_base64,redacted
		FROM carrier_records WHERE record_file_id=$1 ORDER BY created_at,id`, recID)
	if err != nil {
		return err
	}
	k := zero
	for recs.Next() {
		var kind, ev, src, at, headers, payload, redacted string
		var verified bool
		if err := recs.Scan(&kind, &ev, &src, &at, &verified, &headers, &payload, &redacted); err != nil {
			recs.Close()
			return err
		}
		k++
		line()
		what := "with the received text"
		switch kind {
		case carrierSend:
			what = "with the provider's answer to the send"
		case carrierStatus:
			what = "with a status event"
			if i, ok := order[ev]; ok {
				what = "with status " + itoa(i) + " above"
			}
		}
		line("Carrier record ", itoa(k), " (", what, ")")
		line("Source: ", src)
		line("Received at: ", orNone(at))
		line("Signature verified: ", map[bool]string{true: "yes", false: "no"}[verified])
		hs := map[string]string{}
		_ = json.Unmarshal([]byte(headers), &hs)
		keys := make([]string, zero, len(hs))
		for h := range hs {
			keys = append(keys, h)
		}
		sort.Strings(keys)
		if len(keys) == zero {
			line("Headers: none")
		} else {
			line("Headers:")
		}
		for _, h := range keys {
			line("  ", h, ": ", hs[h])
		}
		body, err := base64.StdEncoding.DecodeString(payload)
		if err == nil && utf8.Valid(body) {
			line("Payload, decoded as UTF-8 (", itoa(len(body)), " bytes), between the two marker lines:")
			line("=== start of payload ===")
			b.Write(body)
			if len(body) == zero || body[len(body)-one] != '\n' {
				b.WriteString("\n")
			}
		} else {
			line("Payload, base64 exactly as given (it isn't valid UTF-8 text), between the two marker lines:")
			line("=== start of payload ===")
			line(payload)
		}
		line("=== end of payload ===")
		for _, r := range strings.Split(redacted, "\n") {
			if r != "" {
				line("Taken out before filing: ", r)
			}
		}
	}
	recs.Close()
	if k == zero {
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
func (s *Server) fileDue(ctx context.Context) error {
	ctx = withSettingsCache(ctx)
	hours, err := s.fileHours(ctx)
	if err != nil {
		return err
	}
	rows, err := s.c.DB.QueryContext(ctx, `SELECT m.id FROM messages m JOIN conversations c ON c.id=m.conversation_id
		WHERE c.matter_id IS NOT NULL AND NOT EXISTS (SELECT 1 FROM record_files r WHERE r.message_id=m.id AND r.seq=0)
		AND ((m.direction='in' AND NOT EXISTS (SELECT 1 FROM media md WHERE md.message_id=m.id AND md.state='pending'))
		  OR (m.direction='out' AND m.provider_message_id IS NOT NULL AND (m.status IN ('delivered','failed','undelivered') OR COALESCE(m.sent_at,m.created_at) <= $1)))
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
// first; limit 0 means all of them.
func (s *Server) retryQueued(ctx context.Context, limit int) {
	ctx = withSettingsCache(ctx)
	q := `SELECT message_id FROM record_files WHERE state='queued' GROUP BY message_id ORDER BY MIN(COALESCE(last_attempt_at,created_at)),message_id`
	args := []any{}
	if limit > zero {
		q += ` LIMIT $1`
		args = append(args, limit)
	}
	rows, err := s.c.DB.QueryContext(ctx, q, args...)
	if err != nil {
		s.c.Log.Printf("texting: retry filing: %v", err)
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
		if err := s.fileMessage(ctx, "", id); err != nil {
			s.c.Log.Printf("texting: filing text %s waits: %s", id, filingCode(err))
		}
	}
}

// --- Once a day ---

// daily runs once a day: texts still on no matter after unlinked_text_days are deleted
// as spam, and every record that isn't filed yet is tried again.
func (s *Server) daily(ctx context.Context) error {
	now := s.now()
	var name string
	err := s.c.DB.QueryRowContext(ctx, `INSERT INTO job_runs(name,last_run_at) VALUES('daily',$1)
		ON CONFLICT (name) DO UPDATE SET last_run_at=EXCLUDED.last_run_at WHERE job_runs.last_run_at <= $2 OR job_runs.last_run_at > $1 RETURNING name`,
		now, now.Add(-oneDay)).Scan(&name)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	ctx = withSettingsCache(ctx)
	if err := s.deleteOldUnlinked(ctx); err != nil {
		s.c.Log.Printf("texting: unlinked text cleanup: %v", err)
	}
	s.retryQueued(ctx, zero)
	return nil
}

// --- Deleting spam ---

var errKeptAsRecord = conflict("kept_as_record", "This conversation is on a matter, so its texts are kept as records on the matter and can't be deleted.")

// deleteUnlinked deletes one message, or the whole conversation when msgID is "", but
// only while the conversation is on no matter. The conversation row is locked, so a link
// made at the same moment waits and then finds nothing, or wins and the delete is refused.
func (s *Server) deleteUnlinked(ctx context.Context, convID, msgID string) (int, error) {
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
	if msgID == "" {
		if _, err := tx.ExecContext(ctx, `DELETE FROM conversations WHERE id=$1 AND matter_id IS NULL`, convID); err != nil {
			return zero, err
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
		`DELETE FROM share_link_hashes WHERE message_id = ANY($1)`,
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
// unlinked_text_days after they arrived, and conversations left with no texts.
func (s *Server) deleteOldUnlinked(ctx context.Context) error {
	values, _, err := s.settings(ctx)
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
