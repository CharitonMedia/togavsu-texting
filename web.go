package texting

import (
	"context"
	"encoding/json"
	"errors"
	"html/template"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/CharitonMedia/togavsu/pkg/modulekit"
)

// viewer is the person (or agent) the core's context token names.
type viewer struct {
	UserID      string
	Roles       []string
	MatterID    string
	Token       string
	SessionCSRF string
}

func (v viewer) has(roles ...string) bool {
	for _, have := range v.Roles {
		for _, want := range roles {
			if have == want {
				return true
			}
		}
	}
	return false
}

func (v viewer) firm() bool    { return v.has(roleAdmin, roleAttorney, roleStaff) }
func (v viewer) IsAdmin() bool { return v.has(roleAdmin) }

type viewerKey struct{}

func tokenFrom(ctx context.Context) string { v, _ := ctx.Value(viewerKey{}).(viewer); return v.Token }

func contextToken(r *http.Request) string {
	if t := r.URL.Query().Get("context"); t != "" {
		return t
	}
	if t := r.Header.Get(ContextHeader); t != "" {
		return t
	}
	if formRequest(r) {
		if err := r.ParseForm(); err == nil {
			return r.PostFormValue("context")
		}
	}
	return ""
}

func formRequest(r *http.Request) bool {
	return strings.HasPrefix(r.Header.Get("Content-Type"), "application/x-www-form-urlencoded")
}

var errNoViewer = errors.New("sign in through Togavsu")

// errCoreDown is a context check the core couldn't answer (unreachable, or a 5xx). It is
// not a refusal of the token, so the caller is told to try again, not to sign in.
var errCoreDown = errors.New("togavsu didn't answer the context check")

func (s *Server) viewer(r *http.Request) (viewer, error) {
	tok := contextToken(r)
	if tok == "" {
		return viewer{}, errNoViewer
	}
	csrf := r.Header.Get(modulekit.FrameSessionCSRFHeader)
	if csrf == "" && formRequest(r) {
		// The core checked the form's own csrf field before forwarding the post, so a
		// page drawn in answer (the quiet-hours confirm) carries the same token on.
		csrf = r.PostFormValue("csrf")
	}
	return s.verifyContext(r.Context(), tok, csrf)
}

func (s *Server) verifyContext(ctx context.Context, tok, csrf string) (viewer, error) {
	var out struct {
		UserID   string   `json:"viewer_user_id"`
		Roles    []string `json:"roles"`
		MatterID *string  `json:"matter_id"`
	}
	if err := s.call(ctx, http.MethodPost, "/api/v1/modules/"+ID+"/context-tokens/verify", tok, nil, &out); err != nil {
		var ae *apiError
		if !errors.As(err, &ae) || ae.Status >= http.StatusInternalServerError {
			return viewer{}, errCoreDown
		}
		return viewer{}, errNoViewer
	}
	v := viewer{UserID: out.UserID, Roles: out.Roles, Token: tok, SessionCSRF: csrf}
	if out.MatterID != nil {
		v.MatterID = *out.MatterID
	}
	return v, nil
}

type inputError struct {
	Status int
	Code   string
	Msg    string
	Field  string
	Extra  map[string]any
	// Retry marks a send that failed for a temporary reason; the same send may be tried again.
	Retry bool
}

func (e *inputError) Error() string { return e.Msg }

func notFound() error {
	return &inputError{Status: http.StatusNotFound, Code: "not_found", Msg: "That isn't here, or you don't have access to it."}
}

func coreUnavailable() error {
	return &inputError{Status: http.StatusServiceUnavailable, Code: "core_unavailable", Msg: "Togavsu didn't answer. Try again in a minute."}
}

func unprocessable(msg string) error {
	return &inputError{Status: http.StatusUnprocessableEntity, Code: "validation_failed", Msg: msg}
}

func conflict(code, msg string) error {
	return &inputError{Status: http.StatusConflict, Code: code, Msg: msg}
}

func forbidden(msg string) error {
	return &inputError{Status: http.StatusForbidden, Code: "forbidden", Msg: msg}
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func (s *Server) guard(adminOnly bool, h func(http.ResponseWriter, *http.Request, viewer)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		v, err := s.viewer(r)
		if errors.Is(err, errCoreDown) {
			s.fail(w, r, coreUnavailable())
			return
		}
		if err != nil {
			s.fail(w, r, &inputError{Status: http.StatusUnauthorized, Code: "unauthorized", Msg: "Open Texting from Togavsu so it knows who you are."})
			return
		}
		if !v.firm() {
			s.fail(w, r, notFound())
			return
		}
		if adminOnly && !v.IsAdmin() {
			s.fail(w, r, forbidden("Only a firm admin can do this."))
			return
		}
		ctx := context.WithValue(withSettingsCache(r.Context()), viewerKey{}, v)
		h(w, r.WithContext(ctx), v)
	}
}

// fail answers an error: JSON for agents, a plain page for a browser form or page.
func (s *Server) fail(w http.ResponseWriter, r *http.Request, err error) {
	status, code, msg := http.StatusInternalServerError, "internal", "Something went wrong. Try again, and tell your admin if it keeps happening."
	extra := map[string]any{}
	var ie *inputError
	var ae *apiError
	switch {
	case errors.As(err, &ie):
		status, code, msg = ie.Status, ie.Code, ie.Msg
		for k, v := range ie.Extra {
			extra[k] = v
		}
	case errors.As(err, &ae):
		status, code, msg = ae.Status, ae.Code, ae.Message
		if status == http.StatusNotFound || status == http.StatusForbidden {
			status, code, msg = http.StatusNotFound, "not_found", "That isn't here, or you don't have access to it."
		}
	default:
		s.c.Log.Printf("texting: %v", err)
	}
	if wantsHTML(r) {
		s.renderStatus(w, status, "result", pageData{Title: "That didn't work", Error: msg, Viewer: viewerOf(r), Links: backLinks(r)})
		return
	}
	body := map[string]any{"code": code, "message": msg}
	for k, v := range extra {
		body[k] = v
	}
	writeJSON(w, status, body)
}

func viewerOf(r *http.Request) viewer { v, _ := r.Context().Value(viewerKey{}).(viewer); return v }

// wantsHTML is true for a browser page or a browser form post.
func wantsHTML(r *http.Request) bool {
	if formRequest(r) {
		return true
	}
	if r.Method == http.MethodGet && !strings.HasPrefix(strings.TrimPrefix(r.URL.Path, Prefix), "/api/") {
		return true
	}
	return false
}

// readInput decodes JSON, or a urlencoded form into the same struct.
func (s *Server) readInput(r *http.Request, v any) error {
	if formRequest(r) {
		if err := r.ParseForm(); err != nil {
			return unprocessable("The form couldn't be read. Reload the page and try again.")
		}
		m := map[string]any{}
		for k, vals := range r.PostForm {
			if k == "context" || k == "csrf" {
				continue
			}
			if strings.HasSuffix(k, "[]") || k == "file_ids" {
				m[strings.TrimSuffix(k, "[]")] = vals
				continue
			}
			m[k] = vals[len(vals)-one]
		}
		b, _ := json.Marshal(m)
		if err := json.Unmarshal(b, v); err != nil {
			return unprocessable("The form couldn't be read. Reload the page and try again.")
		}
		return nil
	}
	defer r.Body.Close()
	dec := json.NewDecoder(io.LimitReader(r.Body, int64(maxBodyBytes)))
	if err := dec.Decode(v); err != nil && err != io.EOF {
		return unprocessable("The request body isn't JSON this endpoint can read.")
	}
	return nil
}

// done answers a successful action: JSON for agents, a plain result page with links for forms.
func (s *Server) done(w http.ResponseWriter, r *http.Request, code int, body any, message string, links []link) {
	if formRequest(r) {
		s.renderStatus(w, http.StatusOK, "result", pageData{Title: "Done", Message: message, Viewer: viewerOf(r), Links: append(links, backLinks(r)...)})
		return
	}
	writeJSON(w, code, body)
}

type link struct {
	Href string
	Text string
}

// backLinks always leads back to the inbox.
func backLinks(r *http.Request) []link {
	v := viewerOf(r)
	return []link{{Href: pagePath("/", v.Token), Text: "Back to Texts"}}
}

// pagePath is a module page address with the viewer's context token.
func pagePath(p, tok string) string {
	sep := "?"
	if strings.Contains(p, "?") {
		sep = "&"
	}
	return Prefix + p + sep + "context=" + url.QueryEscape(tok)
}

func (s *Server) static(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if name != "style.css" {
		http.NotFound(w, r)
		return
	}
	b, err := pagesFS.ReadFile("pages/" + name)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/css; charset=utf-8")
	_, _ = w.Write(b)
}

// pageData is the data every template gets.
type pageData struct {
	Title        string
	Message      string
	Error        string
	Warning      string
	Viewer       viewer
	Links        []link
	Filter       string
	Matter       *matterBrief
	Convs        []convView
	NextPage     string
	Conv         *convView
	Messages     []messageView
	Moves        []moveView
	Candidates   []candidate
	Snippets     []snippetView
	Files        []fileView
	Users        []userView
	Settings     []settingRow
	Numbers      []numberView
	Usage        []usageView
	Providers    []string
	Contacts     []composeTarget
	ContactID    string
	Consent      *consentView
	Consents     []consentView
	SendKey      string
	SecureNote   string
	PortalHint   bool
	Unread       int
	TextingOff   bool
	NoProvider   bool
	Body         string
	ConfirmQuiet bool
	Quiet        string
	Choices      *assignChoices
	Target       *messageView
	RequestKey   string
	UnlinkedDays string
	// L is the screen's layout (layouts.go); Panel is the panel being drawn.
	L     screen
	Panel string
}

func (s *Server) render(w http.ResponseWriter, name string, data pageData) {
	s.renderStatus(w, http.StatusOK, name, data)
}

func (s *Server) renderStatus(w http.ResponseWriter, status int, name string, data pageData) {
	tmpl, err := template.New("").Funcs(template.FuncMap{
		"page":   func(p string) string { return pagePath(p, data.Viewer.Token) },
		"prefix": func() string { return Prefix },
		"phone":  displayPhone,
		"when":   func(t time.Time) string { return t.Format("Jan 2 3:04 PM") },
		"panel": func(d pageData, id string) pageData {
			d.Panel = id
			return d
		},
		"coreCSS": func() string { return modulekit.CoreStylesheet },
	}).ParseFS(pagesFS, "pages/*.html")
	if err != nil {
		http.Error(w, "The page template is broken.", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	if err := tmpl.ExecuteTemplate(w, name, data); err != nil {
		s.c.Log.Printf("texting: render %s: %v", name, err)
	}
}
