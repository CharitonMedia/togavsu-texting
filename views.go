package texting

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"net/url"
	"strings"
	"time"
)

// convView is a conversation as a screen or an agent sees it: names, not ids, beside the ids.
type convView struct {
	ID           string    `json:"id"`
	Outside      string    `json:"outside_e164"`
	Display      string    `json:"outside_display"`
	ContactID    string    `json:"contact_id,omitempty"`
	ContactName  string    `json:"contact_name,omitempty"`
	MatterID     string    `json:"matter_id,omitempty"`
	MatterLabel  string    `json:"matter_label,omitempty"`
	State        string    `json:"state"`
	LinkedBy     string    `json:"linked_by"`
	AssignedID   string    `json:"assigned_user_id,omitempty"`
	AssignedName string    `json:"assigned_user_name,omitempty"`
	Unread       int       `json:"unread_count"`
	LastAt       time.Time `json:"last_message_at"`
	NumberE164   string    `json:"firm_number"`
	NumberLabel  string    `json:"firm_number_label"`
	Shared       bool      `json:"shared_number"`
	NumberUserID string    `json:"-"`
	Provider     string    `json:"provider"`
	Consent      string    `json:"consent"`
}

type mediaView struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	State  string `json:"state"`
	Detail string `json:"detail,omitempty"`
	FileID string `json:"file_id,omitempty"`
}

type messageView struct {
	ID         string      `json:"id"`
	Direction  string      `json:"direction"`
	Body       string      `json:"body"`
	Kind       string      `json:"kind"`
	Status     string      `json:"status"`
	HoldReason string      `json:"hold_reason,omitempty"`
	SendAt     *time.Time  `json:"send_at,omitempty"`
	ErrorText  string      `json:"error_text,omitempty"`
	SentBy     string      `json:"sent_by"`
	SentByName string      `json:"sent_by_name,omitempty"`
	At         time.Time   `json:"created_at"`
	Media      []mediaView `json:"media"`
	// Filing is "filed" once the text is a record file on its matter, "not_filed" while it
	// waits (FilingReason says why), and empty for a text that is never filed: one on no
	// matter, or one that never reached the provider.
	Filing        string      `json:"filing,omitempty"`
	FiledFileID   string      `json:"filed_file_id,omitempty"`
	FiledName     string      `json:"filed_name,omitempty"`
	FilingReason  string      `json:"filing_reason,omitempty"`
	StatusUpdates []filedFile `json:"status_updates,omitempty"`
	providerID    string
}

// filedFile is a record file Texting filed on the matter.
type filedFile struct {
	FileID string `json:"file_id,omitempty"`
	Name   string `json:"name"`
	Filed  bool   `json:"filed"`
	Reason string `json:"reason,omitempty"`
}

type candidate struct {
	ContactID   string        `json:"contact_id"`
	ContactName string        `json:"contact_name"`
	Matters     []matterBrief `json:"matters"`
}

type userView struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type consentView struct {
	E164    string    `json:"e164"`
	State   string    `json:"state"`
	Source  string    `json:"source,omitempty"`
	How     string    `json:"how,omitempty"`
	By      string    `json:"recorded_by,omitempty"`
	At      time.Time `json:"at,omitempty"`
	Display string    `json:"display"`
}

// access caches the core's answers for one request, so each matter and contact is
// checked once with the viewer's own context: walls and roles are the core's.
type access struct {
	s        *Server
	tok      string
	matters  map[string]*matterBrief
	contacts map[string]*coreContact
	users    map[string]string
}

func (s *Server) access(tok string) *access {
	return &access{s: s, tok: tok, matters: map[string]*matterBrief{}, contacts: map[string]*coreContact{}}
}

func (a *access) matter(ctx context.Context, id string) (*matterBrief, error) {
	if m, ok := a.matters[id]; ok {
		return m, nil
	}
	m, err := a.s.getMatter(ctx, a.tok, id)
	if err != nil {
		if isRefused(err) {
			a.matters[id] = nil
			return nil, nil
		}
		return nil, err
	}
	a.matters[id] = &m
	return &m, nil
}

func (a *access) contact(ctx context.Context, id string) (*coreContact, error) {
	if c, ok := a.contacts[id]; ok {
		return c, nil
	}
	c, err := a.s.getContact(ctx, a.tok, id)
	if err != nil {
		if isRefused(err) {
			a.contacts[id] = nil
			return nil, nil
		}
		return nil, err
	}
	a.contacts[id] = &c
	return &c, nil
}

func (a *access) userName(ctx context.Context, id string) string {
	if id == "" {
		return ""
	}
	if a.users == nil {
		a.users = map[string]string{}
		if us, err := a.s.directory(ctx, a.tok); err == nil {
			for _, u := range us {
				a.users[u.ID] = u.Name
			}
		}
	}
	if n := a.users[id]; n != "" {
		return n
	}
	return "A former user"
}

func (s *Server) directory(ctx context.Context, tok string) ([]userView, error) {
	rows, err := s.coreList(ctx, "/api/v1/user-directory", tok)
	if err != nil {
		return nil, err
	}
	out := []userView{}
	for _, raw := range rows {
		var u struct {
			ID     string   `json:"id"`
			Name   string   `json:"name"`
			Roles  []string `json:"roles"`
			Active *bool    `json:"active"`
		}
		if err := json.Unmarshal(raw, &u); err != nil {
			return nil, err
		}
		if u.Active != nil && !*u.Active {
			continue
		}
		staff := len(u.Roles) == zero
		for _, r := range u.Roles {
			if r == roleAdmin || r == roleAttorney || r == roleStaff {
				staff = true
			}
		}
		if staff {
			out = append(out, userView{ID: u.ID, Name: u.Name})
		}
	}
	return out, nil
}

// visible fills names and reports whether the viewer may see the conversation: a linked
// matter or contact must be readable with the viewer's own context. An unlinked
// conversation whose contact has matters the core refused to show the matcher is shown
// only to a viewer who can read each of them.
func (a *access) visible(ctx context.Context, c convRow) (convView, bool, error) {
	v := convView{ID: c.ID, Outside: c.Outside, Display: displayPhone(c.Outside), ContactID: c.ContactID, MatterID: c.MatterID,
		State: c.State, LinkedBy: c.LinkedBy, AssignedID: c.Assigned, Unread: c.Unread, NumberE164: c.NumberE164,
		NumberLabel: c.NumberLabel, Shared: c.Shared, NumberUserID: c.NumberUser, Provider: c.Provider}
	if c.LastAt.Valid {
		v.LastAt = c.LastAt.Time
	}
	if c.MatterID == "" {
		for _, id := range c.HiddenMatters {
			m, err := a.matter(ctx, id)
			if err != nil || m == nil {
				return v, false, err
			}
		}
	}
	if c.MatterID != "" {
		m, err := a.matter(ctx, c.MatterID)
		if err != nil || m == nil {
			return v, false, err
		}
		v.MatterLabel = m.Label()
	}
	if c.ContactID != "" {
		ct, err := a.contact(ctx, c.ContactID)
		if err != nil {
			return v, false, err
		}
		if ct == nil {
			if c.MatterID == "" {
				return v, false, nil
			}
			v.ContactName = "A contact you can't see"
		} else {
			v.ContactName = ct.Name()
		}
	}
	if c.MatterID != "" {
		m, err := a.matter(ctx, c.MatterID)
		if err != nil {
			return v, false, err
		}
		if m == nil {
			return v, false, nil
		}
		v.MatterLabel = m.Label()
	}
	if c.ContactID != "" {
		ct, err := a.contact(ctx, c.ContactID)
		if err != nil {
			return v, false, err
		}
		if ct == nil {
			return v, false, nil
		}
		v.ContactName = ct.Name()
	}
	v.AssignedName = a.userName(ctx, c.Assigned)
	return v, true, nil
}

// conversations lists every conversation the viewer may see, newest first.
func (s *Server) conversations(ctx context.Context, v viewer, where string, args ...any) ([]convView, error) {
	all := []convView{}
	cursor := ""
	for {
		page, next, err := s.conversationsPage(ctx, v, cursor, where, args...)
		if err != nil {
			return nil, err
		}
		all = append(all, page...)
		if next == "" {
			return all, nil
		}
		cursor = next
	}
}

// conversationsPage lists one page of the conversations the viewer may see, newest first,
// after cursor ("" for the first page). The core decides who sees what, so rows are read
// in batches past the ones the viewer can't see until the page is full. next is "" on the
// last page.
func (s *Server) conversationsPage(ctx context.Context, v viewer, cursor, where string, args ...any) ([]convView, string, error) {
	after, err := parseCursor(cursor)
	if err != nil {
		return nil, "", err
	}
	a := s.access(v.Token)
	out := []convView{}
	for {
		q, qargs := convSelect, append([]any{}, args...)
		conds := []string{}
		if where != "" {
			conds = append(conds, "("+where+")")
		}
		if after != nil {
			n := len(qargs)
			if after.at.Valid {
				conds = append(conds, `(c.last_message_at < $`+itoa(n+one)+` OR (c.last_message_at = $`+itoa(n+one)+` AND c.id < $`+itoa(n+two)+`) OR c.last_message_at IS NULL)`)
				qargs = append(qargs, after.at.Time, after.id)
			} else {
				conds = append(conds, `(c.last_message_at IS NULL AND c.id < $`+itoa(n+one)+`)`)
				qargs = append(qargs, after.id)
			}
		}
		if len(conds) > zero {
			q += " WHERE " + strings.Join(conds, " AND ")
		}
		q += ` ORDER BY c.last_message_at DESC NULLS LAST, c.id DESC LIMIT ` + itoa(listLimit)
		rows, err := s.c.DB.QueryContext(ctx, q, qargs...)
		if err != nil {
			return nil, "", err
		}
		list := []convRow{}
		for rows.Next() {
			c, err := scanConv(rows)
			if err != nil {
				rows.Close()
				return nil, "", err
			}
			list = append(list, c)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, "", err
		}
		for _, c := range list {
			after = &convCursor{at: c.LastAt, id: c.ID}
			cv, ok, err := a.visible(ctx, c)
			if err != nil {
				return nil, "", err
			}
			if !ok {
				continue
			}
			out = append(out, cv)
			if len(out) == listLimit {
				return out, after.String(), nil
			}
		}
		if len(list) < listLimit {
			return out, "", nil
		}
	}
}

// convCursor is the last conversation a page read, in list order.
type convCursor struct {
	at sql.NullTime
	id string
}

func (c *convCursor) String() string {
	at := "-"
	if c.at.Valid {
		at = c.at.Time.UTC().Format(time.RFC3339Nano)
	}
	return base64.RawURLEncoding.EncodeToString([]byte(at + "|" + c.id))
}

func parseCursor(raw string) (*convCursor, error) {
	if raw == "" {
		return nil, nil
	}
	b, err := base64.RawURLEncoding.DecodeString(raw)
	at, id, ok := strings.Cut(string(b), "|")
	if err != nil || !ok || id == "" {
		return nil, unprocessable("The cursor isn't one Texting gave out.")
	}
	c := &convCursor{id: id}
	if at != "-" {
		t, err := time.Parse(time.RFC3339Nano, at)
		if err != nil {
			return nil, unprocessable("The cursor isn't one Texting gave out.")
		}
		c.at = sql.NullTime{Time: t, Valid: true}
	}
	return c, nil
}

// filterWhere turns an inbox filter into SQL. mine is assigned to the viewer, or on a
// number assigned to them.
func filterWhere(filter, userID string) (string, []any) {
	switch filter {
	case "mine":
		return `(c.assigned_user_id=$1 OR n.user_id=$1) AND c.state IN ('open','triage')`, []any{userID}
	case "shared":
		return `n.shared AND c.state IN ('open','triage')`, nil
	case "triage":
		return `c.state='triage'`, nil
	case "done":
		return `c.state IN ('done','not_client')`, nil
	}
	return `c.state IN ('open','triage')`, nil
}

// visibleConv loads one conversation the viewer may see, or not found.
func (s *Server) visibleConv(ctx context.Context, v viewer, id string) (convRow, convView, error) {
	c, err := s.loadConv(ctx, id)
	if err != nil {
		return c, convView{}, err
	}
	cv, ok, err := s.access(v.Token).visible(ctx, c)
	if err != nil {
		return c, cv, err
	}
	if !ok {
		return c, cv, notFound()
	}
	if cv.Consent, err = s.consentState(ctx, c.Outside); err != nil {
		return c, cv, err
	}
	return c, cv, nil
}

// moveView is a note on a thread that texts to this client now go from another firm
// number, because this conversation's texting provider was no longer linked when someone
// replied (sms.provider.v1 Setup).
type moveView struct {
	At             time.Time `json:"at"`
	ConversationID string    `json:"conversation_id"`
	FirmNumber     string    `json:"firm_number"`
	FirmLabel      string    `json:"firm_number_label,omitempty"`
	Note           string    `json:"note"`
}

// moves lists the thread's notes that texts to this client now go from another firm
// number, oldest first.
func (s *Server) moves(ctx context.Context, convID string) ([]moveView, error) {
	rows, err := s.c.DB.QueryContext(ctx, `SELECT created_at,to_conversation_id,firm_e164,firm_label FROM conversation_moves WHERE conversation_id=$1 ORDER BY created_at,id`, convID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []moveView{}
	for rows.Next() {
		var m moveView
		if err := rows.Scan(&m.At, &m.ConversationID, &m.FirmNumber, &m.FirmLabel); err != nil {
			return nil, err
		}
		from := displayPhone(m.FirmNumber)
		if m.FirmLabel != "" {
			from += " (" + m.FirmLabel + ")"
		}
		m.Note = "Texts to this client now go from " + from + ", because the texting provider for this conversation's firm number is no longer linked."
		out = append(out, m)
	}
	return out, rows.Err()
}

func (s *Server) messages(ctx context.Context, tok, convID string) ([]messageView, error) {
	rows, err := s.c.DB.QueryContext(ctx, `SELECT id,direction,body,kind,status,hold_reason,send_at,COALESCE(error_text,''),sent_by,COALESCE(sent_by_user_id,''),COALESCE(sent_by_module,''),created_at,
		COALESCE(provider_message_id,'') FROM messages WHERE conversation_id=$1 ORDER BY created_at,id`, convID)
	if err != nil {
		return nil, err
	}
	out := []messageView{}
	index := map[string]int{}
	uids := []string{}
	for rows.Next() {
		var m messageView
		var sendAt sql.NullTime
		var uid, mod string
		if err := rows.Scan(&m.ID, &m.Direction, &m.Body, &m.Kind, &m.Status, &m.HoldReason, &sendAt, &m.ErrorText, &m.SentBy, &uid, &mod, &m.At, &m.providerID); err != nil {
			rows.Close()
			return nil, err
		}
		if sendAt.Valid {
			m.SendAt = &sendAt.Time
		}
		m.Media = []mediaView{}
		switch {
		case m.SentBy == byModule:
			m.SentByName = "Module " + mod
		case m.SentBy == byReminder:
			m.SentByName = "Reminder"
		case m.SentBy == bySystem:
			m.SentByName = "Automatic reply"
		}
		index[m.ID] = len(out)
		out = append(out, m)
		uids = append(uids, uid)
	}
	rows.Close()
	a := s.access(tok)
	for i := range out {
		if out[i].SentBy == byUser && uids[i] != "" {
			out[i].SentByName = a.userName(ctx, uids[i])
		}
	}
	mrows, err := s.c.DB.QueryContext(ctx, `SELECT md.id,md.message_id,md.file_name,md.state,md.detail,COALESCE(md.file_id,'') FROM media md JOIN messages m ON m.id=md.message_id
		WHERE m.conversation_id=$1 ORDER BY md.created_at,md.id`, convID)
	if err != nil {
		return nil, err
	}
	defer mrows.Close()
	for mrows.Next() {
		var mv mediaView
		var msg string
		if err := mrows.Scan(&mv.ID, &msg, &mv.Name, &mv.State, &mv.Detail, &mv.FileID); err != nil {
			return nil, err
		}
		if mv.State == mediaExpired {
			mv.Name = pictureExpired
		}
		if mv.Name == "" {
			mv.Name = "Picture"
		}
		if i, ok := index[msg]; ok {
			out[i].Media = append(out[i].Media, mv)
		}
	}
	if err := mrows.Err(); err != nil {
		return nil, err
	}
	return out, s.filingInfo(ctx, convID, out, index)
}

// filingInfo says for each text whether it is filed on the matter, with a link, or why
// it isn't yet.
func (s *Server) filingInfo(ctx context.Context, convID string, out []messageView, index map[string]int) error {
	var matter string
	if err := s.c.DB.QueryRowContext(ctx, `SELECT COALESCE(matter_id,'') FROM conversations WHERE id=$1`, convID).Scan(&matter); err != nil || matter == "" {
		return err
	}
	rows, err := s.c.DB.QueryContext(ctx, `SELECT r.message_id,r.seq,r.state,COALESCE(r.file_id,''),r.name,r.last_error FROM record_files r JOIN messages m ON m.id=r.message_id
		WHERE m.conversation_id=$1 ORDER BY r.message_id,r.seq`, convID)
	if err != nil {
		return err
	}
	defer rows.Close()
	seen := map[string]bool{}
	for rows.Next() {
		var msg, state, file, name, reason string
		var seq int
		if err := rows.Scan(&msg, &seq, &state, &file, &name, &reason); err != nil {
			return err
		}
		i, ok := index[msg]
		if !ok {
			continue
		}
		m := &out[i]
		if seq != zero {
			m.StatusUpdates = append(m.StatusUpdates, filedFile{FileID: file, Name: name, Filed: state == recordFiled, Reason: reason})
			continue
		}
		seen[msg] = true
		if state == recordFiled {
			m.Filing, m.FiledFileID, m.FiledName = recordFiled, file, name
			continue
		}
		m.Filing, m.FilingReason = "not_filed", reason
		if reason == "" {
			m.FilingReason = "Texting is filing it now."
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	hours := ""
	for i := range out {
		m := &out[i]
		if seen[m.ID] || (m.Direction == "out" && m.providerID == "") {
			continue
		}
		m.Filing = "not_filed"
		if m.Direction == "in" {
			m.FilingReason = "It's filed once its pictures are fetched from the provider."
			continue
		}
		if hours == "" {
			values, _, err := s.settings(ctx)
			if err != nil {
				return err
			}
			hours = values["outbound_file_hours"]
		}
		m.FilingReason = "It's filed when the provider reports it delivered or failed, or " + hours + " hours after it was sent."
	}
	return nil
}

// candidates are the contacts holding the number and their open matters, read with the
// viewer's context so walls apply.
func (s *Server) candidates(ctx context.Context, tok, e164 string) ([]candidate, error) {
	ids, err := s.contactsByPhone(ctx, tok, e164)
	if err != nil {
		return nil, err
	}
	out := []candidate{}
	for _, id := range ids {
		c, err := s.getContact(ctx, tok, id)
		if err != nil {
			if isRefused(err) {
				continue
			}
			return nil, err
		}
		ms, _, err := s.openMatters(ctx, tok, id)
		if err != nil {
			return nil, err
		}
		out = append(out, candidate{ContactID: id, ContactName: c.Name(), Matters: ms})
	}
	return out, nil
}

func (s *Server) consentView(ctx context.Context, tok, e164 string) (consentView, error) {
	cv := consentView{E164: e164, State: consentNone, Display: displayPhone(e164)}
	var uid, mod sql.NullString
	err := s.c.DB.QueryRowContext(ctx, `SELECT state,source,how,recorded_by_user_id,recorded_by_module,at FROM consent WHERE e164=$1`, e164).
		Scan(&cv.State, &cv.Source, &cv.How, &uid, &mod, &cv.At)
	if err == sql.ErrNoRows {
		return cv, nil
	}
	if err != nil {
		return cv, err
	}
	switch {
	case uid.Valid:
		cv.By = s.access(tok).userName(ctx, uid.String)
	case mod.Valid:
		cv.By = "Module " + mod.String
	default:
		cv.By = "The client's own text"
	}
	return cv, nil
}

// composeTarget is a contact on a matter that can be texted.
type composeTarget struct {
	ContactID string `json:"contact_id"`
	Name      string `json:"name"`
	E164      string `json:"e164"`
	Display   string `json:"display"`
	Consent   string `json:"consent"`
}

func (s *Server) matterTargets(ctx context.Context, tok, matter string) ([]composeTarget, error) {
	ps, err := s.parties(ctx, tok, "matter_id="+url.QueryEscape(matter))
	if err != nil {
		return nil, err
	}
	out := []composeTarget{}
	seen := map[string]bool{}
	for _, p := range ps {
		if seen[p.ContactID] {
			continue
		}
		seen[p.ContactID] = true
		c, err := s.getContact(ctx, tok, p.ContactID)
		if err != nil {
			if isRefused(err) {
				continue
			}
			return nil, err
		}
		phones, err := s.contactPhones(ctx, tok, p.ContactID)
		if err != nil {
			return nil, err
		}
		if m := mobileNumber(phones); m != "" {
			st, err := s.consentState(ctx, m)
			if err != nil {
				return nil, err
			}
			out = append(out, composeTarget{ContactID: p.ContactID, Name: c.Name(), E164: m, Display: displayPhone(m), Consent: st})
		}
	}
	return out, nil
}

// unreadFor counts unread texts for the viewer on conversations they may see: assigned to
// them, on their number, or unassigned on a shared number.
func (s *Server) unreadFor(ctx context.Context, v viewer) (int, []convView, error) {
	list, err := s.conversations(ctx, v, `c.unread_count>0 AND c.state IN ('open','triage') AND (c.assigned_user_id=$1 OR n.user_id=$1 OR (c.assigned_user_id IS NULL AND n.shared))`, v.UserID)
	if err != nil {
		return zero, nil, err
	}
	n := zero
	for _, c := range list {
		n += c.Unread
	}
	return n, list, nil
}

func (s *Server) snippets(ctx context.Context) ([]snippetView, error) {
	rows, err := s.c.DB.QueryContext(ctx, `SELECT id,title,body FROM snippets ORDER BY lower(title),id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []snippetView{}
	for rows.Next() {
		var sv snippetView
		if err := rows.Scan(&sv.ID, &sv.Title, &sv.Body); err != nil {
			return nil, err
		}
		out = append(out, sv)
	}
	return out, rows.Err()
}

type snippetView struct {
	ID    string `json:"id"`
	Title string `json:"title"`
	Body  string `json:"body"`
}

type numberView struct {
	ID       string `json:"id"`
	Provider string `json:"provider"`
	E164     string `json:"e164"`
	Display  string `json:"display"`
	Label    string `json:"label"`
	Shared   bool   `json:"shared"`
	UserID   string `json:"user_id,omitempty"`
	UserName string `json:"user_name,omitempty"`
}

func (s *Server) numbers(ctx context.Context, tok string) ([]numberView, error) {
	rows, err := s.c.DB.QueryContext(ctx, `SELECT id,provider,e164,label,shared,COALESCE(user_id,'') FROM numbers ORDER BY provider,e164,id`)
	if err != nil {
		return nil, err
	}
	out := []numberView{}
	for rows.Next() {
		var n numberView
		if err := rows.Scan(&n.ID, &n.Provider, &n.E164, &n.Label, &n.Shared, &n.UserID); err != nil {
			rows.Close()
			return nil, err
		}
		n.Display = displayPhone(n.E164)
		out = append(out, n)
	}
	rows.Close()
	a := s.access(tok)
	for i := range out {
		if out[i].UserID != "" {
			out[i].UserName = a.userName(ctx, out[i].UserID)
		}
	}
	return out, nil
}

type usageView struct {
	Month       string `json:"month"`
	Provider    string `json:"provider"`
	MessagesOut int    `json:"messages_out"`
	MessagesIn  int    `json:"messages_in"`
	Cost        string `json:"cost,omitempty"`
	Currency    string `json:"currency,omitempty"`
}

func (s *Server) usage(ctx context.Context) ([]usageView, error) {
	rows, err := s.c.DB.QueryContext(ctx, `SELECT to_char(month,'YYYY-MM'),provider,messages_out,messages_in,COALESCE(cost::text,''),currency FROM monthly_usage ORDER BY month DESC,provider,currency`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []usageView{}
	for rows.Next() {
		var u usageView
		if err := rows.Scan(&u.Month, &u.Provider, &u.MessagesOut, &u.MessagesIn, &u.Cost, &u.Currency); err != nil {
			return nil, err
		}
		u.Cost = trimCost(u.Cost)
		out = append(out, u)
	}
	return out, rows.Err()
}

// trimCost shows a numeric cost without trailing zeros past the cents.
func trimCost(c string) string {
	if !strings.Contains(c, ".") {
		return c
	}
	whole, frac, _ := strings.Cut(c, ".")
	frac = strings.TrimRight(frac, "0")
	for len(frac) < two {
		frac += "0"
	}
	return whole + "." + frac
}
