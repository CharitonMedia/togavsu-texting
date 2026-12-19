package texting

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// assignChoices is what the Assign to matter page offers: the contacts that hold the
// number or match a search, the picked contact's matters, and matters found by search.
// Every read uses the viewer's context, so the core's walls decide what is offered.
type assignChoices struct {
	Contacts []contactChoice `json:"contacts"`
	Contact  *contactChoice  `json:"contact,omitempty"`
	Matters  []matterChoice  `json:"matters"`
	Found    []matterChoice  `json:"found"`
	Query    string          `json:"q,omitempty"`
	ContactQ string          `json:"contact_q,omitempty"`
}

type contactChoice struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	HasNumber bool   `json:"has_number"`
}

type matterChoice struct {
	ID     string `json:"id"`
	Label  string `json:"label"`
	Status string `json:"status"`
}

func choiceOf(m matterBrief) matterChoice {
	return matterChoice{ID: m.ID, Label: m.Label(), Status: strings.ReplaceAll(m.Status, "_", " ")}
}

// firstPage reads one page of a core list, enough for a search.
func (s *Server) firstPage(ctx context.Context, path, tok string) ([]json.RawMessage, error) {
	var page struct {
		Data []json.RawMessage `json:"data"`
	}
	if err := s.call(ctx, http.MethodGet, path, tok, nil, &page); err != nil {
		return nil, err
	}
	if len(page.Data) > listLimit {
		page.Data = page.Data[:listLimit]
	}
	return page.Data, nil
}

func (s *Server) choices(ctx context.Context, v viewer, c convRow, contactID, contactQ, q string) (assignChoices, error) {
	out := assignChoices{Contacts: []contactChoice{}, Matters: []matterChoice{}, Found: []matterChoice{}, Query: q, ContactQ: contactQ}
	seen := map[string]bool{}
	add := func(id string, has bool) error {
		if id == "" || seen[id] {
			return nil
		}
		ct, err := s.getContact(ctx, v.Token, id)
		if err != nil {
			if isRefused(err) {
				return nil
			}
			return err
		}
		seen[id] = true
		out.Contacts = append(out.Contacts, contactChoice{ID: id, Name: ct.Name(), HasNumber: has})
		return nil
	}
	holders, err := s.contactsByPhone(ctx, v.Token, c.Outside)
	if err != nil {
		return out, err
	}
	for _, id := range holders {
		if err := add(id, true); err != nil {
			return out, err
		}
	}
	if err := add(c.ContactID, false); err != nil {
		return out, err
	}
	if strings.TrimSpace(contactQ) != "" {
		rows, err := s.firstPage(ctx, "/api/v1/contacts?q="+url.QueryEscape(strings.TrimSpace(contactQ)), v.Token)
		if err != nil {
			return out, err
		}
		for _, raw := range rows {
			var ct struct {
				ID string `json:"id"`
			}
			if err := json.Unmarshal(raw, &ct); err != nil {
				return out, err
			}
			if err := add(ct.ID, false); err != nil {
				return out, err
			}
		}
	}
	if contactID != "" {
		ct, err := s.getContact(ctx, v.Token, contactID)
		if err != nil {
			return out, err
		}
		out.Contact = &contactChoice{ID: contactID, Name: ct.Name(), HasNumber: contains(holders, contactID)}
		ps, err := s.parties(ctx, v.Token, "contact_id="+url.QueryEscape(contactID))
		if err != nil {
			return out, err
		}
		got := map[string]bool{}
		for _, p := range ps {
			if p.ContactID != contactID || got[p.MatterID] {
				continue
			}
			got[p.MatterID] = true
			m, err := s.getMatter(ctx, v.Token, p.MatterID)
			if err != nil {
				if isRefused(err) {
					continue
				}
				return out, err
			}
			out.Matters = append(out.Matters, choiceOf(m))
		}
	}
	if want := strings.ToLower(strings.TrimSpace(q)); want != "" {
		// The core's matter list takes no search term, so Texting reads the matters the
		// viewer can see and keeps those whose number or name holds the words.
		rows, err := s.coreList(ctx, "/api/v1/matters", v.Token)
		if err != nil {
			return out, err
		}
		for _, raw := range rows {
			var m matterBrief
			if err := json.Unmarshal(raw, &m); err != nil {
				return out, err
			}
			if !strings.Contains(strings.ToLower(m.Label()), want) {
				continue
			}
			out.Found = append(out.Found, choiceOf(m))
			if len(out.Found) == listLimit {
				break
			}
		}
	}
	return out, nil
}

// assignPage is the Assign to matter page of a conversation on no matter.
func (s *Server) assignPage(w http.ResponseWriter, r *http.Request, v viewer) {
	ctx := r.Context()
	c, cv, err := s.visibleConv(ctx, v, r.PathValue("id"))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if c.MatterID != "" {
		s.fail(w, r, conflict("kept_as_record", "This conversation is already on "+cv.MatterLabel+". Its texts are kept as records there."))
		return
	}
	qs := r.URL.Query()
	ch, err := s.choices(ctx, v, c, qs.Get("contact_id"), qs.Get("contact_q"), qs.Get("q"))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	d := pageData{Title: "Assign to a matter", Viewer: v, Conv: &cv, Choices: &ch, Links: []link{{Href: pagePath("/conversations/"+c.ID, v.Token), Text: "Back to the conversation"}}}
	var skip []string
	if ch.Contact == nil {
		skip = append(skip, "matters")
	}
	d.L = s.screen(r, v, pageAssign, skip...)
	s.render(w, "assign", d)
}

// apiMatterChoices gives an agent the same choices as the Assign to matter page.
func (s *Server) apiMatterChoices(w http.ResponseWriter, r *http.Request, v viewer) {
	c, _, err := s.visibleConv(r.Context(), v, r.PathValue("id"))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	qs := r.URL.Query()
	ch, err := s.choices(r.Context(), v, c, qs.Get("contact_id"), qs.Get("contact_q"), qs.Get("q"))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, ch)
}

// apiAssignMatter links a conversation on no matter to a matter and files all its texts
// and pictures there as records.
func (s *Server) apiAssignMatter(w http.ResponseWriter, r *http.Request, v viewer) {
	var in struct {
		MatterID  string `json:"matter_id"`
		ContactID string `json:"contact_id"`
	}
	if err := s.readInput(r, &in); err != nil {
		s.fail(w, r, err)
		return
	}
	s.assignAndAnswer(w, r, v, strings.TrimSpace(in.MatterID), strings.TrimSpace(in.ContactID))
}

// deletePage asks to confirm deleting one text, or a whole conversation, as spam.
func (s *Server) deletePage(w http.ResponseWriter, r *http.Request, v viewer) {
	ctx := r.Context()
	c, cv, err := s.visibleConv(ctx, v, r.PathValue("id"))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if c.MatterID != "" {
		s.fail(w, r, errKeptAsRecord)
		return
	}
	d := pageData{Title: "Delete as spam?", Viewer: v, Conv: &cv, RequestKey: newKey(),
		Links: []link{{Href: pagePath("/conversations/"+c.ID, v.Token), Text: "Keep it and go back to the conversation"}}}
	if id := r.URL.Query().Get("message_id"); id != "" {
		msgs, err := s.messages(ctx, v.Token, c.ID)
		if err != nil {
			s.fail(w, r, err)
			return
		}
		for i := range msgs {
			if msgs[i].ID == id {
				d.Target = &msgs[i]
			}
		}
		if d.Target == nil {
			s.fail(w, r, notFound())
			return
		}
	}
	s.render(w, "delete", d)
}

// apiDelete deletes one text and its pictures, or a whole conversation, on no matter.
func (s *Server) apiDelete(w http.ResponseWriter, r *http.Request, v viewer) {
	var in struct {
		MessageID  string `json:"message_id"`
		Confirm    any    `json:"confirm"`
		RequestKey string `json:"request_key"`
	}
	if err := s.readInput(r, &in); err != nil {
		s.fail(w, r, err)
		return
	}
	ctx := r.Context()
	id := r.PathValue("id")
	if in.RequestKey != "" && in.MessageID == "" {
		// A repeated post of a delete that already went is answered as done, but only to
		// the person who sent it with the same request_key. Anyone else, and any id that
		// never was a conversation, gets not found.
		if _, err := s.loadConv(ctx, id); err != nil {
			var ie *inputError
			if !errors.As(err, &ie) || ie.Code != "not_found" {
				s.fail(w, r, err)
				return
			}
			var mine bool
			if err := s.c.DB.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM deleted_conversations WHERE id=$1 AND request_key=$2 AND user_id=$3)`,
				id, in.RequestKey, v.UserID).Scan(&mine); err != nil {
				s.fail(w, r, err)
				return
			}
			if !mine {
				s.fail(w, r, notFound())
				return
			}
			s.done(w, r, http.StatusOK, map[string]any{"deleted": zero}, "Those texts are already deleted.", nil)
			return
		}
	}
	c, _, err := s.visibleConv(ctx, v, id)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if c.MatterID != "" {
		s.fail(w, r, errKeptAsRecord)
		return
	}
	if !confirmed(in.Confirm) {
		s.fail(w, r, unprocessable("Confirm the delete: send confirm true."))
		return
	}
	if in.MessageID != "" && in.RequestKey != "" {
		// A repeated post of a text delete that already went is answered as done, but only
		// to the person who sent it with the same request_key. Any other text id, person or
		// key gets not found.
		var mine bool
		if err := s.c.DB.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM deleted_messages WHERE id=$1 AND conversation_id=$2 AND request_key=$3 AND user_id=$4)
			AND NOT EXISTS (SELECT 1 FROM messages WHERE id=$1)`, in.MessageID, c.ID, in.RequestKey, v.UserID).Scan(&mine); err != nil {
			s.fail(w, r, err)
			return
		}
		if mine {
			s.done(w, r, http.StatusOK, map[string]any{"deleted": zero}, "That text is already deleted.",
				[]link{{Href: pagePath("/conversations/"+c.ID, v.Token), Text: "Back to the conversation"}})
			return
		}
	}
	n, err := s.deleteUnlinked(ctx, c.ID, in.MessageID, v.UserID, in.RequestKey)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if in.MessageID != "" {
		s.done(w, r, http.StatusOK, map[string]any{"deleted": n, "conversation_id": c.ID}, "The text and its pictures are deleted.",
			[]link{{Href: pagePath("/conversations/"+c.ID, v.Token), Text: "Back to the conversation"}})
		return
	}
	s.done(w, r, http.StatusOK, map[string]any{"deleted": n}, "The conversation is deleted with "+countTexts(n)+" and their pictures.", nil)
}

func confirmed(v any) bool {
	switch x := v.(type) {
	case bool:
		return x
	case string:
		x = strings.ToLower(strings.TrimSpace(x))
		return x == "true" || x == "yes" || x == "on" || x == "1"
	}
	return false
}

func countTexts(n int) string {
	if n == one {
		return "1 text"
	}
	return strconv.Itoa(n) + " texts"
}
