package texting

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

func (s *Server) apiConversations(w http.ResponseWriter, r *http.Request, v viewer) {
	where, args := filterWhere(r.URL.Query().Get("filter"), v.UserID)
	list, next, err := s.conversationsPage(r.Context(), v, r.URL.Query().Get("cursor"), where, args...)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": list, "next": next})
}

func (s *Server) apiConversation(w http.ResponseWriter, r *http.Request, v viewer) {
	c, cv, err := s.visibleConv(r.Context(), v, r.PathValue("id"))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if c.MatterID != "" {
		s.catchUp(r.Context(), v.Token, c.ID)
	}
	msgs, err := s.messages(r.Context(), v.Token, c.ID)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	moves, err := s.moves(r.Context(), c.ID)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	out := map[string]any{"conversation": cv, "messages": msgs, "notes": moves}
	if c.MatterID == "" && c.State != stateNotClient {
		cands, err := s.candidates(r.Context(), v.Token, c.Outside)
		if err != nil {
			s.fail(w, r, err)
			return
		}
		out["candidates"] = cands
	}
	writeJSON(w, http.StatusOK, out)
}

type sendInput struct {
	Body         string   `json:"body"`
	FileIDs      []string `json:"file_ids"`
	SnippetID    string   `json:"snippet_id"`
	ConfirmQuiet string   `json:"confirm_quiet"`
	SendKey      string   `json:"send_key"`
	ContactID    string   `json:"contact_id"`
}

func (in sendInput) confirm() bool {
	c := strings.ToLower(in.ConfirmQuiet)
	return c == "true" || c == "on" || c == "yes" || c == "1"
}

func (s *Server) composeBody(ctx context.Context, in sendInput) (string, error) {
	body := strings.TrimSpace(in.Body)
	if in.SnippetID == "" {
		return body, nil
	}
	var snip string
	if err := s.c.DB.QueryRowContext(ctx, `SELECT body FROM snippets WHERE id=$1`, in.SnippetID).Scan(&snip); err != nil {
		if err == sql.ErrNoRows {
			return "", unprocessable("That snippet was deleted. Pick another one.")
		}
		return "", err
	}
	if body == "" {
		return snip, nil
	}
	return body + " " + snip, nil
}

func (s *Server) apiSend(w http.ResponseWriter, r *http.Request, v viewer) {
	var in sendInput
	if err := s.readInput(r, &in); err != nil {
		s.fail(w, r, err)
		return
	}
	c, cv, err := s.visibleConv(r.Context(), v, r.PathValue("id"))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if c.State == stateNotClient {
		s.fail(w, r, unprocessable("This conversation is marked not client business. Link it to a matter before texting."))
		return
	}
	s.sendAndAnswer(w, r, v, in, outText{Conv: c.ID, ContactID: c.ContactID, MatterID: c.MatterID}, cv, nil)
}

func (s *Server) sendAndAnswer(w http.ResponseWriter, r *http.Request, v viewer, in sendInput, o outText, cv convView, m *matterBrief) {
	body, err := s.composeBody(r.Context(), in)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	key := in.SendKey
	if key == "" {
		key = r.Header.Get("Idempotency-Key")
	}
	o.Body, o.Files, o.Kind, o.SentBy, o.UserID, o.Token, o.ConfirmQuiet = body, in.FileIDs, kindMessage, byUser, v.UserID, v.Token, in.confirm()
	if key != "" {
		o.RequestKey = "compose:" + v.UserID + ":" + key
	}
	res, err := s.sendText(r.Context(), o)
	if err != nil {
		var ie *inputError
		if errors.As(err, &ie) && ie.Code == "quiet_hours" && formRequest(r) {
			s.render(w, "confirm", pageData{Title: "Send during quiet hours?", Warning: ie.Msg, Viewer: v, Body: body,
				Conv: &cv, Matter: m, SendKey: key, ContactID: o.ContactID, Files: filesFor(in.FileIDs), Links: backLinks(r)})
			return
		}
		s.fail(w, r, err)
		return
	}
	msg := "Your text was sent."
	switch res.Status {
	case statusHeld:
		msg = "Your text is held until someone records the client's consent on the conversation."
	case statusFailed, statusUndeliver:
		msg = "The provider couldn't deliver the text."
	}
	if res.MovedFromConversationID != "" {
		msg += " The texting provider for this conversation's firm number is no longer linked, so the text went from " + displayPhone(res.FromNumber) + ", and the conversation with this client continues there."
	}
	if res.FiledOnMatter != "" {
		msg += " This number's texts are filed on " + res.FiledOnMatter + ", so the text and any reply are there."
	}
	links := []link{}
	if res.ConversationID != "" {
		links = append(links, link{Href: pagePath("/conversations/"+res.ConversationID, v.Token), Text: "Open the conversation"})
	}
	s.done(w, r, http.StatusOK, res, msg, links)
}

func filesFor(ids []string) []fileView {
	out := []fileView{}
	for _, id := range ids {
		out = append(out, fileView{ID: id})
	}
	return out
}

func (s *Server) apiMatterSend(w http.ResponseWriter, r *http.Request, v viewer) {
	var in sendInput
	if err := s.readInput(r, &in); err != nil {
		s.fail(w, r, err)
		return
	}
	matter := r.PathValue("matter_id")
	m, err := s.getMatter(r.Context(), v.Token, matter)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	targets, err := s.matterTargets(r.Context(), v.Token, matter)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	var to string
	for _, t := range targets {
		if t.ContactID == in.ContactID {
			to = t.E164
		}
	}
	if to == "" {
		s.fail(w, r, unprocessable("Pick a contact on this matter who has a mobile number."))
		return
	}
	s.sendAndAnswer(w, r, v, in, outText{To: to, ContactID: in.ContactID, MatterID: matter}, convView{}, &m)
}

func (s *Server) apiLink(w http.ResponseWriter, r *http.Request, v viewer) {
	var in struct {
		MatterID  string `json:"matter_id"`
		ContactID string `json:"contact_id"`
	}
	if err := s.readInput(r, &in); err != nil {
		s.fail(w, r, err)
		return
	}
	if in.MatterID == "" {
		in.MatterID, in.ContactID, _ = strings.Cut(r.FormValue("choice"), "|")
		in.MatterID, in.ContactID = strings.TrimSpace(in.ContactID), strings.TrimSpace(in.MatterID)
		if in.MatterID == "" {
			in.MatterID = strings.TrimSpace(r.FormValue("matter_id"))
		}
	}
	s.assignAndAnswer(w, r, v, in.MatterID, in.ContactID)
}

// linkConversation puts a conversation on a matter the viewer can read and files every
// text and picture on it as records. A conversation already on a matter stays there: its
// texts are records on that matter and can't move.
func (s *Server) linkConversation(ctx context.Context, v viewer, c convRow, cv convView, matterID, contactID string) (matterBrief, error) {
	if matterID == "" {
		return matterBrief{}, unprocessable("Pick a matter to link this conversation to.")
	}
	m, err := s.getMatter(ctx, v.Token, matterID)
	if err != nil {
		return matterBrief{}, err
	}
	if c.MatterID != "" && c.MatterID != m.ID {
		return matterBrief{}, conflict("kept_as_record", "This conversation is on "+cv.MatterLabel+". Its texts are kept as records on that matter, so it can't move to another matter.")
	}
	if contactID == "" {
		contactID = c.ContactID
	}
	if contactID != "" {
		if _, err := s.getContact(ctx, v.Token, contactID); err != nil {
			return matterBrief{}, err
		}
	}
	res, err := s.c.DB.ExecContext(ctx, `UPDATE conversations SET matter_id=$2,contact_id=$3,state=CASE WHEN state='done' AND matter_id IS NOT NULL THEN state ELSE 'open' END,
		linked_by=CASE WHEN matter_id IS NULL THEN 'staff' ELSE linked_by END,updated_at=$4 WHERE id=$1 AND (matter_id IS NULL OR matter_id=$2)`,
		c.ID, m.ID, nullable(contactID), s.now())
	if err != nil {
		return matterBrief{}, err
	}
	if n, _ := res.RowsAffected(); n == int64(zero) {
		return matterBrief{}, conflict("kept_as_record", "Someone put this conversation on another matter just now. Its texts are kept as records there.")
	}
	s.catchUp(ctx, v.Token, c.ID)
	return m, nil
}

// assignAndAnswer links the conversation and answers with how many of its texts are filed.
func (s *Server) assignAndAnswer(w http.ResponseWriter, r *http.Request, v viewer, matterID, contactID string) {
	c, cv, err := s.visibleConv(r.Context(), v, r.PathValue("id"))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	m, err := s.linkConversation(r.Context(), v, c, cv, matterID, contactID)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if contactID == "" {
		contactID = c.ContactID
	}
	filed, waiting, err := s.filingCounts(r.Context(), c.ID)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	msg := "The conversation is linked to " + m.Label() + ". Later texts go to that matter."
	switch {
	case filed > zero && waiting == zero:
		msg += " Its texts and pictures are filed on the matter as records."
	case waiting > zero:
		msg += " " + strconv.Itoa(filed) + " of its texts are filed on the matter as records; " + strconv.Itoa(waiting) + " aren't filed yet, and the conversation says why."
	}
	s.done(w, r, http.StatusOK, map[string]any{"id": c.ID, "matter_id": m.ID, "contact_id": contactID, "state": stateOpen, "texts_filed": filed, "texts_not_filed": waiting},
		msg, []link{{Href: pagePath("/conversations/"+c.ID, v.Token), Text: "Open the conversation"}})
}

// filingCounts counts a conversation's texts filed as records and those still waiting.
func (s *Server) filingCounts(ctx context.Context, convID string) (int, int, error) {
	var filed, waiting int
	err := s.c.DB.QueryRowContext(ctx, `SELECT COUNT(*) FILTER (WHERE r.state='filed'),COUNT(*) FILTER (WHERE r.state='queued')
		FROM record_files r JOIN messages m ON m.id=r.message_id WHERE m.conversation_id=$1 AND r.seq=0`, convID).Scan(&filed, &waiting)
	return filed, waiting, err
}

func (s *Server) apiAssign(w http.ResponseWriter, r *http.Request, v viewer) {
	var in struct {
		UserID string `json:"user_id"`
	}
	if err := s.readInput(r, &in); err != nil {
		s.fail(w, r, err)
		return
	}
	c, _, err := s.visibleConv(r.Context(), v, r.PathValue("id"))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	name := "nobody"
	if in.UserID != "" {
		users, err := s.directory(r.Context(), v.Token)
		if err != nil {
			s.fail(w, r, err)
			return
		}
		name = ""
		for _, u := range users {
			if u.ID == in.UserID {
				name = u.Name
			}
		}
		if name == "" {
			s.fail(w, r, unprocessable("Pick someone on the firm's staff."))
			return
		}
	}
	if _, err := s.c.DB.ExecContext(r.Context(), `UPDATE conversations SET assigned_user_id=$2,updated_at=$3 WHERE id=$1`, c.ID, nullable(in.UserID), s.now()); err != nil {
		s.fail(w, r, err)
		return
	}
	s.done(w, r, http.StatusOK, map[string]any{"id": c.ID, "assigned_user_id": in.UserID}, "The conversation is assigned to "+name+".",
		[]link{{Href: pagePath("/conversations/"+c.ID, v.Token), Text: "Open the conversation"}})
}

func (s *Server) setState(w http.ResponseWriter, r *http.Request, v viewer, state, msg string) {
	c, _, err := s.visibleConv(r.Context(), v, r.PathValue("id"))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	q := `UPDATE conversations SET state=$2,unread_count=CASE WHEN $2 IN ('done','not_client') THEN 0 ELSE unread_count END,updated_at=$3 WHERE id=$1`
	if state == stateNotClient {
		// A conversation on a matter stays there: its texts are records on that matter.
		if c.MatterID != "" {
			s.fail(w, r, conflict("kept_as_record", "This conversation is on a matter, and its texts are kept as records there, so it can't be marked not client business."))
			return
		}
		q = `UPDATE conversations SET state=$2,linked_by='staff',unread_count=0,updated_at=$3 WHERE id=$1 AND matter_id IS NULL`
	}
	if state == stateOpen && c.MatterID == "" {
		state = stateTriage
	}
	if _, err := s.c.DB.ExecContext(r.Context(), q, c.ID, state, s.now()); err != nil {
		s.fail(w, r, err)
		return
	}
	s.done(w, r, http.StatusOK, map[string]any{"id": c.ID, "state": state}, msg, nil)
}

func (s *Server) apiDone(w http.ResponseWriter, r *http.Request, v viewer) {
	s.setState(w, r, v, stateDone, "The conversation is done. A new text from the client opens it again.")
}

func (s *Server) apiReopen(w http.ResponseWriter, r *http.Request, v viewer) {
	s.setState(w, r, v, stateOpen, "The conversation is open again.")
}

func (s *Server) apiNotClient(w http.ResponseWriter, r *http.Request, v viewer) {
	s.setState(w, r, v, stateNotClient, "The conversation is marked not client business. It stays out of every matter.")
}

func (s *Server) apiRead(w http.ResponseWriter, r *http.Request, v viewer) {
	c, _, err := s.visibleConv(r.Context(), v, r.PathValue("id"))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if _, err := s.c.DB.ExecContext(r.Context(), `UPDATE conversations SET unread_count=0 WHERE id=$1`, c.ID); err != nil {
		s.fail(w, r, err)
		return
	}
	s.done(w, r, http.StatusOK, map[string]any{"id": c.ID, "unread_count": zero}, "Marked read.", nil)
}

func (s *Server) apiNewContact(w http.ResponseWriter, r *http.Request, v viewer) {
	var in struct {
		GivenName  string `json:"given_name"`
		FamilyName string `json:"family_name"`
	}
	if err := s.readInput(r, &in); err != nil {
		s.fail(w, r, err)
		return
	}
	if strings.TrimSpace(in.GivenName) == "" && strings.TrimSpace(in.FamilyName) == "" {
		s.fail(w, r, unprocessable("Enter the person's first or last name."))
		return
	}
	c, _, err := s.visibleConv(r.Context(), v, r.PathValue("id"))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	ctx := withRequestID(r.Context(), "new-contact:"+c.ID)
	var made struct {
		ID string `json:"id"`
	}
	if err := s.call(ctx, http.MethodPost, "/api/v1/contacts", v.Token, map[string]any{
		"kind": "person", "given_name": strings.TrimSpace(in.GivenName), "family_name": strings.TrimSpace(in.FamilyName), "source": "texting",
	}, &made); err != nil {
		s.fail(w, r, err)
		return
	}
	if err := s.call(ctx, http.MethodPost, "/api/v1/contact-phones", v.Token, map[string]any{
		"contact_id": made.ID, "label": "mobile", "e164": c.Outside, "primary": true, "effective_from": s.now().Format("2006-01-02"),
	}, nil); err != nil {
		s.fail(w, r, err)
		return
	}
	if _, err := s.c.DB.ExecContext(r.Context(), `UPDATE conversations SET contact_id=$2,updated_at=$3 WHERE id=$1`, c.ID, made.ID, s.now()); err != nil {
		s.fail(w, r, err)
		return
	}
	s.done(w, r, http.StatusCreated, map[string]any{"id": c.ID, "contact_id": made.ID},
		"The new contact has this number. Link the conversation to a matter when there is one.",
		[]link{{Href: pagePath("/conversations/"+c.ID, v.Token), Text: "Open the conversation"}})
}

func (s *Server) apiMatterConversations(w http.ResponseWriter, r *http.Request, v viewer) {
	matter := r.PathValue("matter_id")
	if _, err := s.getMatter(r.Context(), v.Token, matter); err != nil {
		s.fail(w, r, err)
		return
	}
	list, err := s.conversations(r.Context(), v, `c.matter_id=$1`, matter)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	targets, err := s.matterTargets(r.Context(), v.Token, matter)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": list, "contacts": targets, "next": ""})
}

func (s *Server) apiContactConversations(w http.ResponseWriter, r *http.Request, v viewer) {
	data, err := s.contactData(r.Context(), v, r.PathValue("contact_id"))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, data)
}

func (s *Server) contactData(ctx context.Context, v viewer, contact string) (map[string]any, error) {
	if _, err := s.getContact(ctx, v.Token, contact); err != nil {
		return nil, err
	}
	phones, err := s.contactPhones(ctx, v.Token, contact)
	if err != nil {
		return nil, err
	}
	nums := []string{}
	consents := []consentView{}
	for _, p := range phones {
		e := normalizeE164(p.E164)
		nums = append(nums, e)
		cv, err := s.consentView(ctx, v.Token, e)
		if err != nil {
			return nil, err
		}
		consents = append(consents, cv)
	}
	list, err := s.conversations(ctx, v, `(c.contact_id=$1 OR c.outside_e164 = ANY($2))`, contact, nums)
	if err != nil {
		return nil, err
	}
	return map[string]any{"data": list, "consent": consents, "next": ""}, nil
}

func (s *Server) apiConsentRead(w http.ResponseWriter, r *http.Request, v viewer) {
	e := normalizeE164(r.URL.Query().Get("e164"))
	if !validE164(e) {
		s.fail(w, r, unprocessable("Give the number in E.164 form, like +15555550100."))
		return
	}
	if err := s.numberReadable(r.Context(), v, e); err != nil {
		s.fail(w, r, err)
		return
	}
	cv, err := s.consentView(r.Context(), v.Token, e)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, cv)
}

// numberReadable lets a viewer read or record consent for a bare number only when the core
// shows them a contact holding it, or they can see a conversation with it. A number known
// only behind a wall they're outside is not found.
func (s *Server) numberReadable(ctx context.Context, v viewer, e164 string) error {
	contacts, err := s.contactsByPhone(ctx, v.Token, e164)
	if err != nil {
		return err
	}
	if len(contacts) > zero {
		return nil
	}
	rows, err := s.c.DB.QueryContext(ctx, convSelect+` WHERE c.outside_e164=$1 ORDER BY c.id`, e164)
	if err != nil {
		return err
	}
	list := []convRow{}
	for rows.Next() {
		c, err := scanConv(rows)
		if err != nil {
			rows.Close()
			return err
		}
		list = append(list, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	a := s.access(v.Token)
	for _, c := range list {
		_, ok, err := a.visible(ctx, c)
		if err != nil {
			return err
		}
		if ok {
			return nil
		}
	}
	return notFound()
}

// apiConsent records how a client agreed to texts and sends the staff texts held for it.
// It can't opt a number back in after STOP: only the client's START does that.
func (s *Server) apiConsent(w http.ResponseWriter, r *http.Request, v viewer) {
	var in struct {
		E164           string `json:"e164"`
		ConversationID string `json:"conversation_id"`
		How            string `json:"how"`
		Source         string `json:"source"`
	}
	if err := s.readInput(r, &in); err != nil {
		s.fail(w, r, err)
		return
	}
	ctx := r.Context()
	e := normalizeE164(in.E164)
	if in.ConversationID != "" {
		c, _, err := s.visibleConv(ctx, v, in.ConversationID)
		if err != nil {
			s.fail(w, r, err)
			return
		}
		e = c.Outside
	}
	if !validE164(e) {
		s.fail(w, r, unprocessable("Give the number in E.164 form, like +15555550100."))
		return
	}
	if in.ConversationID == "" {
		if err := s.numberReadable(ctx, v, e); err != nil {
			s.fail(w, r, err)
			return
		}
	}
	if strings.TrimSpace(in.How) == "" {
		s.fail(w, r, unprocessable("Say how the client agreed to texts, like \"Said yes on the phone on May 2\"."))
		return
	}
	source := in.Source
	if source == "" {
		source = sourceStaff
	}
	if source != sourceStaff && source != sourceIntake && source != sourcePortal {
		s.fail(w, r, unprocessable("Source must be staff, intake or portal."))
		return
	}
	state, err := s.consentState(ctx, e)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if state == consentOptedOut {
		s.fail(w, r, conflict("opted_out", "This number opted out by texting STOP. Only the client can opt back in, by texting START."))
		return
	}
	if err := s.setConsent(ctx, e, consentOptedIn, source, v.UserID, "", strings.TrimSpace(in.How)); err != nil {
		s.fail(w, r, err)
		return
	}
	released, err := s.releaseHeld(ctx, v, e)
	if err != nil && !errors.Is(err, errTextingOff) {
		s.fail(w, r, err)
		return
	}
	msg := "Consent is recorded."
	if err != nil {
		msg += " Texting is turned off, so any held text stays held. Record consent again after an admin turns texting on to send it."
	} else if released > zero {
		msg += " " + strconv.Itoa(released) + " held text went out or is waiting to go."
	}
	links := []link{}
	if in.ConversationID != "" {
		links = append(links, link{Href: pagePath("/conversations/"+in.ConversationID, v.Token), Text: "Open the conversation"})
	}
	s.done(w, r, http.StatusOK, map[string]any{"e164": e, "state": consentOptedIn, "released": released}, msg, links)
}

// releaseHeld sends the staff texts held for consent on e164, in the conversations the
// viewer can see; a held text behind a wall they're outside waits for someone inside it.
// Record consent releases only staff texts; automated texts were never held. While
// texting is off nothing is sent: the texts stay held and errTextingOff is returned.
func (s *Server) releaseHeld(ctx context.Context, v viewer, e164 string) (int, error) {
	values, _, err := s.settings(ctx)
	if err != nil {
		return zero, err
	}
	if !on(values, "texting_on") {
		return zero, errTextingOff
	}
	rows, err := s.c.DB.QueryContext(ctx, `SELECT m.id,m.conversation_id FROM messages m JOIN conversations c ON c.id=m.conversation_id WHERE c.outside_e164=$1 AND m.status='held' AND m.sent_by='user' ORDER BY m.created_at,m.id`, e164)
	if err != nil {
		return zero, err
	}
	type held struct{ id, conv string }
	all := []held{}
	for rows.Next() {
		var h held
		if err := rows.Scan(&h.id, &h.conv); err != nil {
			rows.Close()
			return zero, err
		}
		all = append(all, h)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return zero, err
	}
	a := s.access(v.Token)
	seen := map[string]bool{}
	list := []held{}
	for _, h := range all {
		ok, known := seen[h.conv]
		if !known {
			c, err := s.loadConv(ctx, h.conv)
			if err != nil {
				return zero, err
			}
			if _, ok, err = a.visible(ctx, c); err != nil {
				return zero, err
			}
			seen[h.conv] = ok
		}
		if ok {
			list = append(list, h)
		}
	}
	_, loc, err := s.firm(ctx)
	if err != nil {
		return zero, err
	}
	linked, err := s.providersLinked(ctx)
	if err != nil {
		return zero, err
	}
	// n counts only texts that went to a provider or now wait for a later pass: one
	// moveQueued refused (failed for good) or found changed by another call is left out,
	// and so is one the provider didn't take.
	n := zero
	for _, h := range list {
		id := h.id
		until, quiet, err := quietUntil(values, s.now(), loc)
		if err != nil {
			return n, err
		}
		// A text that may already have gone leaves the queue (failed:no_answer, or the
		// status its provider gave when the provider took it) and isn't counted, so quiet
		// hours never reschedule it for a later hand-over.
		if kept, err := s.keepQueuedMaybeSent(ctx, id, statusHeld); err != nil {
			return n, err
		} else if kept {
			continue
		}
		if quiet {
			res, err := s.c.DB.ExecContext(ctx, `UPDATE messages SET status='scheduled',hold_reason='quiet_hours',send_at=$2,updated_at=$3 WHERE id=$1 AND status='held' AND COALESCE(error_code,'')<>'no_answer'`, id, until, s.now())
			if err != nil {
				return n, err
			}
			if rows, err := res.RowsAffected(); err != nil {
				return n, err
			} else if rows == int64(one) {
				n++
			}
			continue
		}
		// A text whose conversation's provider is no longer linked goes from the firm's
		// other number, as a reply would (moveQueued).
		to, err := s.moveQueued(ctx, values, linked, id, h.conv, statusHeld, v.Token)
		if err != nil {
			return n, err
		}
		if to == "" {
			// moveQueued leaves a text held when its move has to wait (the conversation on
			// the firm's other number changed under it). The scheduled pass takes it from
			// here, since consent is now on record.
			res, err := s.c.DB.ExecContext(ctx, `UPDATE messages SET status='scheduled',hold_reason='',send_at=$2,updated_at=$2 WHERE id=$1 AND status='held'`, id, s.now())
			if err != nil {
				return n, err
			}
			if rows, err := res.RowsAffected(); err != nil {
				return n, err
			} else if rows == int64(one) {
				n++
			}
			continue
		}
		// moveQueued answers the text itself, still held, or its copy on the firm's other
		// number, stored sending.
		from := statusHeld
		if to != id {
			from = statusSending
		}
		if _, err := s.deliver(ctx, to, v.Token, from); err != nil {
			var ie *inputError
			if !errors.As(err, &ie) {
				return n, err
			}
			continue
		}
		n++
	}
	return n, nil
}

func (s *Server) apiUnread(w http.ResponseWriter, r *http.Request, v viewer) {
	n, list, err := s.unreadFor(r.Context(), v)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"unread": n, "data": list})
}

func (s *Server) apiSnippets(w http.ResponseWriter, r *http.Request, v viewer) {
	list, err := s.snippets(r.Context())
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": list, "next": ""})
}

func (s *Server) apiSnippetSave(w http.ResponseWriter, r *http.Request, v viewer) {
	var in struct {
		Title string `json:"title"`
		Body  string `json:"body"`
	}
	if err := s.readInput(r, &in); err != nil {
		s.fail(w, r, err)
		return
	}
	if strings.TrimSpace(in.Title) == "" || strings.TrimSpace(in.Body) == "" {
		s.fail(w, r, unprocessable("A snippet needs a title and text."))
		return
	}
	id := stableID("snippet:" + strings.TrimSpace(in.Title))
	if _, err := s.c.DB.ExecContext(r.Context(), `INSERT INTO snippets(id,created_at,updated_at,title,body,created_by) VALUES($1,$2,$2,$3,$4,$5)
		ON CONFLICT (id) DO UPDATE SET body=EXCLUDED.body,updated_at=EXCLUDED.updated_at`, id, s.now(), strings.TrimSpace(in.Title), strings.TrimSpace(in.Body), nullable(v.UserID)); err != nil {
		s.fail(w, r, err)
		return
	}
	s.done(w, r, http.StatusOK, map[string]any{"id": id, "title": strings.TrimSpace(in.Title)}, "The snippet is saved.",
		[]link{{Href: pagePath("/admin", v.Token), Text: "Back to Texting admin"}})
}

func (s *Server) apiSnippetDelete(w http.ResponseWriter, r *http.Request, v viewer) {
	res, err := s.c.DB.ExecContext(r.Context(), `DELETE FROM snippets WHERE id=$1`, r.PathValue("id"))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if n, _ := res.RowsAffected(); n == int64(zero) {
		s.fail(w, r, notFound())
		return
	}
	s.done(w, r, http.StatusOK, map[string]any{"deleted": true}, "The snippet is deleted.",
		[]link{{Href: pagePath("/admin", v.Token), Text: "Back to Texting admin"}})
}

func (s *Server) apiNumbers(w http.ResponseWriter, r *http.Request, v viewer) {
	list, err := s.numbers(r.Context(), v.Token)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": list, "next": ""})
}

func (s *Server) apiNumbersRefresh(w http.ResponseWriter, r *http.Request, v viewer) {
	linked, err := s.providersLinked(r.Context())
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if len(linked) == zero {
		s.fail(w, r, errTextingOff)
		return
	}
	for _, p := range linked {
		if err := s.refreshNumbers(r.Context(), p); err != nil {
			s.fail(w, r, err)
			return
		}
	}
	list, err := s.numbers(r.Context(), v.Token)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	s.done(w, r, http.StatusOK, map[string]any{"data": list}, "Numbers are up to date with "+strings.Join(linked, ", ")+".",
		[]link{{Href: pagePath("/admin", v.Token), Text: "Back to Texting admin"}})
}

func (s *Server) apiNumberSave(w http.ResponseWriter, r *http.Request, v viewer) {
	var in struct {
		Shared string `json:"shared"`
		UserID string `json:"user_id"`
		Label  string `json:"label"`
	}
	if err := s.readInput(r, &in); err != nil {
		s.fail(w, r, err)
		return
	}
	shared := in.UserID == "" || in.Shared == "true" || in.Shared == "on"
	if !shared {
		users, err := s.directory(r.Context(), v.Token)
		if err != nil {
			s.fail(w, r, err)
			return
		}
		found := false
		for _, u := range users {
			found = found || u.ID == in.UserID
		}
		if !found {
			s.fail(w, r, unprocessable("Pick someone on the firm's staff, or make the number shared."))
			return
		}
	}
	uid := nullable(in.UserID)
	if shared {
		uid = nil
	}
	res, err := s.c.DB.ExecContext(r.Context(), `UPDATE numbers SET shared=$2,user_id=$3,label=$4,updated_at=$5 WHERE id=$1`, r.PathValue("id"), shared, uid, strings.TrimSpace(in.Label), s.now())
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if n, _ := res.RowsAffected(); n == int64(zero) {
		s.fail(w, r, notFound())
		return
	}
	s.done(w, r, http.StatusOK, map[string]any{"id": r.PathValue("id"), "shared": shared, "user_id": in.UserID}, "The number is saved.",
		[]link{{Href: pagePath("/admin", v.Token), Text: "Back to Texting admin"}})
}

func (s *Server) apiUsage(w http.ResponseWriter, r *http.Request, v viewer) {
	list, err := s.usage(r.Context())
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": list, "next": ""})
}

func (s *Server) apiSettings(w http.ResponseWriter, r *http.Request, v viewer) {
	_, rows, err := s.settings(r.Context())
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": rows})
}

func (s *Server) apiSettingsSave(w http.ResponseWriter, r *http.Request, v viewer) {
	_, rows, err := s.settings(r.Context())
	if err != nil {
		s.fail(w, r, err)
		return
	}
	in := map[string]string{}
	if formRequest(r) {
		if err := r.ParseForm(); err != nil {
			s.fail(w, r, unprocessable("The form couldn't be read. Reload the page and try again."))
			return
		}
		for _, row := range rows {
			if row.Type == "bool" {
				// An unticked box sends nothing; the form lists every box it shows.
				if contains(r.PostForm["bools"], row.Key) {
					in[row.Key] = strconv.FormatBool(r.PostFormValue(row.Key) == "true")
				}
				continue
			}
			if vals, ok := r.PostForm[row.Key]; ok {
				in[row.Key] = vals[len(vals)-one]
			}
		}
	} else {
		var raw map[string]any
		if err := s.readInput(r, &raw); err != nil {
			s.fail(w, r, err)
			return
		}
		for k, val := range raw {
			switch x := val.(type) {
			case string:
				in[k] = x
			case bool:
				in[k] = strconv.FormatBool(x)
			case float64:
				in[k] = fmt.Sprint(x)
			}
		}
	}
	known := map[string]settingRow{}
	for _, row := range rows {
		known[row.Key] = row
	}
	for k := range in {
		if _, ok := known[k]; !ok {
			s.fail(w, r, unprocessable("There's no texting setting called "+k+"."))
			return
		}
	}
	if p, ok := in["provider"]; ok && p != "" {
		linked, err := s.providersLinked(r.Context())
		if err != nil {
			s.fail(w, r, err)
			return
		}
		if !contains(linked, p) {
			s.fail(w, r, unprocessable("Pick a provider module that's linked to Texting under Modules."))
			return
		}
	}
	if err := checkSettings(in); err != nil {
		s.fail(w, r, err)
		return
	}
	if err := s.call(r.Context(), http.MethodPut, "/api/v1/modules/"+ID+"/own-settings", v.Token, in, nil); err != nil {
		s.fail(w, r, err)
		return
	}
	s.done(w, r, http.StatusOK, map[string]any{"saved": len(in)}, "Texting settings are saved.",
		[]link{{Href: pagePath("/admin", v.Token), Text: "Back to Texting admin"}})
}

// fileReadable reads the file, and its matter if it has one, with the admin's own
// context, so an admin outside a matter's wall can't release that matter's pictures.
func (s *Server) fileReadable(ctx context.Context, v viewer, fileID string) error {
	var f coreFile
	if err := s.call(ctx, http.MethodGet, "/api/v1/files/"+url.PathEscape(fileID), v.Token, nil, &f); err != nil {
		if isRefused(err) {
			return errFileUnknown
		}
		return err
	}
	if f.MatterID != nil && *f.MatterID != "" {
		if _, err := s.getMatter(ctx, v.Token, *f.MatterID); err != nil {
			if isRefused(err) {
				return errFileUnknown
			}
			return err
		}
	}
	return nil
}

var (
	errFileUnknown = &inputError{Status: http.StatusNotFound, Code: "not_found",
		Msg: "That file isn't there, or you can't see it or its matter. Texting keeps its link to the file."}
	errMatterKept = conflict("kept_as_record", "Texting never releases a matter's texts. Texts on a matter are kept as records on it, whether the matter is open, closed, archived or deleted.")
)

// apiRelease drops Texting's link to a trashed file on a conversation that is on no
// matter, so the core can purge it. A matter's texts, pictures and files are never
// released: they are kept as records on the matter.
func (s *Server) apiRelease(w http.ResponseWriter, r *http.Request, v viewer) {
	var in struct {
		FileID   string `json:"file_id"`
		MatterID string `json:"matter_id"`
	}
	if err := s.readInput(r, &in); err != nil {
		s.fail(w, r, err)
		return
	}
	switch {
	case in.FileID != "":
		if err := s.fileReadable(r.Context(), v, in.FileID); err != nil {
			s.fail(w, r, err)
			return
		}
		n, err := s.releaseFile(r.Context(), in.FileID)
		if err != nil {
			s.fail(w, r, err)
			return
		}
		s.done(w, r, http.StatusOK, map[string]any{"released": n}, "Texting no longer holds that file.", nil)
	case in.MatterID != "":
		s.fail(w, r, errMatterKept)
	default:
		s.fail(w, r, unprocessable("Give a file_id or a matter_id to release."))
	}
}
