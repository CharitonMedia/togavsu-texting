package texting

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// layoutFakeToken is a fake token made at run time.
func layoutFakeToken(t *testing.T) string {
	t.Helper()
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(b)
}

// loopbackOnly refuses every host but the local test servers.
type loopbackOnly struct{}

func (loopbackOnly) RoundTrip(r *http.Request) (*http.Response, error) {
	host, _, err := net.SplitHostPort(r.URL.Host)
	if err != nil || (host != "127.0.0.1" && host != "::1" && host != "localhost") {
		return nil, errors.New("test: only local test servers may be called")
	}
	return http.DefaultTransport.RoundTrip(r)
}

type coreCall struct {
	Method, Path, Body, Auth, Context string
}

// layoutCore is a fake core: it verifies every context token as a staff member and
// answers layout calls with status and answer.
type layoutCore struct {
	*httptest.Server
	mu     sync.Mutex
	calls  []coreCall
	status int
	answer string
}

func newLayoutCore(t *testing.T) *layoutCore {
	t.Helper()
	c := &layoutCore{status: http.StatusOK, answer: `{"page":"m.texting.inbox","panels":[{"id":"list","column":"main"}]}`}
	c.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/context-tokens/verify") {
			_, _ = io.WriteString(w, `{"viewer_user_id":"user-1","roles":["staff"]}`)
			return
		}
		raw, _ := io.ReadAll(r.Body)
		c.mu.Lock()
		c.calls = append(c.calls, coreCall{r.Method, r.URL.Path, string(raw), r.Header.Get("Authorization"), r.Header.Get(ContextHeader)})
		status, answer := c.status, c.answer
		c.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, answer)
	}))
	t.Cleanup(c.Close)
	return c
}

func (c *layoutCore) take() []coreCall {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := c.calls
	c.calls = nil
	return out
}

func (c *layoutCore) answerWith(status int, answer string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.status, c.answer = status, answer
}

func layoutDo(h http.Handler, method, path, tok, body string) *httptest.ResponseRecorder {
	var rd io.Reader
	if body != "" {
		rd = strings.NewReader(body)
	}
	req := httptest.NewRequest(method, path+"?context="+tok, rd)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// Every layout action has an agent endpoint under /m/texting/api/layouts/: it calls the
// core's module layout API for the viewer the context token names, with the module's
// token and the body the core expects, and passes the core's answer on as sent.
func TestLayoutAgentEndpoints(t *testing.T) {
	core := newLayoutCore(t)
	modTok, ctxTok := layoutFakeToken(t), layoutFakeToken(t)
	h := New(Config{Core: core.URL, Token: modTok, HTTP: &http.Client{Transport: loopbackOnly{}}}).Handler()
	base := "/api/v1/modules/texting/layout-pages/"
	for _, c := range []struct {
		method, path, body       string
		coreMethod, corePath, in string
	}{
		{"GET", "/api/layouts/inbox", "", "GET", base + "inbox", ""},
		{"POST", "/api/layouts/thread/panels/texts/hide", "", "POST", base + "thread/panels/texts/hide", `{"past":""}`},
		{"POST", "/api/layouts/thread/panels/send/up", `{"past":"texts"}`, "POST", base + "thread/panels/send/up", `{"past":"texts"}`},
		{"POST", "/api/layouts/admin/setups", `{"name":"Mornings","default":true}`, "POST", base + "admin/setups", `{"default":true,"name":"Mornings"}`},
		{"POST", "/api/layouts/matter/setups/s-1/apply", "", "POST", base + "matter/setups/s-1/apply", ""},
		{"POST", "/api/layouts/matter/setups/s-1/default", "", "POST", base + "matter/setups/s-1/default", ""},
		{"POST", "/api/layouts/contact/setups/s-2/rename", `{"name":"Short"}`, "POST", base + "contact/setups/s-2/rename", `{"name":"Short"}`},
		{"POST", "/api/layouts/assign/setups/s-3/overwrite", "", "POST", base + "assign/setups/s-3/overwrite", `{}`},
		{"DELETE", "/api/layouts/assign/setups/s-3", "", "DELETE", base + "assign/setups/s-3", ""},
		{"POST", "/api/layouts/inbox/reset", `{"setup_id":"s-4"}`, "POST", base + "inbox/reset", `{"setup_id":"s-4"}`},
		{"POST", "/api/layouts/inbox/reset", "", "POST", base + "inbox/reset", `{"setup_id":""}`},
		{"POST", "/api/layouts/inbox/role-layout", `{"role":"staff"}`, "POST", base + "inbox/role-layout", `{"role":"staff"}`},
	} {
		rec := layoutDo(h, c.method, c.path, ctxTok, c.body)
		if rec.Code != http.StatusOK || strings.TrimSpace(rec.Body.String()) != core.answer {
			t.Fatalf("%s %s: %d %s", c.method, c.path, rec.Code, rec.Body)
		}
		calls := core.take()
		if len(calls) != 1 {
			t.Fatalf("%s %s: core calls %+v", c.method, c.path, calls)
		}
		got := calls[0]
		if got.Method != c.coreMethod || got.Path != c.corePath || got.Auth != "Bearer "+modTok || got.Context != ctxTok {
			t.Fatalf("%s %s: core got %+v", c.method, c.path, got)
		}
		if c.in != "" || got.Body != "" {
			var want, have any
			if err := json.Unmarshal([]byte(c.in), &want); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal([]byte(got.Body), &have); err != nil {
				t.Fatalf("%s %s: body %q: %v", c.method, c.path, got.Body, err)
			}
			wb, _ := json.Marshal(want)
			hb, _ := json.Marshal(have)
			if string(wb) != string(hb) {
				t.Fatalf("%s %s: core body %s, want %s", c.method, c.path, hb, wb)
			}
		}
	}

	// A change the core only acknowledges is passed on as the core sent it.
	core.answerWith(http.StatusOK, `{"acknowledged":true}`)
	if rec := layoutDo(h, "POST", "/api/layouts/inbox/panels/list/hide", ctxTok, ""); rec.Code != http.StatusOK || strings.TrimSpace(rec.Body.String()) != `{"acknowledged":true}` {
		t.Fatalf("acknowledged: %d %s", rec.Code, rec.Body)
	}
	core.take()

	// The core's refusals come back in Texting's error shape.
	for _, c := range []struct {
		status   int
		code     string
		want     int
		wantCode string
	}{
		{http.StatusUnprocessableEntity, "validation", http.StatusUnprocessableEntity, "validation_failed"},
		{http.StatusForbidden, "forbidden", http.StatusForbidden, "forbidden"},
		{http.StatusNotFound, "not_found", http.StatusNotFound, "not_found"},
		{http.StatusConflict, "layout_limit", http.StatusConflict, "layout_limit"},
	} {
		core.answerWith(c.status, `{"code":"`+c.code+`","message":"Refused for this test."}`)
		rec := layoutDo(h, "POST", "/api/layouts/inbox/setups", ctxTok, `{"name":"Full"}`)
		var body struct{ Code, Message string }
		_ = json.Unmarshal(rec.Body.Bytes(), &body)
		if rec.Code != c.want || body.Code != c.wantCode || body.Message != "Refused for this test." {
			t.Fatalf("core %d %s: answered %d %s", c.status, c.code, rec.Code, rec.Body)
		}
	}
	core.take()
	core.answerWith(http.StatusOK, `{}`)

	// A page the manifest doesn't declare, and a change that isn't one, never reach the core.
	if rec := layoutDo(h, "GET", "/api/layouts/nowhere", ctxTok, ""); rec.Code != http.StatusNotFound {
		t.Fatalf("unknown page: %d %s", rec.Code, rec.Body)
	}
	if rec := layoutDo(h, "POST", "/api/layouts/inbox/panels/list/spin", ctxTok, ""); rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("unknown op: %d %s", rec.Code, rec.Body)
	}
	if calls := core.take(); len(calls) != 0 {
		t.Fatalf("refused requests reached the core: %+v", calls)
	}

	// The openapi document lists every layout endpoint.
	var doc struct {
		Paths map[string]map[string]any `json:"paths"`
	}
	rec := layoutDo(h, "GET", "/api/openapi.json", ctxTok, "")
	if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil {
		t.Fatal(err)
	}
	for path, method := range map[string]string{"/api/layouts/{page}": "get", "/api/layouts/{page}/panels/{panel}/{op}": "post",
		"/api/layouts/{page}/setups": "post", "/api/layouts/{page}/setups/{setup_id}/apply": "post", "/api/layouts/{page}/setups/{setup_id}/default": "post",
		"/api/layouts/{page}/setups/{setup_id}/rename": "post", "/api/layouts/{page}/setups/{setup_id}/overwrite": "post",
		"/api/layouts/{page}/setups/{setup_id}": "delete", "/api/layouts/{page}/reset": "post", "/api/layouts/{page}/role-layout": "post"} {
		if _, ok := doc.Paths[path][method]; !ok {
			t.Errorf("openapi lacks %s %s", method, path)
		}
	}
}

// With no module token, the layout endpoints answer that Togavsu isn't available, and
// never panic.
func TestLayoutAgentEndpointsWithoutToken(t *testing.T) {
	core := newLayoutCore(t)
	h := New(Config{Core: core.URL, HTTP: &http.Client{Transport: loopbackOnly{}}}).Handler()
	rec := layoutDo(h, "GET", "/api/layouts/inbox", layoutFakeToken(t), "")
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), `"core_unavailable"`) {
		t.Fatalf("no token: %d %s", rec.Code, rec.Body)
	}
	if calls := core.take(); len(calls) != 0 {
		t.Fatalf("called the core without a token: %+v", calls)
	}
}
