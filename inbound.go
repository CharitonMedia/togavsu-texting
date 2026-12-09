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
}

// onReceived files one inbound text: number, conversation, message, keywords and consent,
// unread count, pictures and the timeline event. A repeat delivery writes nothing.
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
	now := s.now()
	numberID, err := s.ensureNumber(ctx, it.Sender, in.ProviderNumberID, to)
	if err != nil {
		return err
	}
	conv, created, err := s.ensureConversation(ctx, numberID, from)
	if err != nil {
		return err
	}
	if created {
		if err := s.matchConversation(ctx, conv); err != nil {
			return err
		}
	}
	msgID := ids.New()
	res, err := s.c.DB.ExecContext(ctx, `INSERT INTO messages(id,created_at,updated_at,conversation_id,direction,body,kind,provider,provider_message_id,status,sent_by,received_at,timeline_state)
		VALUES($1,$2,$2,$3,'in',$4,'message',$5,$6,'received','contact',$7,'pending') ON CONFLICT (provider,provider_message_id) DO NOTHING`,
		msgID, now, conv, in.Body, it.Sender, in.ProviderMsgID, in.ReceivedAt)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == int64(zero) {
		return nil
	}
	if _, err := s.c.DB.ExecContext(ctx, `UPDATE conversations SET unread_count=unread_count+1,last_message_at=$2,updated_at=$2,
		state=CASE WHEN state='done' THEN CASE WHEN matter_id IS NULL THEN 'triage' ELSE 'open' END ELSE state END WHERE id=$1`, conv, now); err != nil {
		return err
	}
	for _, ref := range in.MediaRefs {
		if strings.TrimSpace(ref) == "" {
			continue
		}
		if _, err := s.c.DB.ExecContext(ctx, `INSERT INTO media(id,created_at,updated_at,message_id,direction,provider_media_ref,state) VALUES($1,$2,$2,$3,'in',$4,'pending')`,
			ids.New(), now, msgID, ref); err != nil {
			return err
		}
	}
	if err := s.recountUsage(ctx, now); err != nil {
		return err
	}
	if err := s.handleKeywords(ctx, conv, from, in.Body); err != nil {
		return err
	}
	if err := s.fetchMedia(ctx, msgID, it.Sender); err != nil {
		s.c.Log.Printf("texting: pictures for message %s: %v", msgID, err)
	}
	s.writeTimeline(ctx, "", msgID)
	s.notifyIn(ctx, conv)
	return nil
}

// notifyIn tells the person who handles the conversation that a client texted: its
// assignee, or the user whose number it came to. A shared, unassigned conversation shows
// in the inbox and the widget instead. The core drops anyone outside a matter's wall.
func (s *Server) notifyIn(ctx context.Context, conv string) {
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
	if err := s.call(withRequestID(ctx, "notify:"+conv+":"+s.now().Format(time.RFC3339Nano)), http.MethodPost, "/api/v1/notifications", "", body, nil); err != nil {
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

func (s *Server) ensureConversation(ctx context.Context, numberID, outside string) (string, bool, error) {
	newID := ids.New()
	var id string
	err := s.c.DB.QueryRowContext(ctx, `INSERT INTO conversations(id,created_at,updated_at,number_id,outside_e164,state)
		VALUES($1,$2,$2,$3,$4,'triage') ON CONFLICT (number_id,outside_e164) DO UPDATE SET updated_at=conversations.updated_at RETURNING id`,
		newID, s.now(), numberID, outside).Scan(&id)
	return id, id == newID, err
}

// matchConversation is the phone module's rule from Unified: when exactly one contact
// holds the number and that contact has exactly one open or on-hold matter, the
// conversation goes to that matter. Anything else goes to triage.
func (s *Server) matchConversation(ctx context.Context, conv string) error {
	var outside string
	if err := s.c.DB.QueryRowContext(ctx, `SELECT outside_e164 FROM conversations WHERE id=$1`, conv).Scan(&outside); err != nil {
		return err
	}
	contacts, err := s.contactsByPhone(ctx, "", outside)
	if err != nil {
		return err
	}
	if len(contacts) != one {
		return nil
	}
	matters, incomplete, err := s.openMatters(ctx, "", contacts[zero])
	if err != nil {
		return err
	}
	if len(matters) == one && !incomplete {
		_, err = s.c.DB.ExecContext(ctx, `UPDATE conversations SET contact_id=$2,matter_id=$3,state='open',linked_by='matcher',updated_at=$4 WHERE id=$1`,
			conv, contacts[zero], matters[zero].ID, s.now())
		return err
	}
	_, err = s.c.DB.ExecContext(ctx, `UPDATE conversations SET contact_id=$2,updated_at=$3 WHERE id=$1`, conv, contacts[zero], s.now())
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

func (s *Server) handleKeywords(ctx context.Context, conv, from, body string) error {
	values, _, err := s.settings(ctx)
	if err != nil {
		return err
	}
	word := keyword(body)
	state, err := s.consentState(ctx, from)
	if err != nil {
		return err
	}
	switch {
	case contains(stopWords, word):
		if state == consentOptedOut {
			return nil
		}
		if err := s.setConsent(ctx, from, consentOptedOut, sourceKeyword, "", "", "Texted "+word); err != nil {
			return err
		}
		return s.autoReply(ctx, conv, values["stop_reply"])
	case contains(startWords, word):
		if err := s.setConsent(ctx, from, consentOptedIn, sourceKeyword, "", "", "Texted "+word); err != nil {
			return err
		}
		return s.autoReply(ctx, conv, values["start_reply"])
	case contains(helpWords, word):
		return s.autoReply(ctx, conv, values["help_reply"])
	}
	if state == consentNone && on(values, "inbound_counts_as_consent") {
		return s.setConsent(ctx, from, consentOptedIn, sourceInbound, "", "", "The client texted the firm first")
	}
	return nil
}

func (s *Server) consentState(ctx context.Context, e164 string) (string, error) {
	var state string
	err := s.c.DB.QueryRowContext(ctx, `SELECT state FROM consent WHERE e164=$1`, e164).Scan(&state)
	if err == sql.ErrNoRows {
		return consentNone, nil
	}
	return state, err
}

func (s *Server) setConsent(ctx context.Context, e164, state, source, userID, module, how string) error {
	now := s.now()
	var uid, mod any
	if userID != "" {
		uid = userID
	}
	if module != "" {
		mod = module
	}
	if _, err := s.c.DB.ExecContext(ctx, `INSERT INTO consent(e164,state,source,recorded_by_user_id,recorded_by_module,how,at) VALUES($1,$2,$3,$4,$5,$6,$7)
		ON CONFLICT (e164) DO UPDATE SET state=EXCLUDED.state,source=EXCLUDED.source,recorded_by_user_id=EXCLUDED.recorded_by_user_id,
		recorded_by_module=EXCLUDED.recorded_by_module,how=EXCLUDED.how,at=EXCLUDED.at`, e164, state, source, uid, mod, how, now); err != nil {
		return err
	}
	_, err := s.c.DB.ExecContext(ctx, `INSERT INTO consent_history(id,e164,state,source,recorded_by_user_id,recorded_by_module,how,at) VALUES($1,$2,$3,$4,$5,$6,$7,$8)`,
		ids.New(), e164, state, source, uid, mod, how, now)
	return err
}

type statusUpdate struct {
	ProviderMsgID string  `json:"provider_message_id"`
	Status        string  `json:"status"`
	ErrorCode     *string `json:"error_code"`
	ErrorText     *string `json:"error_text"`
	Cost          *string `json:"cost"`
	Currency      *string `json:"currency"`
}

// onStatus records a provider's delivery status and cost, then recounts the month.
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
	var cost any
	if in.Cost != nil && strings.TrimSpace(*in.Cost) != "" {
		cost = strings.TrimSpace(*in.Cost)
	}
	var created sql.NullTime
	err := s.c.DB.QueryRowContext(ctx, `UPDATE messages SET status=$3,error_code=COALESCE($4,error_code),error_text=COALESCE($5,error_text),
		cost=COALESCE($6::numeric,cost),currency=COALESCE($7,currency),updated_at=$8 WHERE provider=$1 AND provider_message_id=$2 RETURNING created_at`,
		it.Sender, in.ProviderMsgID, in.Status, in.ErrorCode, in.ErrorText, cost, in.Currency, s.now()).Scan(&created)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	return s.recountUsage(ctx, created.Time)
}

// recountUsage recomputes the month's counts and cost from the messages themselves, so a
// repeated or late status never counts twice.
func (s *Server) recountUsage(ctx context.Context, at interface{ Format(string) string }) error {
	_, err := s.c.DB.ExecContext(ctx, `
		WITH m AS (
		  SELECT date_trunc('month', created_at AT TIME ZONE 'UTC')::date AS month, provider,
		    count(*) FILTER (WHERE direction='out' AND status IN ('queued','sent','delivered','failed','undelivered')) AS out_n,
		    count(*) FILTER (WHERE direction='in') AS in_n,
		    sum(cost) AS cost, COALESCE(max(currency),'') AS currency
		  FROM messages WHERE date_trunc('month', created_at AT TIME ZONE 'UTC') = date_trunc('month', $1::timestamptz AT TIME ZONE 'UTC')
		  GROUP BY 1,2)
		INSERT INTO monthly_usage(month,provider,messages_out,messages_in,cost,currency,updated_at)
		SELECT month,provider,out_n,in_n,cost,currency,now() FROM m
		ON CONFLICT (month,provider) DO UPDATE SET messages_out=EXCLUDED.messages_out,messages_in=EXCLUDED.messages_in,
		  cost=EXCLUDED.cost,currency=EXCLUDED.currency,updated_at=EXCLUDED.updated_at`, at.Format("2006-01-02T15:04:05Z07:00"))
	return err
}
