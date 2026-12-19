package acceptance

import (
	"html"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"

	"github.com/CharitonMedia/togavsu/pkg/modulekit"
	"github.com/CharitonMedia/togavsu/pkg/modulekit/coretest"

	texting "github.com/CharitonMedia/togavsu-texting"
)

var (
	panelAttr = regexp.MustCompile(`data-panel="([a-z-]+)"`)
	backField = regexp.MustCompile(`name="back" value="(/m/texting/[^"]*)"`)
)

// drawnPanels is a screen's panel order: the main column, "|", the side column.
func drawnPanels(body string) string {
	main, side, _ := strings.Cut(body, `class="matter-side"`)
	ids := func(s string) string {
		var out []string
		for _, m := range panelAttr.FindAllStringSubmatch(s, -1) {
			out = append(out, m[1])
		}
		return strings.Join(out, " ")
	}
	return ids(main) + "|" + ids(side)
}

// Every Texting screen is a layout page: it is listed for agents, draws its panels in
// the manifest's order with the setup bar, and a Customize change made through the
// screen's forms changes the drawn order for that person only. An agent's write through
// the layout API changes the screen the same way, and a core that can't answer leaves
// the screen in the standard order with no setup bar.
func TestScreensArrangePerPerson(t *testing.T) {
	k, w := setup(t)
	list := k.want(k.As(coretest.Staff).Do(http.MethodGet, "/api/v1/layout-pages?limit=200", nil), http.StatusOK)
	for _, page := range []string{"inbox", "thread", "matter", "contact", "admin", "assign"} {
		if !strings.Contains(list.Body, `"id":"`+modulekit.LayoutPageID(texting.ID, page)+`"`) {
			t.Fatalf("page %s is not listed: %s", page, list.Body)
		}
	}
	k.received(providerA, "a-in-l1", strangerNum, "New client here")
	triage := k.convFor(strangerNum)
	k.settings(map[string]any{"require_consent": false})
	k.want(k.do(coretest.Staff, "POST", "/api/matters/"+w.Matter+"/send", map[string]any{"contact_id": w.Avery, "body": "First note"}), http.StatusOK)
	onMatter := k.convFor(averyNumber)

	open := func(who, tok, path string) string {
		t.Helper()
		if tok == "" {
			tok = k.ctx(who, "")
		}
		return k.want(k.doTok(k.As(who), tok, http.MethodGet, path, nil), http.StatusOK).Body
	}
	for _, c := range []struct{ who, matter, path, want string }{
		{coretest.Staff, "", "/", "filters list assign|"},
		{coretest.Staff, "", "/conversations/" + triage, "details texts consent send assign-matter link new-contact spam assign|"},
		{coretest.Staff, "", "/conversations/" + onMatter, "details texts consent send assign-matter assign|"},
		{coretest.Staff, "", "/conversations/" + triage + "/assign-matter", "contact find|"},
		{coretest.Staff, w.Matter, "/matter", "list send|"},
		{coretest.Staff, "", "/contact-texts?contact_id=" + w.Avery, "consent conversations|"},
		{coretest.Admin, "", "/admin", "settings numbers snippets usage|"},
	} {
		body := open(c.who, k.ctx(c.who, c.matter), c.path)
		if got := drawnPanels(body); got != c.want || !strings.Contains(body, `class="page-setups"`) || !strings.Contains(body, "Showing Standard layout") {
			t.Fatalf("%s as %s: drew %q, want %q: %s", c.path, c.who, got, c.want, body)
		}
	}

	// Staff customize the conversation screen in the frame.
	thread := "/conversations/" + onMatter
	tok := k.ctx(coretest.Staff, "")
	post := func(body string, form url.Values) {
		t.Helper()
		m := backField.FindStringSubmatch(body)
		if m == nil {
			t.Fatalf("no back field: %s", body)
		}
		form.Set("context", tok)
		form.Set("page", "thread")
		form.Set("edit", "1")
		form.Set("back", html.UnescapeString(m[1]))
		r := k.doTok(k.As(coretest.Staff), tok, http.MethodPost, "/layout/panel", form)
		if r.Code != http.StatusSeeOther || !strings.HasPrefix(r.Loc, "/m/"+texting.ID+thread+"?") {
			t.Fatalf("layout form: %d %s %s", r.Code, r.Loc, r.Body)
		}
	}
	body := open(coretest.Staff, tok, thread+"?edit=1")
	if !strings.Contains(body, `aria-label="Hide: Consent"`) || !strings.Contains(body, `id="hidden-panels"`) {
		t.Fatalf("customize buttons missing: %s", body)
	}
	post(body, url.Values{"panel": {"consent"}, "op": {"hide"}})
	post(body, url.Values{"panel": {"send"}, "op": {"up"}, "past": {"texts"}})
	post(body, url.Values{"panel": {"assign"}, "op": {"side"}})
	if got := drawnPanels(open(coretest.Staff, tok, thread)); got != "details send texts assign-matter|assign" {
		t.Fatalf("staff after changes: %q", got)
	}
	// The send form still works where staff moved it.
	if !strings.Contains(open(coretest.Staff, tok, thread), "/api/conversations/"+onMatter+"/send") {
		t.Fatal("the moved send panel lost its form")
	}
	if got := drawnPanels(open(coretest.Attorney, "", thread)); got != "details texts consent send assign-matter assign|" {
		t.Fatalf("attorney sees staff's arrangement: %q", got)
	}

	// An agent hides the conversation list on the attorney's inbox through the API.
	page := modulekit.LayoutPageID(texting.ID, "inbox")
	k.Attorney.Must(http.StatusOK, http.MethodPut, "/api/v1/me/layout?page="+page, map[string]any{"widgets": []map[string]any{
		{"widget_id": "filters", "x": 0, "y": 0, "w": 8, "h": 1}, {"widget_id": "list", "x": 0, "y": 1, "w": 8, "h": 1, "hidden": true},
		{"widget_id": "assign", "x": 0, "y": 2, "w": 8, "h": 1}}})
	if got := drawnPanels(open(coretest.Attorney, "", "/")); got != "filters assign|" {
		t.Fatalf("attorney inbox after agent write: %q", got)
	}
	if got := drawnPanels(open(coretest.Staff, "", "/")); got != "filters list assign|" {
		t.Fatalf("staff inbox changed by the attorney's write: %q", got)
	}

	// The core can't answer: the standard order, no setup bar, and the screen still works.
	k.future.failNext(http.MethodGet, "/api/v1/modules/"+texting.ID+"/layout-pages/thread", 0, 1, http.StatusServiceUnavailable)
	body = open(coretest.Staff, tok, thread+"?edit=1")
	if got := drawnPanels(body); got != "details texts consent send assign-matter assign|" || strings.Contains(body, "page-setups") || strings.Contains(body, "panel-ops") {
		t.Fatalf("fallback: %q %s", got, body)
	}
	if !strings.Contains(body, "/api/conversations/"+onMatter+"/send") {
		t.Fatal("fallback screen lost its send form")
	}
}

// Agents arrange Texting screens through /m/texting/api/layouts/, as the person the
// context token names, against the real core (the manifest's layouts:read and
// layouts:write). Opening a conversation with its Texts panel hidden leaves its texts
// unread; showing the panel again marks them read when the person opens it.
func TestLayoutAgentEndpointsAndHiddenTexts(t *testing.T) {
	k, _ := setup(t)
	k.received(providerA, "a-in-l2", strangerNum, "Are you there?")
	conv := k.convFor(strangerNum)
	unread := func() int {
		return k.count(`SELECT unread_count FROM conversations WHERE id=$1`, conv)
	}
	if unread() == 0 {
		t.Fatal("the new text isn't unread")
	}

	var a struct {
		Page   string `json:"page"`
		Panels []struct {
			ID     string `json:"id"`
			Hidden bool   `json:"hidden"`
		} `json:"panels"`
	}
	k.decode(k.want(k.do(coretest.Staff, http.MethodGet, "/api/layouts/thread", nil), http.StatusOK), &a)
	if a.Page != modulekit.LayoutPageID(texting.ID, "thread") || len(a.Panels) == 0 {
		t.Fatalf("arrangement: %+v", a)
	}
	k.decode(k.want(k.do(coretest.Staff, http.MethodPost, "/api/layouts/thread/panels/texts/hide", map[string]any{}), http.StatusOK), &a)
	hidden := false
	for _, p := range a.Panels {
		if p.ID == "texts" {
			hidden = p.Hidden
		}
	}
	if !hidden {
		t.Fatalf("texts panel not hidden: %+v", a)
	}
	k.want(k.do(coretest.Staff, http.MethodGet, "/api/layouts/nowhere", nil), http.StatusNotFound)

	body := k.want(k.do(coretest.Staff, http.MethodGet, "/conversations/"+conv, nil), http.StatusOK).Body
	if strings.Contains(drawnPanels(body), "texts") {
		t.Fatalf("hidden texts panel drawn: %s", drawnPanels(body))
	}
	if unread() == 0 {
		t.Fatal("opening the conversation with its texts hidden marked it read")
	}
	// The same screen opened with the context header alone (no context in the address)
	// still reads the person's arrangement: the setup bar is there, Texts stays hidden,
	// and nothing is marked read.
	hdr := k.As(coretest.Staff).Do(http.MethodGet, "/m/"+texting.ID+"/conversations/"+conv, nil, texting.ContextHeader, k.ctx(coretest.Staff, ""))
	if hdr.Code != http.StatusOK || strings.Contains(drawnPanels(hdr.Body), "texts") || !strings.Contains(hdr.Body, `class="page-setups"`) {
		t.Fatalf("header-only screen: %d %q", hdr.Code, drawnPanels(hdr.Body))
	}
	if unread() == 0 {
		t.Fatal("a header-only open with the texts hidden marked it read")
	}

	k.want(k.do(coretest.Staff, http.MethodPost, "/api/layouts/thread/panels/texts/show", map[string]any{}), http.StatusOK)
	k.want(k.do(coretest.Staff, http.MethodGet, "/conversations/"+conv, nil), http.StatusOK)
	if n := unread(); n != 0 {
		t.Fatalf("opening the conversation with its texts shown left %d unread", n)
	}
}
