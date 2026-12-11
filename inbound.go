package texting

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/CharitonMedia/togavsu-texting/internal/ids"
)

type receivedText struct {
	Provider         string   `json:"provider"`
	ProviderMsgID    string   `json:"provider_message_id"`
	ProviderNumberID string   `json:"provider_number_id"`
	From             string   `json:"from_e164"`
	To               string   `json:"to_e164"`
	Body             string   `json:"body"`
	MediaRefs        []string `json:"media_refs"`
	ReceivedAt       string   `json:"received_at"`
	// CarrierRecord is the carrier's webhook as the provider received it; missing means null.
	CarrierRecord json.RawMessage `json:"carrier_record"`
}

// onReceived files one inbound text: number, conversation, message, keywords and consent,
// unread count, pictures and the timeline event. The message, its consent change and the
// keyword reply it owes are written in one transaction, and the follow-up work stays
// pending on the message until it all succeeds, so a retried delivery finishes the work a
// failure interrupted and a repeat of a finished one writes nothing.
func (s *Server) onReceived(ctx context.Context, it inboxItem) error {
	var in receivedText
	if err := json.Unmarshal(it.Payload, &in); err != nil {
		return err
	}
	if in.Provider != "" && in.Provider != it.Sender {
		s.c.Log.Printf("texting: dropped message.received %s: provider field differs from the verified sender", it.EventID)
		return nil
	}
	from, to := normalizeE164(in.From), normalizeE164(in.To)
	if in.ProviderMsgID == "" || in.ProviderNumberID == "" || !validE164(from) {
		return unprocessable("message.received needs provider_message_id, provider_number_id and from_e164")
	}
	// Settings decide the consent change, so they are read before anything is written.
	values, _, err := s.settings(ctx)
	if err != nil {
		return err
	}
	numberID, err := s.ensureNumber(ctx, it.Sender, in.ProviderNumberID, to)
	if err != nil {
		return err
	}
	conv, _, err := s.ensureConversation(ctx, numberID, from, true)
	if err != nil {
		return err
	}
	msgID, err := s.fileInbound(ctx, conv, from, it.Sender, in, values)
	if err != nil || msgID == "" {
		return err
	}
	return s.finishInbound(ctx, conv, msgID, it.Sender)
}

// fileInbound writes the message, its pictures, the unread count, the consent change and
// the keyword reply it owes, all or nothing. It returns the message id while follow-up
// work is pending, and "" when a repeat delivery finds the work done.
func (s *Server) fileInbound(ctx context.Context, conv, from, provider string, in receivedText, values map[string]string) (string, error) {
	now := s.now()
	tx, err := s.c.DB.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	var msgID string
	err = tx.QueryRowContext(ctx, `INSERT INTO messages(id,created_at,updated_at,conversation_id,direction,body,kind,provider,provider_message_id,status,sent_by,received_at,timeline_state,inbound_work,
		firm_e164,firm_label)
		VALUES($1,$2,$2,$3,'in',$4,'message',$5,$6,'received','contact',$7,'pending','pending',`+firmNumberCopy+`) ON CONFLICT (provider,provider_message_id) DO NOTHING RETURNING id`,
		ids.New(), now, conv, in.Body, provider, in.ProviderMsgID, in.ReceivedAt).Scan(&msgID)
	if errors.Is(err, sql.ErrNoRows) {
		var work string
		if err := tx.QueryRowContext(ctx, `SELECT id,inbound_work FROM messages WHERE provider=$1 AND provider_message_id=$2`, provider, in.ProviderMsgID).Scan(&msgID, &work); err != nil {
			return "", err
		}
		if work != inboundPending {
			return "", nil
		}
		return msgID, tx.Commit()
	}
	if err != nil {
		return "", err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE conversations SET unread_count=unread_count+1,last_message_at=$2,updated_at=$2,
		state=CASE WHEN state='done' THEN CASE WHEN matter_id IS NULL THEN 'triage' ELSE 'open' END ELSE state END WHERE id=$1`, conv, now); err != nil {
		return "", err
	}
	if err := s.storeCarrier(ctx, tx, msgID, carrierReceived, "", in.CarrierRecord); err != nil {
		return "", err
	}
	for _, ref := range in.MediaRefs {
		if strings.TrimSpace(ref) == "" {
			continue
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO media(id,created_at,updated_at,message_id,direction,provider_media_ref,state) VALUES($1,$2,$2,$3,'in',$4,'pending')`,
			ids.New(), now, msgID, ref); err != nil {
			return "", err
		}
	}
	owed, err := s.applyKeyword(ctx, tx, from, in.Body, values)
	if err != nil {
		return "", err
	}
	if owed != "" {
		if _, err := tx.ExecContext(ctx, `UPDATE messages SET reply_owed=$2 WHERE id=$1`, msgID, owed); err != nil {
			return "", err
		}
	}
	return msgID, tx.Commit()
}

// applyKeyword records the consent change a carrier keyword or a first text makes and
// returns the reply it owes: stop, start, help or "".
func (s *Server) applyKeyword(ctx context.Context, q dbExec, from, body string, values map[string]string) (string, error) {
	word := keyword(body)
	state, err := consentStateQ(ctx, q, from)
	if err != nil {
		return "", err
	}
	switch {
	case contains(stopWords, word):
		if state == consentOptedOut {
			return "", nil
		}
		return replyStop, s.setConsentQ(ctx, q, from, consentOptedOut, sourceKeyword, "", "", "Texted "+word)
	case contains(startWords, word):
		return replyStart, s.setConsentQ(ctx, q, from, consentOptedIn, sourceKeyword, "", "", "Texted "+word)
	case contains(helpWords, word):
		return replyHelp, nil
	}
	if state == consentNone && on(values, "inbound_counts_as_consent") {
		return "", s.setConsentQ(ctx, q, from, consentOptedIn, sourceInbound, "", "", "The client texted the firm first")
	}
	return "", nil
}

// finishInbound does the follow-up work of one inbound text. Each step is safe to repeat:
// the month is recounted, the matcher runs only until it has finished once, the owed reply
// is sent under a key tied to this message, only pending pictures are fetched, the
// timeline event is written once and the notice carries a stable request id.
func (s *Server) finishInbound(ctx context.Context, conv, msgID, provider string) error {
	var created time.Time
	var owed string
	if err := s.c.DB.QueryRowContext(ctx, `SELECT created_at,reply_owed FROM messages WHERE id=$1`, msgID).Scan(&created, &owed); err != nil {
		return err
	}
	if err := s.recountUsage(ctx, created); err != nil {
		return err
	}
	var matched bool
	if err := s.c.DB.QueryRowContext(ctx, `SELECT matcher_done FROM conversations WHERE id=$1`, conv).Scan(&matched); err != nil {
		return err
	}
	if !matched {
		if err := s.matchConversation(ctx, conv); err != nil {
			return err
		}
	}
	if owed != "" {
		values, _, err := s.settings(ctx)
		if err != nil {
			return err
		}
		if err := s.autoReply(ctx, conv, values[owed+"_reply"], "auto:"+msgID); err != nil {
			return err
		}
		if _, err := s.c.DB.ExecContext(ctx, `UPDATE messages SET reply_owed='' WHERE id=$1`, msgID); err != nil {
			return err
		}
	}
	if err := s.fetchMedia(ctx, msgID, provider); err != nil {
		return err
	}
	// The text is filed on its matter as a record now that its pictures are in. A filing
	// that fails stays queued with its reason and is tried again; it doesn't hold up the rest.
	if err := s.fileMessage(ctx, "", msgID); err != nil {
		s.c.Log.Printf("texting: filing text %s waits: %s", msgID, filingCode(err))
	}
	s.writeTimeline(ctx, "", msgID)
	s.notifyIn(ctx, conv, msgID)
	_, err := s.c.DB.ExecContext(ctx, `UPDATE messages SET inbound_work='done' WHERE id=$1`, msgID)
	return err
}

// notifyIn tells the person who handles the conversation that a client texted: its
// assignee, or the user whose number it came to. A shared, unassigned conversation shows
// in the inbox and the widget instead. The core drops anyone outside a matter's wall.
func (s *Server) notifyIn(ctx context.Context, conv, msgID string) {
	c, err := s.loadConv(ctx, conv)
	if err != nil {
		s.c.Log.Printf("texting: notify %s: %v", conv, err)
		return
	}
	user := c.Assigned
	if user == "" {
		user = c.NumberUser
	}
	if user == "" || c.State == stateNotClient {
		return
	}
	body := map[string]any{"kind": ID + "." + notifyMessageIn, "title": "New text from " + displayPhone(c.Outside),
		"link": "/modules/" + ID + "/", "user_id": user}
	if c.MatterID != "" {
		body["matter_id"] = c.MatterID
	}
	if err := s.call(withRequestID(ctx, "notify:"+msgID), http.MethodPost, "/api/v1/notifications", "", body, nil); err != nil {
		s.c.Log.Printf("texting: notify %s: %v", conv, err)
	}
}

func (s *Server) ensureNumber(ctx context.Context, provider, providerNumberID, e164 string) (string, error) {
	now := s.now()
	var id string
	err := s.c.DB.QueryRowContext(ctx, `INSERT INTO numbers(id,created_at,updated_at,provider,provider_number_id,e164,shared)
		VALUES($1,$2,$2,$3,$4,$5,true) ON CONFLICT (provider,provider_number_id) DO UPDATE SET updated_at=numbers.updated_at RETURNING id`,
		ids.New(), now, provider, providerNumberID, e164).Scan(&id)
	return id, err
}

// ensureConversation finds or opens the conversation. A conversation an inbound text
// opens waits for the matcher; one a send opens is linked by the send.
func (s *Server) ensureConversation(ctx context.Context, numberID, outside string, inbound bool) (string, bool, error) {
	newID := ids.New()
	var id string
	err := s.c.DB.QueryRowContext(ctx, `INSERT INTO conversations(id,created_at,updated_at,number_id,outside_e164,state,matcher_done)
		VALUES($1,$2,$2,$3,$4,'triage',$5) ON CONFLICT (number_id,outside_e164) DO UPDATE SET updated_at=conversations.updated_at RETURNING id`,
		newID, s.now(), numberID, outside, !inbound).Scan(&id)
	return id, id == newID, err
}

// matchConversation is the phone module's rule from Unified: when exactly one contact
// holds the number and that contact has exactly one open or on-hold matter, the
// conversation goes to that matter. Anything else goes to triage, as does a contact the
// core says is a party on a matter walled from Texting (has_hidden_matters). Matters the core
// refused to show the matcher are kept on the conversation, so triage shows it only to
// people who can read each of them. A link staff made in the meantime is kept.
func (s *Server) matchConversation(ctx context.Context, conv string) error {
	var outside string
	if err := s.c.DB.QueryRowContext(ctx, `SELECT outside_e164 FROM conversations WHERE id=$1`, conv).Scan(&outside); err != nil {
		return err
	}
	contacts, err := s.lookupPhone(ctx, outside)
	if err != nil {
		return err
	}
	if len(contacts) != one {
		_, err = s.c.DB.ExecContext(ctx, `UPDATE conversations SET matcher_done=true WHERE id=$1`, conv)
		return err
	}
	contact := contacts[zero]
	matters, refused, err := s.openMatters(ctx, "", contact.ID)
	if err != nil {
		return err
	}
	// A contact who is a party on a matter walled from Texting (has_hidden_matters) may be
	// texting about that work, so the text is never filed on the one matter Texting can
	// see: it waits in triage under the contact for a person to assign.
	if len(matters) == one && len(refused) == zero && !contact.Hidden {
		_, err = s.c.DB.ExecContext(ctx, `UPDATE conversations SET contact_id=$2,matter_id=$3,state='open',linked_by='matcher',matcher_done=true,updated_at=$4
			WHERE id=$1 AND matter_id IS NULL AND linked_by='none'`, conv, contact.ID, matters[zero].ID, s.now())
		if err != nil {
			return err
		}
	}
	_, err = s.c.DB.ExecContext(ctx, `UPDATE conversations SET contact_id=COALESCE(contact_id,$2),hidden_matter_ids=string_to_array($3,','),matcher_done=true,updated_at=$4 WHERE id=$1`,
		conv, contact.ID, strings.Join(refused, ","), s.now())
	return err
}

// keyword returns the carrier keyword a message is, alone and in any case.
func keyword(body string) string {
	w := strings.ToUpper(strings.Trim(strings.TrimSpace(body), ".!"))
	for _, list := range [][]string{stopWords, startWords, helpWords} {
		if contains(list, w) {
			return w
		}
	}
	return ""
}

// dbExec is a database handle or a transaction.
type dbExec interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func (s *Server) consentState(ctx context.Context, e164 string) (string, error) {
	return consentStateQ(ctx, s.c.DB, e164)
}

func consentStateQ(ctx context.Context, q dbExec, e164 string) (string, error) {
	var state string
	err := q.QueryRowContext(ctx, `SELECT state FROM consent WHERE e164=$1`, e164).Scan(&state)
	if err == sql.ErrNoRows {
		return consentNone, nil
	}
	return state, err
}

func (s *Server) setConsent(ctx context.Context, e164, state, source, userID, module, how string) error {
	return s.setConsentQ(ctx, s.c.DB, e164, state, source, userID, module, how)
}

func (s *Server) setConsentQ(ctx context.Context, q dbExec, e164, state, source, userID, module, how string) error {
	now := s.now()
	var uid, mod any
	if userID != "" {
		uid = userID
	}
	if module != "" {
		mod = module
	}
	if _, err := q.ExecContext(ctx, `INSERT INTO consent(e164,state,source,recorded_by_user_id,recorded_by_module,how,at) VALUES($1,$2,$3,$4,$5,$6,$7)
		ON CONFLICT (e164) DO UPDATE SET state=EXCLUDED.state,source=EXCLUDED.source,recorded_by_user_id=EXCLUDED.recorded_by_user_id,
		recorded_by_module=EXCLUDED.recorded_by_module,how=EXCLUDED.how,at=EXCLUDED.at`, e164, state, source, uid, mod, how, now); err != nil {
		return err
	}
	_, err := q.ExecContext(ctx, `INSERT INTO consent_history(id,e164,state,source,recorded_by_user_id,recorded_by_module,how,at) VALUES($1,$2,$3,$4,$5,$6,$7,$8)`,
		ids.New(), e164, state, source, uid, mod, how, now)
	return err
}

type statusUpdate struct {
	ProviderMsgID string  `json:"provider_message_id"`
	Status        string  `json:"status"`
	StatusAt      *string `json:"status_at"`
	ErrorCode     *string `json:"error_code"`
	ErrorText     *string `json:"error_text"`
	Cost          *string `json:"cost"`
	Currency      *string `json:"currency"`
	// CarrierRecord is the carrier's status webhook; missing means null.
	CarrierRecord json.RawMessage `json:"carrier_record"`
}

// onStatus records a provider's delivery status and cost, then recounts the month. Every
// status is kept in the text's history with its carrier record, and a text on a matter is
// filed, or gets a status update record, once it is due. A status never removes a text.
// A status for a provider message id Texting doesn't hold yet (it came before the send
// answer was stored) is kept and joins the text's history when the answer is stored. A
// delivery worked a second time adds nothing.
func (s *Server) onStatus(ctx context.Context, it inboxItem) error {
	var in statusUpdate
	if err := json.Unmarshal(it.Payload, &in); err != nil {
		return err
	}
	switch in.Status {
	case statusQueued, statusSent, statusDelivered, statusFailed, statusUndeliver:
	default:
		return unprocessable("message.status has an unknown status")
	}
	if strings.TrimSpace(in.ProviderMsgID) == "" {
		return unprocessable("message.status needs provider_message_id")
	}
	tx, err := s.c.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := lockProviderMessage(ctx, tx, it.Sender, in.ProviderMsgID); err != nil {
		return err
	}
	var msgID string
	var created time.Time
	err = tx.QueryRowContext(ctx, `SELECT id,created_at FROM messages WHERE provider=$1 AND provider_message_id=$2 FOR UPDATE`, it.Sender, in.ProviderMsgID).Scan(&msgID, &created)
	if errors.Is(err, sql.ErrNoRows) {
		if _, err := tx.ExecContext(ctx, `INSERT INTO early_statuses(id,created_at,provider,provider_message_id,event_id,payload) VALUES($1,$2,$3,$4,$5,$6)
			ON CONFLICT (provider,event_id) WHERE event_id<>'' DO NOTHING`, ids.New(), s.now(), it.Sender, in.ProviderMsgID, it.EventID, string(it.Payload)); err != nil {
			return err
		}
		s.c.Log.Printf("texting: message.status %s waits for the send answer of its text", it.EventID)
		return tx.Commit()
	}
	if err != nil {
		return err
	}
	if _, err := s.applyStatus(ctx, tx, msgID, it.EventID, in, s.now()); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if err := s.fileMessage(ctx, "", msgID); err != nil {
		s.c.Log.Printf("texting: filing text %s waits: %s", msgID, filingCode(err))
	}
	return s.recountUsage(ctx, created)
}

// lockProviderMessage serializes the work on one provider message id: a status that
// arrives as the send answer is stored either finds the text or is kept for it, never
// neither.
func lockProviderMessage(ctx context.Context, tx *sql.Tx, provider, providerMsgID string) error {
	_, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtext('texting.provider_message:'||$1||':'||$2))`, provider, providerMsgID)
	return err
}

// applyStatus adds one message.status to a text: its history, its current status, error
// and cost, and its carrier record. A status already in the history changes nothing, so a
// replayed delivery never adds a second status or carrier record.
func (s *Server) applyStatus(ctx context.Context, tx *sql.Tx, msgID, eventID string, in statusUpdate, arrived time.Time) (bool, error) {
	statusAt := ""
	if in.StatusAt != nil {
		statusAt = strings.TrimSpace(*in.StatusAt)
	}
	evID, added, err := s.addStatus(ctx, tx, msgID, statusFromEvent, eventID, in.Status, statusAt, arrived, in.ErrorCode, in.ErrorText, in.Cost, in.Currency)
	if err != nil || !added {
		return false, err
	}
	var cost any
	if in.Cost != nil && strings.TrimSpace(*in.Cost) != "" {
		cost = strings.TrimSpace(*in.Cost)
	}
	// A late or out-of-order status that isn't final (queued, sent) never replaces a final
	// one (delivered, failed, undelivered); the full order stays in status_events.
	if _, err := tx.ExecContext(ctx, `UPDATE messages SET status=CASE WHEN status IN ('delivered','failed','undelivered') AND $2 NOT IN ('delivered','failed','undelivered') THEN status ELSE $2 END,
		error_code=COALESCE($3,error_code),error_text=COALESCE($4,error_text),
		cost=COALESCE($5::numeric,cost),currency=COALESCE($6,currency),updated_at=$7 WHERE id=$1`,
		msgID, in.Status, in.ErrorCode, in.ErrorText, cost, in.Currency, s.now()); err != nil {
		return false, err
	}
	marks, err := sentLinkMarks(ctx, tx, msgID)
	if err != nil {
		return false, err
	}
	if holdsMarkedLink(in.CarrierRecord, marks) {
		// As with the send answer: a filed record can never change, and a share link
		// opens the client's file, so a record that still holds one isn't kept.
		s.c.Log.Printf("texting: message.status %s: the provider's carrier record held a share link Texting sent, so it is stored as null", eventID)
		if _, err := tx.ExecContext(ctx, `UPDATE status_events SET carrier_note=$2 WHERE id=$1`, evID, carrierWithheld); err != nil {
			return false, err
		}
		return true, nil
	}
	return true, s.storeCarrier(ctx, tx, msgID, carrierStatus, evID, in.CarrierRecord)
}

// applyEarly adds the statuses that came before the send answer stored the provider
// message id, oldest first, each with the time it reached Texting. The caller holds the
// provider message lock.
func (s *Server) applyEarly(ctx context.Context, tx *sql.Tx, msgID, provider, providerMsgID string) error {
	rows, err := tx.QueryContext(ctx, `SELECT id,created_at,event_id,payload FROM early_statuses WHERE provider=$1 AND provider_message_id=$2 ORDER BY created_at,id`, provider, providerMsgID)
	if err != nil {
		return err
	}
	type early struct {
		id, event, payload string
		at                 time.Time
	}
	list := []early{}
	for rows.Next() {
		var e early
		if err := rows.Scan(&e.id, &e.at, &e.event, &e.payload); err != nil {
			rows.Close()
			return err
		}
		list = append(list, e)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, e := range list {
		var in statusUpdate
		if err := json.Unmarshal([]byte(e.payload), &in); err != nil {
			return err
		}
		if _, err := s.applyStatus(ctx, tx, msgID, e.event, in, e.at); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM early_statuses WHERE id=$1`, e.id); err != nil {
			return err
		}
	}
	return nil
}

// recountUsage recomputes the month's counts and cost from the messages themselves, so a
// repeated or late status never counts twice. The month is the firm's calendar month, and
// each currency gets its own row, so costs in different currencies are never added
// together. A text with no cost reported joins the month's only currency, or a row with
// no currency when the month has none or several.
func (s *Server) recountUsage(ctx context.Context, at time.Time) error {
	_, loc, err := s.firm(ctx)
	if err != nil {
		return err
	}
	local := at.In(loc)
	start := time.Date(local.Year(), local.Month(), one, zero, zero, zero, zero, loc)
	end := start.AddDate(zero, one, zero)
	month := start.Format(time.DateOnly)
	tx, err := s.c.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// One recount at a time, so two never race to rewrite the same month.
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtext('texting.monthly_usage'))`); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM monthly_usage WHERE month=$1::date`, month); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `
		WITH b AS (
		  SELECT provider, direction, status, cost, NULLIF(currency,'') AS currency
		  FROM messages WHERE created_at >= $2 AND created_at < $3),
		sole AS (
		  SELECT provider, CASE WHEN count(DISTINCT currency) = 1 THEN max(currency) END AS currency FROM b GROUP BY provider),
		m AS (
		  SELECT b.provider, COALESCE(b.currency, sole.currency, '') AS currency,
		    count(*) FILTER (WHERE b.direction='out' AND b.status IN ('queued','sent','delivered','failed','undelivered')) AS out_n,
		    count(*) FILTER (WHERE b.direction='in') AS in_n,
		    sum(b.cost) AS cost
		  FROM b JOIN sole ON sole.provider=b.provider GROUP BY 1,2)
		INSERT INTO monthly_usage(month,provider,messages_out,messages_in,cost,currency,updated_at)
		SELECT $1::date,provider,out_n,in_n,cost,currency,now() FROM m`, month, start, end); err != nil {
		return err
	}
	return tx.Commit()
}
