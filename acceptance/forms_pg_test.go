package acceptance

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/CharitonMedia/togavsu/pkg/modulekit/coretest"
	"golang.org/x/net/html"
)

func sha(b []byte) string { s := sha256.Sum256(b); return hex.EncodeToString(s[:]) }

func itoa(n int) string { return strconv.Itoa(n) }

// htmlForm is one <form> as a browser would submit it: its action and every field it
// carries with the value the browser would send.
type htmlForm struct {
	Action string
	Method string
	Button string
	Fields url.Values
	Text   []string // names of visible text inputs and textareas, for the test to fill
}

func attr(n *html.Node, key string) (string, bool) {
	for _, a := range n.Attr {
		if a.Key == key {
			return a.Val, true
		}
	}
	return "", false
}

func textOf(n *html.Node) string {
	var b strings.Builder
	var walk func(*html.Node)
	walk = func(n *html.Node) {
		if n.Type == html.TextNode {
			b.WriteString(n.Data)
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(n)
	return strings.TrimSpace(b.String())
}

// forms parses every form on a page.
func forms(t *testing.T, page string) []htmlForm {
	t.Helper()
	doc, err := html.Parse(strings.NewReader(page))
	if err != nil {
		t.Fatal(err)
	}
	out := []htmlForm{}
	var inForm func(*html.Node, *htmlForm)
	inForm = func(n *html.Node, f *htmlForm) {
		if n.Type == html.ElementNode {
			name, _ := attr(n, "name")
			switch n.Data {
			case "input":
				typ, _ := attr(n, "type")
				val, _ := attr(n, "value")
				_, checked := attr(n, "checked")
				switch typ {
				case "checkbox", "radio":
					if checked && name != "" {
						f.Fields.Add(name, val)
					}
				case "submit", "button":
				default:
					if name != "" {
						f.Fields.Add(name, val)
						if typ != "hidden" {
							f.Text = append(f.Text, name)
						}
					}
				}
			case "textarea":
				if name != "" {
					f.Fields.Add(name, textOf(n))
					f.Text = append(f.Text, name)
				}
				return
			case "select":
				chosen, first := "", ""
				var opts func(*html.Node)
				opts = func(o *html.Node) {
					if o.Type == html.ElementNode && o.Data == "option" {
						v, ok := attr(o, "value")
						if !ok {
							v = textOf(o)
						}
						if first == "" {
							first = v
						}
						if _, sel := attr(o, "selected"); sel {
							chosen = v
						}
					}
					for c := o.FirstChild; c != nil; c = c.NextSibling {
						opts(c)
					}
				}
				opts(n)
				if chosen == "" {
					chosen = first
				}
				if name != "" {
					f.Fields.Add(name, chosen)
				}
				return
			case "button":
				f.Button = textOf(n)
			}
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			inForm(c, f)
		}
	}
	var walk func(*html.Node)
	walk = func(n *html.Node) {
		if n.Type == html.ElementNode && n.Data == "form" {
			f := htmlForm{Fields: url.Values{}}
			f.Action, _ = attr(n, "action")
			f.Method, _ = attr(n, "method")
			inForm(n, &f)
			out = append(out, f)
			return
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(doc)
	return out
}

func findForm(t *testing.T, fs []htmlForm, actionSuffix string) htmlForm {
	t.Helper()
	for _, f := range fs {
		if strings.HasSuffix(f.Action, actionSuffix) {
			return f
		}
	}
	acts := []string{}
	for _, f := range fs {
		acts = append(acts, f.Action)
	}
	t.Fatalf("no form posting to %s among %v", actionSuffix, acts)
	return htmlForm{}
}

// submit posts exactly the form's fields, as a browser does, to the form's action.
func (k *kit) submit(u *coretest.User, f htmlForm) coretest.Resp {
	k.t.Helper()
	if strings.ToLower(f.Method) != "post" {
		k.t.Fatalf("form %s isn't a post", f.Action)
	}
	if f.Fields.Get("csrf") == "" || f.Fields.Get("context") == "" {
		k.t.Fatalf("form %s lacks its csrf or context field: %v", f.Action, f.Fields)
	}
	// A browser sends no X-CSRF-Token header with a plain form: the form's own csrf
	// field is the token, so the session client's header is left off.
	browser := *u.Client
	browser.CSRF = ""
	return browser.Raw("POST", f.Action, []byte(f.Fields.Encode()), "Content-Type", "application/x-www-form-urlencoded")
}

// page opens a Texting page as who, the way the core's frame does.
func (k *kit) page(who, path string) (coretest.Resp, []htmlForm) {
	k.t.Helper()
	r := k.want(k.doTok(k.As(who), k.ctx(who, ""), http.MethodGet, path, nil), http.StatusOK)
	return r, forms(k.t, r.Body)
}

// plainResult checks a form's answer is a plain page with links, never JSON.
func plainResult(t *testing.T, r coretest.Resp, want string) {
	t.Helper()
	if r.Code != http.StatusOK || strings.HasPrefix(strings.TrimSpace(r.Body), "{") || !strings.Contains(r.Body, "<a href=") || !strings.Contains(r.Body, want) {
		t.Fatalf("result page %d: %s", r.Code, r.Body)
	}
}

// The thread page's forms work as a browser submits them: Record consent, Send, Assign,
// Mark done (MOD-TXT-03 through the screen).
func TestThreadFormsSubmitAsBrowser(t *testing.T) {
	k, w := setup(t)
	k.Admin.Must(http.StatusOK, "PATCH", "/api/v1/settings/firm.name", map[string]any{"value": "Example Law LLC"})
	k.want(k.do(coretest.Admin, "POST", "/api/snippets", map[string]any{"title": "Office hours", "body": "We're open 9 to 5."}), http.StatusOK)
	// A staff text with no consent is held, then released from the thread's form.
	k.want(k.do(coretest.Staff, "POST", "/api/matters/"+w.Matter+"/send", map[string]any{"contact_id": w.Avery, "body": "First note"}), http.StatusOK)
	conv := k.convFor(averyNumber)
	staff := k.As(coretest.Staff)
	page, fs := k.page(coretest.Staff, "/conversations/"+conv)
	if !strings.Contains(page.Body, "Use the client portal for anything confidential") || !strings.Contains(page.Body, "No consent on record") {
		t.Fatalf("thread page: %s", page.Body)
	}
	cf := findForm(t, fs, "/api/consent")
	cf.Fields.Set("how", "Said yes at intake")
	plainResult(t, k.submit(staff, cf), "Consent is recorded")
	if len(k.fakes[providerA].Sends()) != 1 {
		t.Fatal("the held text didn't go after Record consent")
	}
	_, fs = k.page(coretest.Staff, "/conversations/"+conv)
	sf := findForm(t, fs, "/api/conversations/"+conv+"/send")
	if sf.Fields.Get("send_key") == "" {
		t.Fatal("the compose form has no send key")
	}
	sf.Fields.Set("body", "See you Monday.")
	sf.Fields.Set("snippet_id", k.str(`SELECT id FROM snippets`))
	plainResult(t, k.submit(staff, sf), "Your text was sent")
	// The browser's back button and a second press send nothing more.
	plainResult(t, k.submit(staff, sf), "Your text was sent")
	sends := k.fakes[providerA].Sends()
	if len(sends) != 2 || sends[1].Body != "See you Monday. We're open 9 to 5." {
		t.Fatalf("sends %+v", sends)
	}
	af := findForm(t, fs, "/api/conversations/"+conv+"/assign")
	af.Fields.Set("user_id", k.Staff.ID)
	plainResult(t, k.submit(staff, af), "assigned to")
	df := findForm(t, fs, "/api/conversations/"+conv+"/done")
	plainResult(t, k.submit(staff, df), "The conversation is done")
	if got := k.str(`SELECT state FROM conversations WHERE id=$1`, conv); got != "done" {
		t.Fatalf("state %s", got)
	}
}

// Triage forms: link to a candidate matter, and a new contact from the number.
func TestTriageFormsSubmitAsBrowser(t *testing.T) {
	k, w := setup(t)
	k.received(providerA, "a-in-f1", strangerNum, "New client here")
	conv := k.convFor(strangerNum)
	staff := k.As(coretest.Staff)
	_, fs := k.page(coretest.Staff, "/conversations/"+conv)
	nf := findForm(t, fs, "/new-contact")
	nf.Fields.Set("given_name", "Avery")
	nf.Fields.Set("family_name", "Newcomer")
	r := k.submit(staff, nf)
	if r.Code != http.StatusOK || !strings.Contains(r.Body, "new contact has this number") {
		t.Fatalf("new contact: %d %s", r.Code, r.Body)
	}
	contact := k.str(`SELECT contact_id FROM conversations WHERE id=$1`, conv)
	k.party(w.Matter, contact, "client")
	_, fs = k.page(coretest.Staff, "/conversations/"+conv)
	lf := findForm(t, fs, "/link")
	if lf.Fields.Get("matter_id") != w.Matter {
		t.Fatalf("link form %v", lf.Fields)
	}
	plainResult(t, k.submit(staff, lf), "linked to")
	if got := k.str(`SELECT COALESCE(matter_id,'') FROM conversations WHERE id=$1`, conv); got != w.Matter {
		t.Fatal("not linked")
	}
}

// Matter tab compose and the quiet-hours confirm page, as a browser submits them.
func TestMatterTabAndQuietConfirmForms(t *testing.T) {
	k, w := setup(t)
	k.settings(map[string]any{"require_consent": false})
	att := k.As(coretest.Attorney)
	tok := k.ctx(coretest.Attorney, w.Matter)
	r := k.want(k.doTok(att, tok, http.MethodGet, "/matter", nil), http.StatusOK)
	if !strings.Contains(r.Body, "Avery Sample") || !strings.Contains(r.Body, "secure messages") {
		t.Fatalf("matter tab: %s", r.Body)
	}
	mf := findForm(t, forms(t, r.Body), "/api/matters/"+w.Matter+"/send")
	mf.Fields.Set("body", "Your court date is set.")
	loc, _ := time.LoadLocation("America/Chicago")
	n := time.Now().In(loc)
	k.clock.Set(time.Date(n.Year(), n.Month(), n.Day(), 22, 0, 0, 0, loc))
	confirm := k.submit(att, mf)
	if confirm.Code != http.StatusOK || !strings.Contains(confirm.Body, "quiet hours") {
		t.Fatalf("confirm page %d: %s", confirm.Code, confirm.Body)
	}
	if len(k.fakes[providerA].Sends()) != 0 {
		t.Fatal("sent before the confirm")
	}
	cf := findForm(t, forms(t, confirm.Body), "/send")
	plainResult(t, k.submit(att, cf), "Your text was sent")
	if s := k.fakes[providerA].Sends(); len(s) != 1 || s[0].Body != "Your court date is set." {
		t.Fatalf("sends %+v", s)
	}
}

// The admin page's forms save settings, numbers and snippets as a browser submits them.
func TestAdminFormsSubmitAsBrowser(t *testing.T) {
	k, _ := setup(t)
	admin := k.As(coretest.Admin)
	page, fs := k.page(coretest.Admin, "/admin")
	if !strings.Contains(page.Body, firmNumberA) && !strings.Contains(page.Body, "(555) 555-0150") {
		t.Fatalf("admin page lacks the firm number: %s", page.Body)
	}
	sf := findForm(t, fs, "/api/settings")
	sf.Fields.Set("quiet_hours_start", "21:00")
	sf.Fields.Del("require_consent") // untick the box
	plainResult(t, k.submit(admin, sf), "Texting settings are saved")
	var rows struct {
		Data []struct{ Key, Value string } `json:"data"`
	}
	k.decode(k.want(k.do(coretest.Admin, "GET", "/api/settings", nil), http.StatusOK), &rows)
	got := map[string]string{}
	for _, r := range rows.Data {
		got[r.Key] = r.Value
	}
	if got["quiet_hours_start"] != "21:00" || got["require_consent"] != "false" || got["texting_on"] != "true" || got["provider"] != providerA {
		t.Fatalf("settings after the form: %v", got)
	}
	bad := findForm(t, fs, "/api/settings")
	bad.Fields.Set("quiet_hours_end", "25:99")
	r := k.submit(admin, bad)
	if r.Code != http.StatusUnprocessableEntity || !strings.Contains(r.Body, "Quiet hours need 24-hour time") {
		t.Fatalf("bad setting: %d %s", r.Code, r.Body)
	}
	nf := findForm(t, fs, "/api/numbers/"+k.str(`SELECT id FROM numbers WHERE e164=$1`, firmNumberA))
	nf.Fields.Set("user_id", k.Attorney.ID)
	plainResult(t, k.submit(admin, nf), "The number is saved")
	if k.str(`SELECT COALESCE(user_id,'') FROM numbers WHERE e164=$1`, firmNumberA) != k.Attorney.ID {
		t.Fatal("number not assigned")
	}
	snf := findForm(t, fs, "/api/snippets")
	snf.Fields.Set("title", "Directions")
	snf.Fields.Set("body", "Park behind the building.")
	plainResult(t, k.submit(admin, snf), "The snippet is saved")
	// Staff can't open the admin page.
	if r := k.do(coretest.Staff, "GET", "/admin", nil); r.Code != http.StatusForbidden {
		t.Fatalf("staff admin page: %d", r.Code)
	}
}
