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
	"net/url"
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
	Method, Path, Body, Auth, Context, Idem string
}

// String is a call without its credentials, for test failures.
func (c coreCall) String() string { return c.Method + " " + c.Path + " " + c.Body }

// layoutCore is a fake core: it verifies every context token as a staff member (role),
// or answers the check with verifyStatus, and answers layout calls with status and
// answer. verified counts the context checks.
type layoutCore struct {
	*httptest.Server
	mu           sync.Mutex
	calls        []coreCall
	verified     int
	status       int
	answer       string
	role         string
	verifyStatus int
}

func newLayoutCore(t *testing.T) *layoutCore {
	t.Helper()
	c := &layoutCore{status: http.StatusOK, answer: `{"page":"m.texting.inbox","panels":[{"id":"list","column":"main"}]}`, role: "staff"}
	c.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/context-tokens/verify") {
			c.mu.Lock()
			c.verified++
			role, vs := c.role, c.verifyStatus
			c.mu.Unlock()
			if vs != 0 {
				w.WriteHeader(vs)
				_, _ = io.WriteString(w, `{"code":"refused","message":"Refused for this test."}`)
				return
			}
			_, _ = io.WriteString(w, `{"viewer_user_id":"user-1","roles":["`+role+`"]}`)
			return
		}
		raw, _ := io.ReadAll(r.Body)
		c.mu.Lock()
		c.calls = append(c.calls, coreCall{r.Method, r.URL.Path, string(raw), r.Header.Get("Authorization"), r.Header.Get(ContextHeader), r.Header.Get("Idempotency-Key")})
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
		{"POST", "/api/layouts/contact/setups", `{"name":"Mornings","default":true}`, "POST", base + "contact/setups", `{"default":true,"name":"Mornings"}`},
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
			t.Fatalf("%s %s: %d core calls %v", c.method, c.path, len(calls), calls)
		}
		got := calls[0]
		if got.Method != c.coreMethod || got.Path != c.corePath {
			t.Fatalf("%s %s: core got %v", c.method, c.path, got)
		}
		if got.Auth != "Bearer "+modTok || got.Context != ctxTok {
			t.Fatalf("%s %s: the core didn't get the module token and the viewer's context", c.method, c.path)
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
		{http.StatusConflict, "conflict", http.StatusConflict, "conflict"},
		{http.StatusConflict, "idempotency_conflict", http.StatusConflict, "idempotency_conflict"},
		{http.StatusForbidden, "scope_denied", http.StatusForbidden, "scope_denied"},
		{http.StatusInternalServerError, "internal", http.StatusBadGateway, "internal"},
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
		t.Fatalf("refused requests reached the core: %v", calls)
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
	if calls := core.take(); len(calls) != 0 || core.verified != 0 {
		t.Fatalf("called the core without a token: %d checks, %d calls", core.verified, len(calls))
	}
}

// layoutOpenAPI is the openapi document's layout operations, keyed "method path".
func layoutOpenAPI(t *testing.T, h http.Handler, tok string) (map[string]map[string]any, map[string]any) {
	t.Helper()
	var doc struct {
		Paths      map[string]map[string]map[string]any `json:"paths"`
		Components map[string]any                       `json:"components"`
	}
	rec := layoutDo(h, "GET", "/api/openapi.json", tok, "")
	if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil {
		t.Fatal(err)
	}
	out := map[string]map[string]any{}
	for path, item := range doc.Paths {
		if !strings.HasPrefix(path, "/api/layouts/") {
			continue
		}
		for method, op := range item {
			out[method+" "+path] = op
		}
	}
	return out, doc.Components
}

// Each layout operation is one the core lists as a module tool: an operationId, the
// context token header as its only security, every path value declared, a JSON body
// schema on a change, the Idempotency-Key header, and paths without the module prefix
// (the core's dispatcher adds /m/texting).
func TestLayoutOpenAPIIsAToolList(t *testing.T) {
	core := newLayoutCore(t)
	h := New(Config{Core: core.URL, Token: layoutFakeToken(t), HTTP: &http.Client{Transport: loopbackOnly{}}}).Handler()
	ops, comp := layoutOpenAPI(t, h, layoutFakeToken(t))
	if len(ops) != 10 {
		t.Fatalf("layout operations: %d", len(ops))
	}
	schemes, _ := comp["securitySchemes"].(map[string]any)
	ct, _ := schemes["contextToken"].(map[string]any)
	if ct["type"] != "apiKey" || ct["in"] != "header" || ct["name"] != ContextHeader {
		t.Fatalf("context scheme: %v", comp)
	}
	ids := map[string]bool{}
	for key, op := range ops {
		method, path, _ := strings.Cut(key, " ")
		id, _ := op["operationId"].(string)
		if id == "" || ids[id] {
			t.Errorf("%s: operationId %q", key, id)
		}
		ids[id] = true
		sec, _ := op["security"].([]any)
		if len(sec) != 1 {
			t.Errorf("%s: security %v", key, op["security"])
		} else if req, _ := sec[0].(map[string]any); len(req) != 1 || req["contextToken"] == nil {
			t.Errorf("%s: security %v", key, op["security"])
		}
		declared := map[string]bool{}
		idem := false
		params, _ := op["parameters"].([]any)
		for _, raw := range params {
			p, _ := raw.(map[string]any)
			if p["required"] == nil {
				t.Errorf("%s: parameter %v has no required", key, p["name"])
			}
			switch p["in"] {
			case "path":
				if p["required"] != true {
					t.Errorf("%s: path %v not required", key, p["name"])
				}
				declared[p["name"].(string)] = true
			case "query":
				if p["required"] != false {
					t.Errorf("%s: query %v required", key, p["name"])
				}
			case "header":
				idem = idem || p["name"] == "Idempotency-Key"
			}
		}
		for _, seg := range strings.Split(path, "/") {
			if strings.HasPrefix(seg, "{") && !declared[strings.Trim(seg, "{}")] {
				t.Errorf("%s: path value %s undeclared", key, seg)
			}
		}
		if strings.HasPrefix(path, Prefix) {
			t.Errorf("%s: path carries the module prefix", key)
		}
		if method != "get" && !idem {
			t.Errorf("%s: no Idempotency-Key header", key)
		}
		if method == "post" {
			body, _ := op["requestBody"].(map[string]any)
			content, _ := body["content"].(map[string]any)
			js, _ := content["application/json"].(map[string]any)
			schema, _ := js["schema"].(map[string]any)
			if schema["type"] != "object" || len(content) != 1 {
				t.Errorf("%s: body %v", key, op["requestBody"])
			}
		}
	}
}

// A change carries the caller's Idempotency-Key on to the core; a read carries none.
func TestLayoutIdempotencyKeyPassesThrough(t *testing.T) {
	core := newLayoutCore(t)
	h := New(Config{Core: core.URL, Token: layoutFakeToken(t), HTTP: &http.Client{Transport: loopbackOnly{}}}).Handler()
	tok, key := layoutFakeToken(t), layoutFakeToken(t)
	req := httptest.NewRequest("POST", "/api/layouts/inbox/setups", strings.NewReader(`{"name":"Mornings"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(ContextHeader, tok)
	req.Header.Set("Idempotency-Key", key)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("save: %d", rec.Code)
	}
	if calls := core.take(); len(calls) != 1 || calls[0].Idem != key || calls[0].Context != tok {
		t.Fatalf("the core didn't get the caller's key and token (%d calls)", len(calls))
	}
	if rec := layoutDo(h, "POST", "/api/layouts/inbox/reset", tok, ""); rec.Code != http.StatusOK {
		t.Fatalf("reset: %d", rec.Code)
	}
	if calls := core.take(); len(calls) != 1 || calls[0].Idem != "" {
		t.Fatal("a key reached the core that the caller didn't send")
	}
}

// A context check the core couldn't answer is "Togavsu didn't answer" (503), not a
// refusal of the token; only a real refusal is 401.
func TestLayoutContextCheckFailures(t *testing.T) {
	core := newLayoutCore(t)
	h := New(Config{Core: core.URL, Token: layoutFakeToken(t), HTTP: &http.Client{Transport: loopbackOnly{}}}).Handler()
	tok := layoutFakeToken(t)
	for _, c := range []struct {
		verify int
		want   int
		code   string
	}{
		{http.StatusInternalServerError, http.StatusServiceUnavailable, "core_unavailable"},
		{http.StatusBadGateway, http.StatusServiceUnavailable, "core_unavailable"},
		{http.StatusUnauthorized, http.StatusUnauthorized, "unauthorized"},
		{http.StatusForbidden, http.StatusUnauthorized, "unauthorized"},
	} {
		core.mu.Lock()
		core.verifyStatus = c.verify
		core.mu.Unlock()
		rec := layoutDo(h, "GET", "/api/layouts/inbox", tok, "")
		if rec.Code != c.want || !strings.Contains(rec.Body.String(), `"`+c.code+`"`) {
			t.Fatalf("check answered %d: %d %s", c.verify, rec.Code, rec.Body)
		}
	}
	// The core can't be reached at all.
	down := New(Config{Core: "http://127.0.0.1:1", Token: layoutFakeToken(t), HTTP: &http.Client{Transport: loopbackOnly{}}}).Handler()
	if rec := layoutDo(down, "GET", "/api/layouts/inbox", tok, ""); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("core unreachable: %d %s", rec.Code, rec.Body)
	}
	if calls := core.take(); len(calls) != 0 {
		t.Fatalf("an unverified request reached the layout API: %d calls", len(calls))
	}
}

// The admin screen's layout is an admin's to change, as the screen is: staff are
// refused on its endpoints and its layout forms, and an admin gets through.
func TestLayoutAdminScreenIsAdminOnly(t *testing.T) {
	core := newLayoutCore(t)
	h := New(Config{Core: core.URL, Token: layoutFakeToken(t), HTTP: &http.Client{Transport: loopbackOnly{}}}).Handler()
	tok := layoutFakeToken(t)
	form := func(page string) *httptest.ResponseRecorder {
		f := url.Values{"context": {tok}, "page": {page}, "panel": {"settings"}, "op": {"hide"}, "back": {"/m/texting/admin"}}
		req := httptest.NewRequest("POST", "/layout/panel", strings.NewReader(f.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	if rec := layoutDo(h, "POST", "/api/layouts/admin/panels/settings/hide", tok, ""); rec.Code != http.StatusForbidden {
		t.Fatalf("staff admin endpoint: %d", rec.Code)
	}
	if rec := layoutDo(h, "GET", "/api/layouts/admin", tok, ""); rec.Code != http.StatusForbidden {
		t.Fatalf("staff admin read: %d", rec.Code)
	}
	if rec := form("admin"); rec.Code != http.StatusForbidden {
		t.Fatalf("staff admin form: %d", rec.Code)
	}
	if calls := core.take(); len(calls) != 0 {
		t.Fatalf("staff's admin layout changes reached the core: %d calls", len(calls))
	}
	core.mu.Lock()
	core.role = "admin"
	core.mu.Unlock()
	if rec := form("admin"); rec.Code != http.StatusSeeOther {
		t.Fatalf("admin form: %d", rec.Code)
	}
	if rec := layoutDo(h, "POST", "/api/layouts/admin/panels/settings/hide", tok, ""); rec.Code != http.StatusOK {
		t.Fatalf("admin endpoint: %d", rec.Code)
	}
	if calls := core.take(); len(calls) != 2 || calls[0].Path != "/api/v1/modules/texting/layout-pages/admin/panels/settings/hide" {
		t.Fatalf("admin changes: %d calls", len(calls))
	}
}

// One viewer token per request. A layout form whose context isn't the token the guard
// verified is refused before it reaches the core; the verified one goes through as is.
func TestLayoutFormUsesTheVerifiedToken(t *testing.T) {
	core := newLayoutCore(t)
	h := New(Config{Core: core.URL, Token: layoutFakeToken(t), HTTP: &http.Client{Transport: loopbackOnly{}}}).Handler()
	verified, other := layoutFakeToken(t), layoutFakeToken(t)
	post := func(formTok string) *httptest.ResponseRecorder {
		f := url.Values{"context": {formTok}, "page": {"thread"}, "panel": {"texts"}, "op": {"hide"}, "back": {"/m/texting/conversations/c-1"}}
		req := httptest.NewRequest("POST", "/layout/panel", strings.NewReader(f.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set(ContextHeader, verified)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	if rec := post(other); rec.Code != http.StatusForbidden {
		t.Fatalf("a form for another context: %d", rec.Code)
	}
	if calls := core.take(); len(calls) != 0 {
		t.Fatalf("the other context reached the core: %d calls", len(calls))
	}
	if rec := post(verified); rec.Code != http.StatusSeeOther || !strings.HasPrefix(rec.Header().Get("Location"), "/m/texting/conversations/c-1?") {
		t.Fatalf("the verified form: %d", rec.Code)
	}
	if calls := core.take(); len(calls) != 1 || calls[0].Context != verified {
		t.Fatal("the change didn't go through with the verified token")
	}
	// A page the manifest doesn't declare never reaches the core.
	f := url.Values{"context": {verified}, "page": {"nowhere"}, "panel": {"x"}, "op": {"hide"}}
	req := httptest.NewRequest("POST", "/layout/panel", strings.NewReader(f.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound || len(core.take()) != 0 {
		t.Fatalf("undeclared page form: %d", rec.Code)
	}
}
