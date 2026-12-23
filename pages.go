package texting

import (
	"context"
	"net/http"
	"net/url"
)

// base fills what every page shows: the texting-off and no-provider notices and the
// secure-message warning.
func (s *Server) base(ctx context.Context, v viewer, title string) (pageData, error) {
	d := pageData{Title: title, Viewer: v}
	values, _, err := s.settings(ctx)
	if err != nil {
		return d, err
	}
	linked, err := s.providersLinked(ctx)
	if err != nil {
		return d, err
	}
	d.TextingOff = !on(values, "texting_on")
	d.NoProvider = len(linked) == zero
	d.SecureNote = values["secure_warning_text"]
	d.UnlinkedDays = values["unlinked_text_days"]
	return d, nil
}

func (s *Server) inboxPage(w http.ResponseWriter, r *http.Request, v viewer) {
	ctx := r.Context()
	d, err := s.base(ctx, v, "Texts")
	if err != nil {
		s.fail(w, r, err)
		return
	}
	d.Filter = r.URL.Query().Get("filter")
	switch d.Filter {
	case "mine", "shared", "triage", "done":
	default:
		d.Filter = ""
	}
	where, args := filterWhere(d.Filter, v.UserID)
	var next string
	if d.Convs, next, err = s.conversationsPage(ctx, v, r.URL.Query().Get("cursor"), where, args...); err != nil {
		s.fail(w, r, err)
		return
	}
	if next != "" {
		d.NextPage = "/?" + url.Values{"filter": {d.Filter}, "cursor": {next}}.Encode()
	}
	if d.Users, err = s.directory(ctx, v.Token); err != nil {
		s.fail(w, r, err)
		return
	}
	var skip []string
	if len(d.Convs) == zero {
		skip = append(skip, "assign")
	}
	d.L = s.screen(r, v, pageInbox, skip...)
	s.render(w, "inbox", d)
}

func (s *Server) threadPage(w http.ResponseWriter, r *http.Request, v viewer) {
	ctx := r.Context()
	// The arrangement is read before the access check: its wait (up to layoutWait) must
	// not fall between the check and the reads it approves, or a conversation filed on a
	// matter the viewer can't read during the wait would still show its texts and lose its
	// unread count.
	sc := s.arrangement(r, v, pageThread)
	c, cv, err := s.visibleConv(ctx, v, r.PathValue("id"))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	title := cv.Display
	if cv.ContactName != "" {
		title = cv.ContactName
	}
	d, err := s.base(ctx, v, title)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if c.MatterID != "" {
		s.catchUp(ctx, v.Token, c.ID)
		m, err := s.getMatter(ctx, v.Token, c.MatterID)
		if err != nil {
			s.fail(w, r, err)
			return
		}
		d.Matter = &m
	}
	var skip []string
	if c.MatterID != "" {
		skip = append(skip, "link", "new-contact", "spam")
	}
	d.L = sc.without(skip...)
	// Opening the conversation marks it read only when the person sees its texts; with
	// the Texts panel hidden, new texts stay unread in the inbox and the widget.
	if d.L.Shows("texts") {
		if _, err := s.c.DB.ExecContext(ctx, `UPDATE conversations SET unread_count=0 WHERE id=$1`, c.ID); err != nil {
			s.fail(w, r, err)
			return
		}
		cv.Unread = zero
	}
	d.Conv = &cv
	if d.Messages, err = s.messages(ctx, v.Token, c.ID); err != nil {
		s.fail(w, r, err)
		return
	}
	if d.Moves, err = s.moves(ctx, c.ID); err != nil {
		s.fail(w, r, err)
		return
	}
	if c.MatterID == "" && c.State != stateNotClient {
		if d.Candidates, err = s.candidates(ctx, v.Token, c.Outside); err != nil {
			s.fail(w, r, err)
			return
		}
	}
	cons, err := s.consentView(ctx, v.Token, c.Outside)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	d.Consent = &cons
	if err := s.composeExtras(ctx, v, &d, c.MatterID); err != nil {
		s.fail(w, r, err)
		return
	}
	if d.Users, err = s.directory(ctx, v.Token); err != nil {
		s.fail(w, r, err)
		return
	}
	s.render(w, "thread", d)
}

// composeExtras fills the snippets, the attach picker and a fresh send key.
func (s *Server) composeExtras(ctx context.Context, v viewer, d *pageData, matter string) error {
	var err error
	if d.Snippets, err = s.snippets(ctx); err != nil {
		return err
	}
	d.Files = []fileView{}
	if matter != "" {
		values, _, err := s.settings(ctx)
		if err != nil {
			return err
		}
		if d.Files, err = s.matterFiles(ctx, v.Token, matter, on(values, "attach_only_shared_files")); err != nil {
			return err
		}
	}
	d.SendKey = newKey()
	return nil
}

func (s *Server) matterPage(w http.ResponseWriter, r *http.Request, v viewer) {
	ctx := r.Context()
	matter := v.MatterID
	if matter == "" {
		matter = r.URL.Query().Get("matter_id")
	}
	if matter == "" {
		s.fail(w, r, notFound())
		return
	}
	m, err := s.getMatter(ctx, v.Token, matter)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	d, err := s.base(ctx, v, "Texts")
	if err != nil {
		s.fail(w, r, err)
		return
	}
	d.Matter = &m
	if d.Convs, err = s.conversations(ctx, v, `c.matter_id=$1`, m.ID); err != nil {
		s.fail(w, r, err)
		return
	}
	if d.Contacts, err = s.matterTargets(ctx, v.Token, m.ID); err != nil {
		s.fail(w, r, err)
		return
	}
	d.PortalHint = true
	if err := s.composeExtras(ctx, v, &d, m.ID); err != nil {
		s.fail(w, r, err)
		return
	}
	d.L = s.screen(r, v, pageMatter)
	s.render(w, "matter", d)
}

// contactPage is the contact page's phone-row panel. The core frames it with phone_id and
// contact_id; both are read with the viewer's context.
func (s *Server) contactPage(w http.ResponseWriter, r *http.Request, v viewer) {
	ctx := r.Context()
	contact := r.URL.Query().Get("contact_id")
	if phoneID := r.URL.Query().Get("phone_id"); phoneID != "" {
		var p contactPhone
		if err := s.call(ctx, http.MethodGet, "/api/v1/contact-phones/"+url.PathEscape(phoneID), v.Token, nil, &p); err != nil {
			s.fail(w, r, err)
			return
		}
		contact = p.ContactID
	}
	if contact == "" {
		s.fail(w, r, notFound())
		return
	}
	ct, err := s.getContact(ctx, v.Token, contact)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	d, err := s.base(ctx, v, "Texts with "+ct.Name())
	if err != nil {
		s.fail(w, r, err)
		return
	}
	data, err := s.contactData(ctx, v, contact)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	d.ContactID = contact
	d.Convs, _ = data["data"].([]convView)
	cons, _ := data["consent"].([]consentView)
	d.Consents = cons
	d.L = s.screen(r, v, pageContact)
	s.render(w, "contact", d)
}

func (s *Server) widgetPage(w http.ResponseWriter, r *http.Request, v viewer) {
	n, list, err := s.unreadFor(r.Context(), v)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	s.render(w, "widget", pageData{Title: "Unread texts", Viewer: v, Unread: n, Convs: list})
}

func (s *Server) adminPage(w http.ResponseWriter, r *http.Request, v viewer) {
	ctx := r.Context()
	d, err := s.base(ctx, v, "Texting admin")
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if _, d.Settings, err = s.settings(ctx); err != nil {
		s.fail(w, r, err)
		return
	}
	if d.Providers, err = s.providersLinked(ctx); err != nil {
		s.fail(w, r, err)
		return
	}
	if d.Numbers, err = s.numbers(ctx, v.Token); err != nil {
		s.fail(w, r, err)
		return
	}
	if d.Usage, err = s.usage(ctx); err != nil {
		s.fail(w, r, err)
		return
	}
	if d.Snippets, err = s.snippets(ctx); err != nil {
		s.fail(w, r, err)
		return
	}
	if d.Users, err = s.directory(ctx, v.Token); err != nil {
		s.fail(w, r, err)
		return
	}
	d.L = s.screen(r, v, pageAdmin)
	s.render(w, "admin", d)
}
