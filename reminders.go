package texting

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/CharitonMedia/togavsu-texting/internal/ids"
)

// calendarEvent is the part of a core calendar event a reminder uses. Notes are never read.
type calendarEvent struct {
	ID          string    `json:"id"`
	Kind        string    `json:"kind"`
	Title       string    `json:"title"`
	ClientTitle string    `json:"client_title"`
	StartsAt    time.Time `json:"starts_at"`
	AllDay      bool      `json:"all_day"`
	Location    string    `json:"location"`
	MatterID    *string   `json:"matter_id"`
}

// label is the event's client-facing title: client_title when the core has one, else the
// title the client portal itself shows for this kind. Never the notes.
func (e calendarEvent) label() string {
	if strings.TrimSpace(e.ClientTitle) != "" {
		return strings.TrimSpace(e.ClientTitle)
	}
	return strings.TrimSpace(e.Title)
}

func (s *Server) readEvent(ctx context.Context, id string) (calendarEvent, bool, error) {
	var e calendarEvent
	if err := s.call(ctx, http.MethodGet, "/api/v1/calendar-events/"+url.PathEscape(id), "", nil, &e); err != nil {
		if isRefused(err) {
			return e, false, nil
		}
		return e, false, err
	}
	return e, true, nil
}

// eventWanted reports whether a calendar event gets reminders under the settings.
func eventWanted(values map[string]string, e calendarEvent) bool {
	return e.MatterID != nil && *e.MatterID != "" && contains(listSetting(values["reminder_event_kinds"]), e.Kind)
}

// onCalendarEvent keeps one event's reminder schedule: a moved event moves its reminders,
// and an event that no longer qualifies cancels them.
func (s *Server) onCalendarEvent(ctx context.Context, id string) error {
	if id == "" {
		return unprocessable("calendar event id is required")
	}
	values, _, err := s.settings(ctx)
	if err != nil {
		return err
	}
	e, ok, err := s.readEvent(ctx, id)
	if err != nil {
		return err
	}
	if !ok || !eventWanted(values, e) {
		return s.cancelReminders(ctx, reminderEvent, id, "The event no longer gets reminders.")
	}
	offs, err := parseOffsets(values["event_reminder_offsets"])
	if err != nil {
		return err
	}
	keys := []string{}
	for _, o := range offs {
		keys = append(keys, o.Key)
		if err := s.schedule(ctx, reminderEvent, id, o.Key, *e.MatterID, e.StartsAt.Add(-o.D)); err != nil {
			return err
		}
	}
	return s.cancelOtherOffsets(ctx, reminderEvent, id, keys)
}

// schedule adds or moves one reminder. A reminder whose time changed is scheduled again,
// and a text it left waiting for quiet hours to end is cancelled.
func (s *Server) schedule(ctx context.Context, kind, record, key, matter string, due time.Time) error {
	now := s.now()
	if due.IsZero() {
		// A notice goes on the next pass.
		due = now
	}
	var prevDue sql.NullTime
	var prevState, prevMsg string
	err := s.c.DB.QueryRowContext(ctx, `SELECT due_at,state,COALESCE(message_id,'') FROM reminder_schedule WHERE kind=$1 AND record_id=$2 AND offset_key=$3`, kind, record, key).
		Scan(&prevDue, &prevState, &prevMsg)
	if err == sql.ErrNoRows {
		state, detail := schedScheduled, ""
		if due.Before(now) {
			state, detail = schedSkipped, "Its time had passed when it was scheduled."
		}
		_, err = s.c.DB.ExecContext(ctx, `INSERT INTO reminder_schedule(id,created_at,updated_at,kind,record_id,offset_key,matter_id,due_at,state,detail)
			VALUES($1,$2,$2,$3,$4,$5,$6,$7,$8,$9) ON CONFLICT (kind,record_id,offset_key) DO NOTHING`, ids.New(), now, kind, record, key, nullable(matter), due, state, detail)
		return err
	}
	if err != nil {
		return err
	}
	if prevDue.Valid && prevDue.Time.Equal(due) && prevState != schedCancelled {
		_, err = s.c.DB.ExecContext(ctx, `UPDATE reminder_schedule SET matter_id=$4,updated_at=$5 WHERE kind=$1 AND record_id=$2 AND offset_key=$3`, kind, record, key, nullable(matter), now)
		return err
	}
	if prevMsg != "" {
		if err := s.cancelQueued(ctx, []string{prevMsg}, "The reminder moved."); err != nil {
			return err
		}
	}
	state, detail := schedScheduled, ""
	if due.Before(now) {
		state, detail = schedSkipped, "Its new time had already passed."
	}
	_, err = s.c.DB.ExecContext(ctx, `UPDATE reminder_schedule SET due_at=$4,matter_id=$5,state=$6,detail=$7,message_id=NULL,updated_at=$8 WHERE kind=$1 AND record_id=$2 AND offset_key=$3`,
		kind, record, key, due, nullable(matter), state, detail, now)
	return err
}

func (s *Server) cancelOtherOffsets(ctx context.Context, kind, record string, keep []string) error {
	_, err := s.c.DB.ExecContext(ctx, `UPDATE reminder_schedule SET state='cancelled',detail='Its offset was removed.',updated_at=$4 WHERE kind=$1 AND record_id=$2 AND state='scheduled' AND NOT (offset_key = ANY($3))`,
		kind, record, keep, s.now())
	return err
}

// cancelReminders cancels a record's waiting reminders and any text they left for quiet hours.
func (s *Server) cancelReminders(ctx context.Context, kind, record, why string) error {
	now := s.now()
	rows, err := s.c.DB.QueryContext(ctx, `SELECT message_id FROM reminder_schedule WHERE kind=$1 AND record_id=$2 AND message_id IS NOT NULL ORDER BY message_id`, kind, record)
	if err != nil {
		return err
	}
	msgs := []string{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		msgs = append(msgs, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	if err := s.cancelQueued(ctx, msgs, why); err != nil {
		return err
	}
	_, err = s.c.DB.ExecContext(ctx, `UPDATE reminder_schedule SET state='cancelled',detail=$3,updated_at=$4 WHERE kind=$1 AND record_id=$2 AND state='scheduled'`, kind, record, why, now)
	return err
}

// cancelQueued cancels reminder texts left scheduled or held for quiet hours. A text that
// may already have gone leaves its queue first (keepQueuedMaybeSent), so it keeps its "may
// have been sent" note, or takes the status its provider gave, and is never marked
// cancelled; the cancel itself skips any text carrying no_answer or a provider message id
// as a second guard.
func (s *Server) cancelQueued(ctx context.Context, msgs []string, why string) error {
	for _, id := range msgs {
		for _, status := range []string{statusScheduled, statusHeld} {
			if _, err := s.keepQueuedMaybeSent(ctx, id, status); err != nil {
				return err
			}
		}
		if _, err := s.c.DB.ExecContext(ctx, `UPDATE messages SET status='cancelled',error_text=$2,updated_at=$3 WHERE id=$1 AND status IN ('scheduled','held')
			AND COALESCE(error_code,'')<>'no_answer' AND provider_message_id IS NULL`, id, why, s.now()); err != nil {
			return err
		}
	}
	return nil
}

type invoice struct {
	ID         string  `json:"id"`
	Number     string  `json:"number"`
	Status     string  `json:"status"`
	BalanceDue int64   `json:"balance_due_cents"`
	MatterID   *string `json:"matter_id"`
	DueOn      string  `json:"due_on"`
	DueDate    string  `json:"due_date"`
}

func (i invoice) due() string {
	if i.DueOn != "" {
		return i.DueOn
	}
	return i.DueDate
}

func (i invoice) open() bool {
	st := strings.ToLower(i.Status)
	return i.BalanceDue > int64(zero) && st != "paid" && st != "void" && st != "voided" && st != "draft"
}

func (s *Server) readInvoice(ctx context.Context, id string) (invoice, bool, error) {
	var inv invoice
	if err := s.call(ctx, http.MethodGet, "/api/v1/invoices/"+url.PathEscape(id), "", nil, &inv); err != nil {
		if isRefused(err) {
			return inv, false, nil
		}
		return inv, false, err
	}
	return inv, true, nil
}

// onInvoice keeps an invoice's notice and reminders. The due date comes from the invoice
// or the event (invoices.due_soon carries it); without one, no reminder is scheduled.
func (s *Server) onInvoice(ctx context.Context, id string, payload json.RawMessage, sent bool) error {
	if id == "" {
		var p struct {
			InvoiceID string `json:"invoice_id"`
		}
		_ = json.Unmarshal(payload, &p)
		id = p.InvoiceID
	}
	if id == "" {
		return unprocessable("invoice id is required")
	}
	values, _, err := s.settings(ctx)
	if err != nil {
		return err
	}
	inv, ok, err := s.readInvoice(ctx, id)
	if err != nil {
		return err
	}
	if !ok || !inv.open() || inv.MatterID == nil {
		return s.cancelInvoice(ctx, id, "The invoice has no balance due.")
	}
	if sent && on(values, "invoice_sent_notice_on") {
		if err := s.schedule(ctx, reminderInvSent, id, "sent", *inv.MatterID, time.Time{}); err != nil {
			return err
		}
	}
	var p struct {
		DueOn   string `json:"due_on"`
		DueDate string `json:"due_date"`
	}
	_ = json.Unmarshal(payload, &p)
	dueRaw := inv.due()
	if dueRaw == "" {
		dueRaw = p.DueOn
	}
	if dueRaw == "" {
		dueRaw = p.DueDate
	}
	if dueRaw == "" {
		return nil
	}
	_, loc, err := s.firm(ctx)
	if err != nil {
		return err
	}
	dueDay, err := time.ParseInLocation("2006-01-02", dueRaw[:min(len(dueRaw), ten)], loc)
	if err != nil {
		return unprocessable("the invoice due date isn't a date")
	}
	offs, err := parseOffsets(values["invoice_reminder_offsets"])
	if err != nil {
		return err
	}
	keys := []string{}
	for _, o := range offs {
		keys = append(keys, o.Key)
		if err := s.schedule(ctx, reminderInvoice, id, o.Key, *inv.MatterID, dueDay.Add(o.D)); err != nil {
			return err
		}
	}
	return s.cancelOtherOffsets(ctx, reminderInvoice, id, keys)
}

func (s *Server) cancelInvoice(ctx context.Context, id, why string) error {
	if err := s.cancelReminders(ctx, reminderInvoice, id, why); err != nil {
		return err
	}
	return s.cancelReminders(ctx, reminderInvSent, id, why)
}

// onPlanNotice schedules a payment plan notice to go now (CORE-41 events).
func (s *Server) onPlanNotice(ctx context.Context, kind, rec string, payload json.RawMessage) error {
	var p struct {
		PlanID   string `json:"plan_id"`
		MatterID string `json:"matter_id"`
		ID       string `json:"id"`
	}
	_ = json.Unmarshal(payload, &p)
	if p.PlanID == "" {
		p.PlanID = rec
	}
	if p.PlanID == "" {
		p.PlanID = p.ID
	}
	if p.PlanID == "" || p.MatterID == "" {
		return unprocessable("a plan notice needs plan_id and matter_id")
	}
	// The matter comes from the event, so Texting checks the core will show it before
	// filing a notice on it. One it can't read is recorded as skipped, with no matter.
	if _, err := s.getMatter(ctx, "", p.MatterID); err != nil {
		if !isRefused(err) {
			return err
		}
		_, err = s.c.DB.ExecContext(ctx, `INSERT INTO reminder_schedule(id,created_at,updated_at,kind,record_id,offset_key,due_at,state,detail)
			VALUES($1,$2,$2,$3,$4,'notice',$2,'skipped',$5) ON CONFLICT (kind,record_id,offset_key) DO NOTHING`,
			ids.New(), s.now(), kind, p.PlanID, "Texting can't read the plan's matter, so no text was sent.")
		return err
	}
	return s.schedule(ctx, kind, p.PlanID, "notice", p.MatterID, time.Time{})
}

// portalLink is the client portal address for a record (CORE-42). Texting never builds one.
func (s *Server) portalLink(ctx context.Context, tok, kind, id string) (string, error) {
	var out struct {
		URL  string `json:"url"`
		Link string `json:"link"`
	}
	q := url.Values{"kind": {kind}, "id": {id}}
	if err := s.call(ctx, http.MethodGet, "/api/v1/portal/links?"+q.Encode(), tok, nil, &out); err != nil {
		return "", err
	}
	if out.URL == "" {
		out.URL = out.Link
	}
	if out.URL == "" {
		return "", errors.New("the core returned no portal link")
	}
	return out.URL, nil
}

type reminderRow struct {
	ID, Kind, Record, Key, Matter string
	Due                           time.Time
}

// runReminders sends every reminder that is due. A text due in quiet hours waits in the
// conversation until they end; the reminder is then done.
func (s *Server) runReminders(ctx context.Context) error {
	ctx = withSettingsCache(ctx)
	rows, err := s.c.DB.QueryContext(ctx, `SELECT id,kind,record_id,offset_key,COALESCE(matter_id,''),due_at FROM reminder_schedule WHERE state='scheduled' AND due_at <= $1 ORDER BY due_at,id LIMIT $2`, s.now(), inboxBatch)
	if err != nil {
		return err
	}
	list := []reminderRow{}
	for rows.Next() {
		var r reminderRow
		if err := rows.Scan(&r.ID, &r.Kind, &r.Record, &r.Key, &r.Matter, &r.Due); err != nil {
			rows.Close()
			return err
		}
		list = append(list, r)
	}
	rows.Close()
	for _, r := range list {
		state, detail, msg, err := s.fireReminder(ctx, r)
		if err != nil {
			s.c.Log.Printf("texting: reminder %s waits: %v", r.ID, err)
			continue
		}
		if _, err := s.c.DB.ExecContext(ctx, `UPDATE reminder_schedule SET state=$2,detail=$3,message_id=$4,updated_at=$5 WHERE id=$1 AND state='scheduled'`,
			r.ID, state, detail, nullable(msg), s.now()); err != nil {
			return err
		}
	}
	return nil
}

// fireReminder builds and sends one reminder. A temporary failure returns an error and the
// reminder stays scheduled; a rule that stops it returns its final state.
func (s *Server) fireReminder(ctx context.Context, r reminderRow) (string, string, string, error) {
	values, _, err := s.settings(ctx)
	if err != nil {
		return "", "", "", err
	}
	if !on(values, "texting_on") {
		return schedSkipped, "Texting was off.", "", nil
	}
	f, loc, err := s.firm(ctx)
	if err != nil {
		return "", "", "", err
	}
	vars := map[string]string{"firm_name": f.Name}
	var body, kind, linkKind, linkID, contact, to string
	who := "The matter's primary client"
	switch r.Kind {
	case reminderEvent:
		if !on(values, "event_reminders_on") {
			return schedSkipped, "Event reminders are off.", "", nil
		}
		e, ok, err := s.readEvent(ctx, r.Record)
		if err != nil {
			return "", "", "", err
		}
		if !ok || !eventWanted(values, e) {
			return schedCancelled, "The event no longer gets reminders.", "", nil
		}
		start := e.StartsAt.In(loc)
		vars["event_label"] = e.label()
		vars["date"] = start.Format("Monday, January 2")
		vars["time"] = start.Format("3:04 PM")
		vars["location_part"] = ""
		if strings.TrimSpace(e.Location) != "" {
			vars["location_part"] = ", " + strings.TrimSpace(e.Location)
		}
		body, kind = fill(values["event_reminder_text"], vars), kindReminder
	case reminderInvoice, reminderInvSent:
		switchKey := "invoice_reminders_on"
		tmpl := values["invoice_reminder_text"]
		if r.Kind == reminderInvSent {
			switchKey, tmpl = "invoice_sent_notice_on", values["invoice_sent_text"]
		}
		if !on(values, switchKey) {
			return schedSkipped, "Invoice texts are off.", "", nil
		}
		inv, ok, err := s.readInvoice(ctx, r.Record)
		if err != nil {
			return "", "", "", err
		}
		if !ok || !inv.open() {
			return schedCancelled, "The invoice has no balance due.", "", nil
		}
		vars["number"] = inv.Number
		vars["balance"] = money(inv.BalanceDue)
		vars["due_date"] = inv.due()
		if d, err := time.Parse("2006-01-02", inv.due()); err == nil {
			vars["due_date"] = d.Format("January 2")
		}
		body, kind, linkKind, linkID = fill(tmpl, vars), kindLinkNotice, "invoice", inv.ID
		if r.Kind == reminderInvoice {
			kind = kindReminder
		}
	case reminderPlanOff, reminderPlanFail:
		switchKey, tmpl, lk := "plan_offered_notice_on", values["plan_offered_text"], "plan"
		if r.Kind == reminderPlanFail {
			switchKey, tmpl, lk = "plan_failed_notice_on", values["plan_failed_text"], "payment_method"
		}
		if !on(values, switchKey) {
			return schedSkipped, "Payment plan texts are off.", "", nil
		}
		// A plan notice goes to the plan's payer, who may be any contact on the matter;
		// the portal plan page opens only for the payer. The plan is read now, so a
		// notice for a plan that moved on since the event never goes.
		state, why, payer, err := s.planPayer(ctx, r)
		if err != nil || state != "" {
			return state, why, "", err
		}
		body, kind, linkKind, linkID = fill(tmpl, vars), kindLinkNotice, lk, r.Record
		contact, to, who = payer, "", "The plan's payer"
	default:
		return schedFailed, "Unknown reminder kind.", "", nil
	}
	// A refusal from the core is final for this reminder; it would refuse every retry.
	if contact == "" {
		if contact, to, err = s.recipient(ctx, r.Matter); err != nil {
			if isRefused(err) {
				return schedSkipped, "Texting can't read the matter's client, so no text was sent.", "", nil
			}
			return "", "", "", err
		}
	} else {
		phones, err := s.contactPhones(ctx, "", contact)
		if err != nil {
			if isRefused(err) {
				return schedSkipped, "Texting can't read the plan's payer, so no text was sent.", "", nil
			}
			return "", "", "", err
		}
		to = mobileNumber(phones)
	}
	if to == "" {
		return schedSkipped, who + " has no mobile number.", "", nil
	}
	if linkKind != "" {
		link, err := s.portalLink(ctx, "", linkKind, linkID)
		if err != nil {
			if isRefused(err) {
				return schedSkipped, "Togavsu didn't give a client portal link for this record, so no text was sent.", "", nil
			}
			// A 409 (such as the firm's web address not being set, or the client portal
			// being off) or a 422 names something staff must change; a retry of this
			// reminder gets the same answer, so it is recorded skipped with the core's reason.
			var ae *apiError
			if errors.As(err, &ae) && (ae.Status == http.StatusConflict || ae.Status == http.StatusUnprocessableEntity) {
				return schedSkipped, "Togavsu didn't give a client portal link, so no text was sent: " + ae.Message, "", nil
			}
			return "", "", "", err
		}
		body = strings.ReplaceAll(body, "{link}", link)
	}
	res, err := s.sendText(ctx, outText{To: to, ContactID: contact, MatterID: r.Matter, Body: body, Kind: kind, SentBy: byReminder,
		Automated: true, RequestKey: "reminder:" + r.ID + ":" + strconv.FormatInt(r.Due.Unix(), ten)})
	if err != nil {
		var ie *inputError
		if errors.As(err, &ie) && ie.Status < http.StatusInternalServerError && ie.Status != http.StatusBadGateway {
			if ie.Retry {
				// A refusal marked Retry clears up by itself, as quiet hours do for a repeat
				// of a text that may already have gone: the reminder stays scheduled, and
				// the next pass after it clears tries again.
				return "", "", "", err
			}
			// A refusal that names the reminder's text (a 409 such as text_changed, or a 422
			// send_failed for a text that failed for good) keeps its message_id, so the
			// reminder stays linked to that text and cancelReminders can still find it.
			msg := ""
			if ie.Status == http.StatusConflict || ie.Status == http.StatusUnprocessableEntity {
				msg = textOf(res, ie)
			}
			return schedSkipped, ie.Msg, msg, nil
		}
		if errors.As(err, &ie) {
			return schedFailed, ie.Msg, textOf(res, ie), nil
		}
		return "", "", "", err
	}
	return schedSent, "", res.MessageID, nil
}

// textOf is the id of the text a send answer names: the result's message_id, else the
// error's.
func textOf(res sendResult, ie *inputError) string {
	if res.MessageID != "" {
		return res.MessageID
	}
	if id, ok := ie.Extra["message_id"].(string); ok {
		return id
	}
	return ""
}

// recipient is the matter's primary client party and that contact's mobile number.
func (s *Server) recipient(ctx context.Context, matter string) (string, string, error) {
	if matter == "" {
		return "", "", nil
	}
	ps, err := s.parties(ctx, "", "matter_id="+url.QueryEscape(matter))
	if err != nil {
		return "", "", err
	}
	contact := primaryClient(ps)
	if contact == "" {
		return "", "", nil
	}
	phones, err := s.contactPhones(ctx, "", contact)
	if err != nil {
		return "", "", err
	}
	return contact, mobileNumber(phones), nil
}

// paymentPlan is the part of a core payment plan (GET /api/v1/payment-plans/{id},
// payments:read) a plan notice reads.
type paymentPlan struct {
	ID             string `json:"id"`
	MatterID       string `json:"matter_id"`
	PayerContactID string `json:"payer_contact_id"`
	Status         string `json:"status"`
}

// planWanted is whether a plan in status still gets the notice of kind: a "ready to
// review" text only while the plan is offered, a failed-payment text only while it runs.
func planWanted(kind, status string) bool {
	if kind == reminderPlanOff {
		return status == planOffered
	}
	return status == planActive || status == planPastDue
}

// planPayer reads the reminder's plan now and returns its payer, or the final state the
// reminder takes when the notice no longer fits the plan or its payer isn't a party on
// the plan's matter.
func (s *Server) planPayer(ctx context.Context, r reminderRow) (string, string, string, error) {
	var plan paymentPlan
	if err := s.call(ctx, http.MethodGet, "/api/v1/payment-plans/"+url.PathEscape(r.Record), "", nil, &plan); err != nil {
		if isNotFound(err) {
			return s.planNotFound(ctx, r)
		}
		// A 409 names something staff must change; a retry gets the same answer, so the
		// notice is recorded skipped with the core's reason, as for a portal link.
		var ae *apiError
		if errors.As(err, &ae) && ae.Status == http.StatusConflict {
			return schedSkipped, "Togavsu didn't give the payment plan, so no text was sent: " + ae.Message, "", nil
		}
		// Texting reads the plan with its own token (payments:read). Without that scope
		// the core refuses the read and the payer can't be known; no notice goes to anyone
		// else in the payer's place.
		if isRefused(err) {
			return schedSkipped, "Togavsu doesn't let Texting read the payment plan's payer, so no text was sent.", "", nil
		}
		return "", "", "", err
	}
	if !planWanted(r.Kind, plan.Status) {
		return schedCancelled, "The payment plan is " + strings.ReplaceAll(plan.Status, "_", " ") + " now, so the notice no longer fits it.", "", nil
	}
	if plan.MatterID != r.Matter || plan.PayerContactID == "" {
		return schedSkipped, "The payment plan's payer isn't on the notice's matter, so no text was sent.", "", nil
	}
	ps, err := s.parties(ctx, "", "matter_id="+url.QueryEscape(r.Matter))
	if err != nil {
		if isRefused(err) {
			return schedSkipped, "Texting can't read the matter's parties, so no text was sent.", "", nil
		}
		return "", "", "", err
	}
	for _, p := range ps {
		if (p.MatterID == "" || p.MatterID == r.Matter) && p.ContactID == plan.PayerContactID {
			return "", "", plan.PayerContactID, nil
		}
	}
	return schedSkipped, "The payment plan's payer isn't a party on the matter, so no text was sent.", "", nil
}

// planNotFound is the final state of a plan notice whose plan read answered not found.
// The core answers not found for a plan on a matter walled from Texting's own token, so
// when Texting can't read the matter either the notice is recorded skipped (the plan
// can't be read), not cancelled; only a plan gone from a matter Texting can read is
// cancelled.
func (s *Server) planNotFound(ctx context.Context, r reminderRow) (string, string, string, error) {
	if r.Matter != "" {
		if _, err := s.getMatter(ctx, "", r.Matter); err != nil {
			if isRefused(err) {
				return schedSkipped, "Texting can't read the payment plan or its matter, so no text was sent.", "", nil
			}
			return "", "", "", err
		}
	}
	return schedCancelled, "Texting can't find the payment plan, so no text was sent.", "", nil
}

// money shows whole cents as dollars, like $1,250.00.
func money(cents int64) string {
	hundredCents := int64(hundred)
	neg := cents < int64(zero)
	if neg {
		cents = -cents
	}
	whole := strconv.FormatInt(cents/hundredCents, ten)
	frac := strconv.FormatInt(cents%hundredCents, ten)
	if len(frac) < two {
		frac = "0" + frac
	}
	var b strings.Builder
	for i, r := range whole {
		if i > zero && (len(whole)-i)%three == zero {
			b.WriteByte(',')
		}
		b.WriteRune(r)
	}
	out := "$" + b.String() + "." + frac
	if neg {
		out = "-" + out
	}
	return out
}
