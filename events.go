package texting

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/CharitonMedia/togavsu-texting/internal/ids"
	"github.com/CharitonMedia/togavsu/pkg/modulekit"
)

// inboxItem is one signed delivery in the shape the processor works.
type inboxItem struct {
	ID         string
	EventID    string
	Sender     string
	Contract   string
	Action     string
	RecordType string
	RecordID   string
	Payload    json.RawMessage
}

func (s *Server) skew() (time.Duration, error) {
	n := s.c.SkewSeconds
	if n < one {
		n = webhookSkewSeconds
	}
	return time.ParseDuration(strconv.Itoa(n) + "s")
}

// events stores every verified delivery in the inbox before any work, as Unified's
// receiver did; the processor works it within 15 seconds.
func (s *Server) events(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, int64(maxBodyBytes)))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"code": "unreadable", "message": "The delivery couldn't be read."})
		return
	}
	// The signature's freshness is checked against the wall clock; Config.Now is the
	// business clock reminders and quiet hours use.
	tol, err := s.skew()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"code": "internal", "message": "The clock tolerance is broken."})
		return
	}
	sender, err := modulekit.VerifyWebhookSender(s.c.WebhookSecret, r.Header, body, time.Now(), tol)
	if err != nil {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"code": "bad_signature", "message": "The delivery's signature doesn't verify."})
		return
	}
	item, err := parseDelivery(body)
	if err != nil {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"code": "validation_failed", "message": err.Error()})
		return
	}
	item.Sender = sender
	if item.Contract != "" {
		if item.Contract != contractProvider || sender == "core" {
			writeJSON(w, http.StatusForbidden, map[string]string{"code": "forbidden", "message": "Texting takes contract events only from linked sms.provider.v1 providers."})
			return
		}
		linked, err := s.providersLinked(r.Context())
		if err != nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"code": "unavailable", "message": "Texting couldn't check the provider's link. The core will try again."})
			return
		}
		if !contains(linked, sender) {
			s.c.Log.Printf("texting: dropped event %s from unlinked sender %s", item.EventID, sender)
			writeJSON(w, http.StatusForbidden, map[string]string{"code": "forbidden", "message": "The sender isn't a linked texting provider."})
			return
		}
	} else if sender != "core" {
		writeJSON(w, http.StatusForbidden, map[string]string{"code": "forbidden", "message": "Core events come only from the core."})
		return
	}
	status, err := s.store(r.Context(), item)
	if err != nil {
		s.c.Log.Printf("texting: store event %s: %v", item.EventID, err)
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"code": "unavailable", "message": "Texting couldn't store the delivery. The core will try again."})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": status})
}

// parseDelivery reads the binding contract envelope, the targeted envelope or a core event.
func parseDelivery(body []byte) (inboxItem, error) {
	var env struct {
		Contract   string          `json:"contract"`
		Event      string          `json:"event"`
		EventID    string          `json:"event_id"`
		Data       json.RawMessage `json:"data"`
		ID         string          `json:"id"`
		ConsumerID string          `json:"consumer_id"`
		Action     string          `json:"action"`
		Payload    json.RawMessage `json:"payload"`
		RecordType string          `json:"record_type"`
		RecordID   string          `json:"record_id"`
		MatterID   string          `json:"matter_id"`
		// An invoices.* or payments.* core event (CORE-41) also names the invoice or
		// payment plan it is about; a plan installment's event names the installment as
		// its record and the plan here.
		InvoiceID string `json:"invoice_id"`
		PlanID    string `json:"plan_id"`
	}
	if err := json.Unmarshal(body, &env); err != nil {
		return inboxItem{}, errors.New("The delivery isn't JSON.")
	}
	it := inboxItem{}
	switch {
	case env.Contract != "" && env.EventID != "":
		it = inboxItem{EventID: env.EventID, Contract: env.Contract, Action: strings.TrimPrefix(env.Event, env.Contract+"."), Payload: env.Data}
	case env.Contract != "":
		if env.ConsumerID != ID {
			return it, errors.New("The contract event isn't addressed to Texting.")
		}
		it = inboxItem{EventID: env.ID, Contract: env.Contract, Action: strings.TrimPrefix(env.Action, env.Contract+"."), Payload: env.Payload}
	default:
		it = inboxItem{EventID: env.ID, Action: env.Action, RecordType: env.RecordType, RecordID: env.RecordID, Payload: env.Data}
		if len(env.Data) == zero || string(env.Data) == "null" {
			// A core event names its record and matter, and an invoices.* or payments.*
			// event its invoice or plan; those ride along as the payload.
			p := map[string]string{}
			for k, v := range map[string]string{"matter_id": env.MatterID, "invoice_id": env.InvoiceID, "plan_id": env.PlanID} {
				if v != "" {
					p[k] = v
				}
			}
			if len(p) > zero {
				it.Payload, _ = json.Marshal(p)
			}
		}
	}
	if it.EventID == "" || it.Action == "" {
		return it, errors.New("The delivery has no event id or action.")
	}
	if len(it.Payload) == zero || string(it.Payload) == "null" {
		it.Payload = json.RawMessage(`{}`)
	}
	return it, nil
}

// store dedupes on the event id permanently and queues the delivery.
func (s *Server) store(ctx context.Context, it inboxItem) (string, error) {
	tx, err := s.c.DB.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, `INSERT INTO seen_events(event_id,at) VALUES($1,$2) ON CONFLICT DO NOTHING`, it.EventID, s.now())
	if err != nil {
		return "", err
	}
	if n, _ := res.RowsAffected(); n == int64(zero) {
		return "duplicate", tx.Commit()
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO inbox(id,received_at,event_id,sender,contract,action,record_type,record_id,payload) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9)`,
		ids.New(), s.now(), it.EventID, it.Sender, it.Contract, it.Action, it.RecordType, it.RecordID, []byte(it.Payload)); err != nil {
		return "", err
	}
	return "queued", tx.Commit()
}

// processInbox works pending deliveries oldest first. A row whose work hits a temporary
// failure stays pending for the next pass; a delivery Texting can never use is failed.
func (s *Server) processInbox(ctx context.Context) error {
	rows, err := s.c.DB.QueryContext(ctx, `SELECT id FROM inbox WHERE state='pending' ORDER BY received_at,id LIMIT $1`, inboxBatch)
	if err != nil {
		return err
	}
	pending := []string{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		pending = append(pending, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, id := range pending {
		if err := s.processOne(ctx, id); err != nil {
			s.c.Log.Printf("texting: inbox %s: %v", id, err)
		}
	}
	if len(pending) > zero {
		// A new event is a sign the core may be back, so queued records get another try.
		s.retryQueued(ctx, ten)
	}
	return nil
}

func (s *Server) processOne(ctx context.Context, id string) error {
	tx, err := s.c.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var it inboxItem
	var payload []byte
	err = tx.QueryRowContext(ctx, `SELECT id,event_id,sender,contract,action,record_type,record_id,payload FROM inbox WHERE id=$1 AND state='pending' FOR UPDATE SKIP LOCKED`, id).
		Scan(&it.ID, &it.EventID, &it.Sender, &it.Contract, &it.Action, &it.RecordType, &it.RecordID, &payload)
	if err == sql.ErrNoRows {
		return nil
	}
	if err != nil {
		return err
	}
	it.Payload = payload
	work := withSettingsCache(ctx)
	werr := s.dispatch(work, it)
	state, detail := "done", ""
	if werr != nil {
		detail = werr.Error()
		state = "pending"
		var ie *inputError
		if errors.As(werr, &ie) && ie.Status < http.StatusInternalServerError {
			state = "failed"
		}
		var se *json.SyntaxError
		var te *json.UnmarshalTypeError
		if errors.As(werr, &se) || errors.As(werr, &te) {
			state = "failed"
		}
	}
	var processed any
	if state != "pending" {
		processed = s.now()
	}
	if _, err := tx.ExecContext(ctx, `UPDATE inbox SET state=$2,detail=$3,attempts=attempts+1,processed_at=$4 WHERE id=$1`, id, state, clip(detail, hundred*two), processed); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Server) dispatch(ctx context.Context, it inboxItem) error {
	if it.Contract == contractProvider {
		switch it.Action {
		case "message.received":
			return s.onReceived(ctx, it)
		case "message.status":
			return s.onStatus(ctx, it)
		}
		return nil
	}
	var data struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(it.Payload, &data)
	rec := it.RecordID
	if rec == "" {
		rec = data.ID
	}
	switch it.Action {
	case "calendar_event.created", "calendar_event.updated", "calendar.event_created", "calendar.event_updated":
		return s.onCalendarEvent(ctx, rec)
	case "calendar_event.deleted", "calendar.event_deleted":
		return s.cancelReminders(ctx, reminderEvent, rec, "The event was deleted.")
	case "invoice.sent", "invoices.sent":
		return s.onInvoice(ctx, rec, it.Payload, true)
	case "invoice.updated", "invoices.due_soon":
		return s.onInvoice(ctx, rec, it.Payload, false)
	case "invoice.paid", "invoice.voided":
		return s.cancelInvoice(ctx, rec, "The invoice was "+strings.TrimPrefix(it.Action, "invoice.")+".")
	case "payments.plan_offered":
		return s.onPlanNotice(ctx, reminderPlanOff, rec, it.Payload)
	case "payments.plan_occurrence_failed":
		return s.onPlanNotice(ctx, reminderPlanFail, rec, it.Payload)
	case "file.trashed":
		_, err := s.c.DB.ExecContext(ctx, `UPDATE media SET file_trashed_at=$2,updated_at=$2 WHERE file_id=$1 AND file_trashed_at IS NULL`, rec, s.now())
		return err
	}
	return nil
}

// pruneInbox deletes worked deliveries after inbox_keep_days; event ids stay deduplicated.
// Statuses kept for a send answer that never came, and the marks of conversations and texts
// deleted as spam, go after the same number of days.
func (s *Server) pruneInbox(ctx context.Context) error {
	values, _, err := s.settings(withSettingsCache(ctx))
	if err != nil {
		return err
	}
	days, err := intSetting(values, "inbox_keep_days")
	if err != nil {
		return err
	}
	cutoff := s.now().AddDate(zero, zero, -days)
	if _, err := s.c.DB.ExecContext(ctx, `DELETE FROM inbox WHERE state<>'pending' AND processed_at < $1`, cutoff); err != nil {
		return err
	}
	// A status kept for a send answer that never came is let go after the same wait; the
	// count is logged, never the status itself. A status that could belong to a sent text
	// whose provider answer was lost (one from the same provider that came after that text
	// was written) is kept while such a text exists: a status names only the provider's
	// message id, which that text never got, so it can't be matched to it or ruled out.
	res, err := s.c.DB.ExecContext(ctx, `WITH lost AS (SELECT m.provider,MIN(m.created_at) AS since FROM messages m WHERE `+lostAnswerSQL+` GROUP BY m.provider)
		DELETE FROM early_statuses e WHERE e.created_at < $1 AND NOT EXISTS (SELECT 1 FROM lost l WHERE l.provider=e.provider AND l.since <= e.created_at)`, cutoff)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n > int64(zero) {
		s.c.Log.Printf("texting: let go of %d message.status deliveries whose text never had a send answer stored", n)
	}
	if _, err := s.c.DB.ExecContext(ctx, `DELETE FROM deleted_conversations WHERE deleted_at < $1`, cutoff); err != nil {
		return err
	}
	_, err = s.c.DB.ExecContext(ctx, `DELETE FROM deleted_messages WHERE deleted_at < $1`, cutoff)
	return err
}

func contains(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}
