package texting

import (
	"crypto/rand"
	"encoding/hex"
	"net/http"
	"strings"
)

type route struct {
	Method  string
	Path    string
	Summary string
	Admin   bool
	// OpID and Body, when set, make the route a module tool for agents: openapi.json
	// lists its operationId, the context token header as its security, its JSON body
	// and an Idempotency-Key header (layoutapi.go).
	OpID    string
	Body    map[string]any
	h       func(http.ResponseWriter, *http.Request, viewer)
	handler http.HandlerFunc
}

func (s *Server) routes() []route {
	rs := []route{
		{Method: "GET", Path: "/{$}", Summary: "Texts inbox page", h: s.inboxPage},
		{Method: "GET", Path: "/conversations/{id}", Summary: "Conversation thread page", h: s.threadPage},
		{Method: "GET", Path: "/conversations/{id}/assign-matter", Summary: "Assign to matter page for a conversation on no matter", h: s.assignPage},
		{Method: "GET", Path: "/conversations/{id}/delete", Summary: "Confirm deleting a text (message_id) or a whole conversation on no matter as spam", h: s.deletePage},
		{Method: "GET", Path: "/matter", Summary: "Matter Texts tab", h: s.matterPage},
		{Method: "GET", Path: "/contact-texts", Summary: "Contact phone row Texts panel", h: s.contactPage},
		{Method: "GET", Path: "/widget/unread", Summary: "Unread texts widget", h: s.widgetPage},
		{Method: "GET", Path: "/admin", Summary: "Texting admin page", Admin: true, h: s.adminPage},

		{Method: "GET", Path: "/api/conversations", Summary: "List conversations (filter=all|mine|shared|triage|done), 200 at a time; pass next as cursor for the next page", h: s.apiConversations},
		{Method: "GET", Path: "/api/conversations/{id}", Summary: "Read a conversation with its messages, notes, consent and triage candidates", h: s.apiConversation},
		{Method: "POST", Path: "/api/conversations/{id}/send", Summary: "Send a text on a conversation (body, file_ids, snippet_id, confirm_quiet, send_key)", h: s.apiSend},
		{Method: "POST", Path: "/api/conversations/{id}/link", Summary: "Link a conversation to a contact and matter (matter_id, contact_id); same as assign-matter", h: s.apiLink},
		{Method: "GET", Path: "/api/conversations/{id}/matter-choices", Summary: "Contacts and matters a conversation can be assigned to (contact_id, contact_q to search contacts, q to search matters)", h: s.apiMatterChoices},
		{Method: "POST", Path: "/api/conversations/{id}/assign-matter", Summary: "Assign a conversation on no matter to a matter (matter_id, contact_id). Every text and picture on it is filed on the matter as a record, and the conversation can't move again", h: s.apiAssignMatter},
		{Method: "POST", Path: "/api/conversations/{id}/delete", Summary: "Delete a text (message_id) or the whole conversation as spam, only while it is on no matter (confirm true, request_key)", h: s.apiDelete},
		{Method: "POST", Path: "/api/conversations/{id}/assign", Summary: "Assign a conversation to a user (user_id, empty to clear)", h: s.apiAssign},
		{Method: "POST", Path: "/api/conversations/{id}/done", Summary: "Mark a conversation done", h: s.apiDone},
		{Method: "POST", Path: "/api/conversations/{id}/reopen", Summary: "Reopen a done conversation", h: s.apiReopen},
		{Method: "POST", Path: "/api/conversations/{id}/not-client", Summary: "Mark a conversation not client business", h: s.apiNotClient},
		{Method: "POST", Path: "/api/conversations/{id}/new-contact", Summary: "Make a new contact from a conversation (given_name, family_name)", h: s.apiNewContact},
		{Method: "POST", Path: "/api/conversations/{id}/read", Summary: "Mark a conversation read", h: s.apiRead},
		{Method: "GET", Path: "/api/matters/{matter_id}/conversations", Summary: "List a matter's conversations and the contacts that can be texted", h: s.apiMatterConversations},
		{Method: "POST", Path: "/api/matters/{matter_id}/send", Summary: "Text a contact on a matter (contact_id, body, file_ids, confirm_quiet, send_key)", h: s.apiMatterSend},
		{Method: "GET", Path: "/api/contacts/{contact_id}/conversations", Summary: "List a contact's conversations and consent", h: s.apiContactConversations},
		{Method: "GET", Path: "/api/consent", Summary: "Read a number's consent (e164)", h: s.apiConsentRead},
		{Method: "POST", Path: "/api/consent", Summary: "Record a number's consent (e164 or conversation_id, how, source) and send held texts", h: s.apiConsent},
		{Method: "GET", Path: "/api/unread", Summary: "Unread texts for the viewer", h: s.apiUnread},
		{Method: "GET", Path: "/api/snippets", Summary: "List saved snippets", h: s.apiSnippets},
		{Method: "POST", Path: "/api/snippets", Summary: "Save a snippet (title, body)", Admin: true, h: s.apiSnippetSave},
		{Method: "POST", Path: "/api/snippets/{id}/delete", Summary: "Delete a snippet", Admin: true, h: s.apiSnippetDelete},
		{Method: "GET", Path: "/api/numbers", Summary: "List firm numbers", Admin: true, h: s.apiNumbers},
		{Method: "POST", Path: "/api/numbers/refresh", Summary: "Read numbers from every linked provider", Admin: true, h: s.apiNumbersRefresh},
		{Method: "POST", Path: "/api/numbers/{id}", Summary: "Set a number shared or assigned (shared, user_id, label)", Admin: true, h: s.apiNumberSave},
		{Method: "GET", Path: "/api/usage", Summary: "Monthly message count and cost", Admin: true, h: s.apiUsage},
		{Method: "GET", Path: "/api/settings", Summary: "Read texting settings with defaults and help", Admin: true, h: s.apiSettings},
		{Method: "POST", Path: "/api/settings", Summary: "Save texting settings", Admin: true, h: s.apiSettingsSave},
		{Method: "POST", Path: "/api/release", Summary: "Release Texting's link to a trashed file (file_id) on a conversation on no matter so the core can purge it. A matter's texts, pictures and files are kept as records: release by matter_id, or of a file a text on a matter holds, is always refused", Admin: true, h: s.apiRelease},
	}
	rs = append(rs, s.layoutRoutes()...)
	for i := range rs {
		rs[i].handler = s.guard(rs[i].Admin, rs[i].h)
		if rs[i].OpID != "" {
			rs[i].handler = s.needsCore(rs[i].handler)
		}
	}
	rs = append(rs,
		route{Method: "GET", Path: "/api/openapi.json", Summary: "This document", handler: s.openapi},
		route{Method: "GET", Path: "/api/{$}", Summary: "API index", handler: s.openapi},
	)
	return rs
}

func (s *Server) openapi(w http.ResponseWriter, r *http.Request) {
	paths := map[string]any{}
	for _, rt := range s.routes() {
		if !strings.HasPrefix(rt.Path, "/api/") || strings.HasSuffix(rt.Path, "{$}") {
			continue
		}
		p, _ := paths[rt.Path].(map[string]any)
		if p == nil {
			p = map[string]any{}
			paths[rt.Path] = p
		}
		op := map[string]any{
			"summary":    rt.Summary,
			"parameters": []any{map[string]any{"name": "context", "in": "query", "required": rt.OpID == "", "schema": map[string]string{"type": "string"}, "description": "Context token from POST /api/v1/modules/texting/context-tokens"}},
			"responses":  map[string]any{"200": map[string]any{"description": "OK"}, "404": map[string]any{"description": "Not found or not visible to the viewer"}},
		}
		if rt.OpID != "" {
			op["operationId"] = rt.OpID
			op["security"] = []any{map[string]any{"contextToken": []any{}}}
			if rt.Method != http.MethodGet {
				op["parameters"] = append(op["parameters"].([]any), map[string]any{"name": "Idempotency-Key", "in": "header", "required": false, "schema": map[string]string{"type": "string"},
					"description": "Passed on to Togavsu, so a retried change is made once"})
			}
		}
		for _, seg := range strings.Split(rt.Path, "/") {
			if strings.HasPrefix(seg, "{") {
				name := strings.Trim(seg, "{}")
				op["parameters"] = append(op["parameters"].([]any), map[string]any{"name": name, "in": "path", "required": true, "schema": map[string]string{"type": "string"}})
			}
		}
		if rt.Body != nil {
			op["requestBody"] = map[string]any{"required": false, "content": map[string]any{"application/json": map[string]any{"schema": rt.Body}}}
		} else if rt.Method == http.MethodPost && rt.OpID == "" {
			op["requestBody"] = map[string]any{"content": map[string]any{
				"application/json":                  map[string]any{"schema": map[string]string{"type": "object"}},
				"application/x-www-form-urlencoded": map[string]any{"schema": map[string]string{"type": "object"}},
			}}
		}
		if rt.Admin {
			op["description"] = "Firm admins only."
		}
		p[strings.ToLower(rt.Method)] = op
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"openapi": "3.0.3",
		"info":    map[string]any{"title": "Texting", "version": Version},
		"servers": []any{map[string]string{"url": Prefix}},
		"paths":   paths,
		"components": map[string]any{"securitySchemes": map[string]any{"contextToken": map[string]any{
			"type": "apiKey", "in": "header", "name": ContextHeader, "description": "Context token from POST /api/v1/modules/texting/context-tokens"}}},
	})
}

// needsCore answers that Togavsu isn't available, without calling it, when Texting has
// no core address or token: the layout endpoints can do nothing without both.
func (s *Server) needsCore(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.c.Core == "" || s.c.Token == "" {
			s.fail(w, r, coreUnavailable())
			return
		}
		h(w, r)
	}
}

// newKey is a server-made idempotency key for a compose form.
func newKey() string {
	b := make([]byte, uuidEnd)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
