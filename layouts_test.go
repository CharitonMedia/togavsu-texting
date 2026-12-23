package texting

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// threadAnswer is a core arrangement of the conversation screen with every panel in
// the main column.
const threadAnswer = `{"page":"m.texting.thread","panels":[{"id":"details","column":"main","order":0},{"id":"texts","column":"main","order":1},` +
	`{"id":"consent","column":"main","order":2},{"id":"send","column":"main","order":3},{"id":"assign-matter","column":"main","order":4},` +
	`{"id":"link","column":"main","order":5},{"id":"new-contact","column":"main","order":6},{"id":"spam","column":"main","order":7},` +
	`{"id":"assign","column":"main","order":8}],"setups":[]}`

func panelIDs(sc screen, side bool) string {
	var out []string
	for _, p := range sc.Column(side) {
		out = append(out, p.ID)
	}
	return strings.Join(out, " ")
}

// A screen opened with the context header alone reads the viewer's arrangement with
// that token, and keeps the setup bar; with a header and a query that differ, the layout
// read uses the token the guard verified (the query), never the other one.
func TestScreenUsesTheVerifiedToken(t *testing.T) {
	core := newLayoutCore(t)
	core.answerWith(http.StatusOK, threadAnswer)
	s := New(Config{Core: core.URL, Token: layoutFakeToken(t), HTTP: &http.Client{Transport: loopbackOnly{}}})
	tok, other := layoutFakeToken(t), layoutFakeToken(t)

	r := httptest.NewRequest("GET", "/conversations/c-1?edit=1", nil)
	r.Header.Set(ContextHeader, tok)
	v, err := s.viewer(r)
	if err != nil || v.Token != tok {
		t.Fatalf("header viewer: %v", err)
	}
	sc := s.screen(r, v, pageThread)
	if !sc.live || sc.Bar() == "" || !strings.Contains(string(sc.Buttons("texts")), `value="hide"`) {
		t.Fatal("a header-only screen lost its layout")
	}
	if calls := core.take(); len(calls) != 1 || calls[0].Context != tok {
		t.Fatal("the layout read didn't use the header token")
	}
	if !strings.Contains(sc.v.Back, "context="+tok) || strings.Contains(sc.v.Back, "edit=") {
		t.Fatal("the layout forms' back address lost the verified token")
	}

	r = httptest.NewRequest("GET", "/conversations/c-1?context="+tok, nil)
	r.Header.Set(ContextHeader, other)
	if v, err = s.viewer(r); err != nil || v.Token != tok {
		t.Fatalf("query viewer: %v", err)
	}
	s.screen(r, v, pageThread)
	if calls := core.take(); len(calls) != 1 || calls[0].Context != tok {
		t.Fatal("the layout read used a token the guard didn't verify")
	}
}

// A core that takes the layout read and never answers can't hold the screen open: past
// layoutWait it draws in the manifest's order with no setup bar.
func TestScreenFallsBackWhenTheCoreStalls(t *testing.T) {
	stop := make(chan struct{})
	stalled := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-stop:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(func() { close(stop); stalled.Close() })
	s := New(Config{Core: stalled.URL, Token: layoutFakeToken(t), HTTP: &http.Client{Transport: loopbackOnly{}}})
	r := httptest.NewRequest("GET", "/conversations/c-1?edit=1", nil)
	start := time.Now()
	sc := s.screen(r, viewer{Token: layoutFakeToken(t)}, pageThread)
	if took := time.Since(start); took > layoutWait+2*time.Second {
		t.Fatalf("the screen waited %s for a stalled core", took)
	}
	if sc.live || sc.Bar() != "" || sc.Buttons("texts") != "" {
		t.Fatal("a stalled core left the setup bar")
	}
	if got := panelIDs(sc, false); got != "details texts consent send assign-matter link new-contact spam assign" {
		t.Fatalf("fallback order: %q", got)
	}
	if r.Context().Err() != nil {
		t.Fatal("the layout wait ended the screen's request")
	}
}

// Customize buttons move past only panels the screen draws: a conditional panel with
// nothing to show (link, new contact and spam on a conversation on a matter) leaves the
// column the buttons are worked out from.
func TestCustomizeSkipsPanelsNotDrawn(t *testing.T) {
	core := newLayoutCore(t)
	core.answerWith(http.StatusOK, threadAnswer)
	s := New(Config{Core: core.URL, Token: layoutFakeToken(t), HTTP: &http.Client{Transport: loopbackOnly{}}})
	tok := layoutFakeToken(t)
	r := httptest.NewRequest("GET", "/conversations/c-1?edit=1&context="+tok, nil)
	sc := s.screen(r, viewer{Token: tok}, pageThread, "link", "new-contact", "spam")
	if got := panelIDs(sc, false); got != "details texts consent send assign-matter assign" {
		t.Fatalf("drawn: %q", got)
	}
	b := string(sc.Buttons("assign-matter"))
	if !strings.Contains(b, `name="past" value="assign"`) || strings.Contains(b, `value="link"`) {
		t.Fatal("Move down on assign-matter doesn't move past the next drawn panel")
	}
	b = string(sc.Buttons("assign"))
	if !strings.Contains(b, `name="past" value="assign-matter"`) || strings.Contains(b, `value="down"`) {
		t.Fatal("Move up on assign doesn't move past the drawn panel above it")
	}
	if sc.Buttons("link") != "" {
		t.Fatal("a panel that isn't drawn has Customize buttons")
	}
}

// With every main panel hidden, a side panel still draws in the side column, inside a
// two-column grid that keeps the empty main column.
func TestSidePanelsStayInTheSideColumn(t *testing.T) {
	core := newLayoutCore(t)
	core.answerWith(http.StatusOK, `{"page":"m.texting.inbox","panels":[{"id":"filters","column":"main","hidden":true},{"id":"list","column":"main","hidden":true},{"id":"assign","column":"side","side":true}],"setups":[]}`)
	s := New(Config{Core: core.URL, Token: layoutFakeToken(t), HTTP: &http.Client{Transport: loopbackOnly{}}})
	tok := layoutFakeToken(t)
	sc := s.screen(httptest.NewRequest("GET", "/?context="+tok, nil), viewer{Token: tok}, pageInbox)
	if panelIDs(sc, false) != "" || panelIDs(sc, true) != "assign" || len(sc.Sides()) != 2 || !sc.HasSide() {
		t.Fatalf("columns: main %q side %q sides %v", panelIDs(sc, false), panelIDs(sc, true), sc.Sides())
	}
}
