package acceptance

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	texting "github.com/CharitonMedia/togavsu-texting"
	"github.com/CharitonMedia/togavsu/pkg/modulekit"
	"github.com/CharitonMedia/togavsu/pkg/modulekit/coretest"
)

// The acceptance suite runs on the real composed core (pkg/modulekit/coretest). Texting
// is installed from its signed package, approved on the admin's Modules tab and served in
// this process from the deployment's own token, webhook secret and database login. The
// two sms.provider.v1 providers and the sms.send.v1 caller are signed fixture modules
// built from the contract files in docs/contracts. Nothing here reaches another host.

const (
	providerA = "sms-fake-a"
	providerB = "sms-fake-b"
	caller    = "sms-caller"

	contractProvider = "sms.provider.v1"
	contractSend     = "sms.send.v1"

	// Synthetic numbers. Tests never text a real line.
	averyNumber  = "+15555550100"
	rileyNumber  = "+15555550101"
	strangerNum  = "+15555550199"
	firmNumberA  = "+15555550150"
	firmNumberB  = "+15555550160"
	averyHomeNum = "+15555550109"

	// carrierSig is the fixture carrier's signature header value, which is kept as evidence.
	carrierSig = "synthetic-carrier-signature-5c2e"
)

type kit struct {
	*coretest.Core
	t         *testing.T
	logs      *syncBuffer
	srv       *texting.Server
	signed    []byte
	clock     *clock
	frameCSRF sync.Map
	fakes     map[string]*fakeProvider
	db        *sql.DB
	secret    string
	future    *futureCore
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// clock is the module's business clock. It runs with the wall clock until a test sets it.
type clock struct {
	mu  sync.Mutex
	off time.Duration
}

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return time.Now().Add(c.off)
}

func (c *clock) Set(t time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.off = time.Until(t)
}

// installed starts the core, installs and approves Texting, and links both fixture
// providers and the fixture sms.send.v1 caller.
func installed(t *testing.T) *kit {
	t.Helper()
	c := coretest.New(t)
	k := &kit{Core: c, t: t, logs: &syncBuffer{}, clock: &clock{}, fakes: map[string]*fakeProvider{}}
	k.future = newFutureCore(t, c.URL)
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("module log:\n%s", k.logs.String())
		}
	})
	c.Serve(texting.ID, func(m coretest.Module) http.Handler {
		k.future.setCore(m.CoreURL)
		k.secret = m.WebhookSecret
		k.srv = texting.New(texting.Config{Core: k.future.URL, Token: m.Token, WebhookSecret: m.WebhookSecret, DB: m.DB,
			HTTP: &http.Client{Transport: localOnly{}}, Now: k.clock.Now, SkewSeconds: 300, Log: log.New(k.logs, "", 0)})
		h := k.srv.Handler()
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodGet {
				k.frameCSRF.Store(r.URL.Query().Get("context"), r.Header.Get(modulekit.FrameSessionCSRFHeader))
			}
			h.ServeHTTP(w, r)
		})
	})
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	files, err := texting.Files()
	if err != nil {
		t.Fatal(err)
	}
	k.signed, _, err = modulekit.BuildInstallable(priv, files)
	if err != nil {
		t.Fatal(err)
	}
	c.TrustKey("Texting test key", pub)
	c.Install(k.signed)
	c.ApproveAll(texting.ID)
	for _, id := range []string{providerA, providerB} {
		k.fakes[id] = k.installProvider(id)
	}
	k.installCaller()
	return k
}

// localOnly refuses every host but the local test servers.
type localOnly struct{}

func (localOnly) RoundTrip(r *http.Request) (*http.Response, error) {
	h := r.URL.Hostname()
	if h != "127.0.0.1" && h != "localhost" && h != "::1" {
		return nil, fmt.Errorf("test transport refuses %s", h)
	}
	return http.DefaultTransport.RoundTrip(r)
}

// --- Fixture sms.provider.v1 providers ---

type sent struct {
	NumberID string
	To       string
	Body     string
	Media    []string
}

type fakeProvider struct {
	mu     sync.Mutex
	id     string
	number string
	sends  []sent
	media  map[string][]byte
	gone   map[string]bool
	flaky  map[string]int // media refs that answer unavailable this many more times
	next   int
	// down makes this many more sends answer unavailable without sending. lost makes this
	// many more sends go out but lose the answer: the connection drops after the provider
	// took the text, as a timeout or a crash does.
	down, lost int
	// drop makes this many more sends drop the connection before any answer, even a
	// repeat of a request the provider remembers, as an answer lost on the way back does.
	drop int
	// gate, when set, holds the next send until the test releases it.
	gate *sendGate
	// answers holds each send's answer by request_id: a provider sends once per request_id
	// and repeats the first answer (sms.provider.v1 and the shared request envelope rule).
	answers map[string]map[string]any
	// echo makes the send answer's carrier record keep the media links, as a faulty
	// provider that forgot to remove them would.
	echo bool
	// filed lists every media_filed call's media_ref in order; filedDown makes this many
	// more media_filed calls answer unavailable.
	filed     []string
	filedDown int
}

// Filed is every media_ref the provider was told is saved, in order.
func (f *fakeProvider) Filed() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.filed...)
}

// failFiled makes the next n media_filed calls answer unavailable.
func (f *fakeProvider) failFiled(n int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.filedDown = n
}

// failSends makes the next n sends answer unavailable and send nothing.
func (f *fakeProvider) failSends(n int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.down = n
}

// loseAnswers makes the next n sends go out and then drop the connection, so the answer
// is lost and the core answers with its own 409.
func (f *fakeProvider) loseAnswers(n int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lost = n
}

// dropSends makes the next n sends drop the connection before any answer, a repeat of a
// remembered request included; nothing new is sent.
func (f *fakeProvider) dropSends(n int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.drop = n
}

// sendGate holds one send at the provider: entered gets a value once the send has
// reached it, and the send goes on when release is closed.
type sendGate struct {
	entered chan struct{}
	release chan struct{}
}

// holdNextSend makes the next send wait at the provider until the gate's release is
// closed.
func (f *fakeProvider) holdNextSend() *sendGate {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.gate = &sendGate{entered: make(chan struct{}, 1), release: make(chan struct{})}
	return f.gate
}

func (f *fakeProvider) takeGate() *sendGate {
	f.mu.Lock()
	defer f.mu.Unlock()
	g := f.gate
	f.gate = nil
	return g
}

// dropConnection closes the connection without any answer, as a provider that crashes
// or times out after taking a request does.
func dropConnection(t *testing.T, w http.ResponseWriter) {
	hj, ok := w.(http.Hijacker)
	if !ok {
		t.Error("the fixture provider can't drop its connection")
		return
	}
	conn, _, err := hj.Hijack()
	if err != nil {
		t.Errorf("dropping the connection: %v", err)
		return
	}
	_ = conn.Close()
}

func (f *fakeProvider) Sends() []sent {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]sent(nil), f.sends...)
}

func (f *fakeProvider) numberID() string { return f.id + "-num-1" }

// providerManifest declares the sms.provider.v1 operations. providerB is a provider
// built before media_filed existed, so it doesn't declare it.
func providerManifest(id string) []byte {
	filed := `      - name: media_filed
        path: /contracts/sms/media_filed
`
	if id == providerB {
		filed = ""
	}
	return []byte(`# Fixture sms.provider.v1 provider for acceptance tests only.
id: ` + id + `
name: SMS fixture ` + id + `
version: "1.0.0"
author: Chariton Media
homepage: https://example.test/` + id + `
license: Same as Togavsu
price: Free
container:
  image: ghcr.io/charitonmedia/togavsu-` + id + `
  digest: sha256:0000000000000000000000000000000000000000000000000000000000000000
  port: 8080
  events: /events
network: []
permissions:
  - scope: contracts:provide
    reason: Provide sms.provider.v1 for acceptance tests.
provides:
  - contract: sms.provider.v1
    many: true
    operations:
      - name: numbers
        path: /contracts/sms/numbers
      - name: send
        path: /contracts/sms/send
      - name: media
        path: /contracts/sms/media
` + filed)
}

func (k *kit) installProvider(id string) *fakeProvider {
	k.t.Helper()
	number := firmNumberA
	if id == providerB {
		number = firmNumberB
	}
	f := &fakeProvider{id: id, number: number, media: map[string][]byte{}, gone: map[string]bool{}, flaky: map[string]int{}, answers: map[string]map[string]any{}}
	k.Serve(id, func(m coretest.Module) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !strings.HasPrefix(r.URL.Path, "/contracts/sms/") {
				w.WriteHeader(http.StatusOK)
				return
			}
			sender, body, err := coretest.ReadDelivery(m, r)
			if err != nil || sender != texting.ID || r.Header.Get("X-Togavsu-Contract-Consumer") != sender ||
				r.Header.Get("X-Togavsu-Contract") != contractProvider {
				k.t.Errorf("%s: contract call did not authenticate Texting: %v", id, err)
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			var env struct {
				RequestID string          `json:"request_id"`
				Input     json.RawMessage `json:"input"`
			}
			if err := json.Unmarshal(body, &env); err != nil || env.RequestID == "" {
				contractReply(w, nil, "invalid_input")
				return
			}
			op := strings.TrimPrefix(r.URL.Path, "/contracts/sms/")
			if r.Header.Get("X-Togavsu-Contract-Operation") != op {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			if op == "send" {
				if g := f.takeGate(); g != nil {
					g.entered <- struct{}{}
					<-g.release
				}
			}
			f.mu.Lock()
			defer f.mu.Unlock()
			switch op {
			case "numbers":
				contractReply(w, map[string]any{"numbers": []any{map[string]any{"provider_number_id": f.numberID(), "e164": f.number, "label": "Main line", "provider_user_id": nil}}}, "")
			case "send":
				var in struct {
					NumberID string   `json:"provider_number_id"`
					To       string   `json:"to_e164"`
					Body     string   `json:"body"`
					Media    []string `json:"media"`
				}
				_ = json.Unmarshal(env.Input, &in)
				if f.drop > 0 {
					f.drop--
					dropConnection(k.t, w)
					return
				}
				if prev, ok := f.answers[env.RequestID]; ok {
					contractReply(w, prev, "")
					return
				}
				if f.down > 0 {
					f.down--
					contractReply(w, nil, "unavailable")
					return
				}
				f.sends = append(f.sends, sent{NumberID: in.NumberID, To: in.To, Body: in.Body, Media: in.Media})
				f.next++
				pmid := fmt.Sprintf("%s-out-%d", id, f.next)
				// The carrier's answer echoes the media links, as Telnyx's does. As the contract
				// says, the provider replaces each with [removed] before it makes the record and
				// lists it in redacted; payload_sha256 is of the bytes as the carrier sent them.
				original, _ := json.Marshal(map[string]any{"data": map[string]any{"id": pmid, "text": in.Body, "to": in.To, "media_urls": in.Media}})
				removed := make([]string, len(in.Media))
				paths := make([]string, len(in.Media))
				for i := range in.Media {
					removed[i] = "[removed]"
					paths[i] = fmt.Sprintf("data.media_urls[%d]", i)
				}
				kept, _ := json.Marshal(map[string]any{"data": map[string]any{"id": pmid, "text": in.Body, "to": in.To, "media_urls": removed}})
				if f.echo {
					kept, paths = original, []string{}
				}
				answer := map[string]any{"provider_message_id": pmid, "status": "queued", "carrier_record": carrierRecordOf("api_response", false,
					map[string]string{"content-type": "application/json", "x-request-id": "req-" + pmid}, original, kept, paths)}
				f.answers[env.RequestID] = answer
				if f.lost > 0 {
					// The provider took the text, but the answer never made it back: the
					// connection drops before any answer, so the real core answers Texting
					// with its own 409 conflict, "provider did not answer".
					f.lost--
					dropConnection(k.t, w)
					return
				}
				contractReply(w, answer, "")
			case "media":
				var in struct {
					Ref string `json:"media_ref"`
				}
				_ = json.Unmarshal(env.Input, &in)
				if f.gone[in.Ref] {
					contractReply(w, nil, "expired")
					return
				}
				if f.flaky[in.Ref] > 0 {
					f.flaky[in.Ref]--
					contractReply(w, nil, "unavailable")
					return
				}
				data, ok := f.media[in.Ref]
				if !ok {
					contractReply(w, nil, "not_found")
					return
				}
				contractReply(w, map[string]any{"content_type": "image/jpeg", "bytes_base64": base64.StdEncoding.EncodeToString(data)}, "")
			case "media_filed":
				var in struct {
					Ref string `json:"media_ref"`
				}
				_ = json.Unmarshal(env.Input, &in)
				if f.filedDown > 0 {
					f.filedDown--
					contractReply(w, nil, "unavailable")
					return
				}
				f.filed = append(f.filed, in.Ref)
				contractReply(w, map[string]any{}, "")
			default:
				contractReply(w, nil, "unsupported")
			}
		})
	})
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		k.t.Fatal(err)
	}
	signed, err := modulekit.Build(priv, map[string][]byte{
		modulekit.ManifestFile:     providerManifest(id),
		"migrations/0001_init.sql": []byte("-- the fixture provider stores nothing\n"),
	})
	if err != nil {
		k.t.Fatal(err)
	}
	k.TrustKey("SMS fixture "+id, pub)
	k.Install(signed)
	k.ApproveAll(id)
	k.Admin.Must(http.StatusCreated, "POST", "/api/v1/modules/contract-links", map[string]any{
		"contract": contractProvider, "consumer_id": texting.ID, "provider_id": id,
	})
	return f
}

func contractReply(w http.ResponseWriter, result any, code string) {
	w.Header().Set("Content-Type", "application/json")
	if code != "" {
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": map[string]string{"code": code, "message": "The fixture provider refused: " + code}})
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "result": result})
}

func uuid() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	h := hex.EncodeToString(b)
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32]
}

// push sends a provider event to Texting through the core and runs one processor pass.
func (k *kit) push(provider, event, eventID string, data map[string]any) {
	k.t.Helper()
	raw, _ := json.Marshal(data)
	r := k.PushContractEvent(provider, modulekit.BindingContractEvent{Contract: contractProvider, Event: event, EventID: eventID,
		OccurredAt: time.Now().UTC().Format(time.RFC3339Nano), Data: raw})
	if r.Code != http.StatusAccepted && r.Code != http.StatusOK && r.Code != http.StatusNoContent && r.Code != http.StatusCreated {
		k.t.Fatalf("push %s: %d %s", event, r.Code, r.Body)
	}
	k.DeliverEvents()
	k.tick()
}

// received is a message.received payload from a fixture provider.
func (k *kit) received(provider, msgID, from, body string, media ...string) {
	k.t.Helper()
	if media == nil {
		media = []string{}
	}
	f := k.fakes[provider]
	k.push(provider, "message.received", uuid(), map[string]any{
		"provider": provider, "provider_message_id": msgID, "provider_number_id": f.numberID(),
		"from_e164": from, "to_e164": f.number, "body": body, "media_refs": media,
		"received_at":    time.Now().UTC().Format(time.RFC3339),
		"carrier_record": webhookRecord(map[string]any{"event_type": "message.received", "id": msgID, "from": from, "text": body}),
	})
}

// webhookRecord is a carrier webhook as a provider passes it on: the carrier's own body
// bytes, signed, with its signature and time headers, and nothing removed.
func webhookRecord(payload any) map[string]any {
	raw, _ := json.Marshal(payload)
	return carrierRecordOf("webhook", true, map[string]string{"content-type": "application/json", "telnyx-signature-ed25519": carrierSig,
		"telnyx-timestamp": fmt.Sprint(time.Now().Unix())}, raw, raw, []string{})
}

// carrierRecordOf builds a carrier record as sms.provider.v1 shapes it: original is the
// body as the carrier sent it, kept the body after the provider removed the values at
// redacted.
func carrierRecordOf(source string, verified bool, headers map[string]string, original, kept []byte, redacted []string) map[string]any {
	return map[string]any{
		"source": source, "received_at": time.Now().UTC().Format(time.RFC3339), "signature_verified": verified,
		"headers": headers, "payload_base64": base64.StdEncoding.EncodeToString(kept), "payload_sha256": sha(original), "redacted": redacted,
	}
}

// status sends a message.status for a sent text, with a carrier record and status_at.
func (k *kit) status(provider, providerMsgID, status string, extra map[string]any) {
	k.t.Helper()
	data := map[string]any{"provider_message_id": providerMsgID, "status": status,
		"status_at": time.Now().UTC().Format(time.RFC3339), "error_code": nil, "error_text": nil, "cost": nil, "currency": nil,
		"carrier_record": webhookRecord(map[string]any{"event_type": "message.finalized", "id": providerMsgID, "status": status})}
	for key, v := range extra {
		data[key] = v
	}
	k.push(provider, "message.status", uuid(), data)
}

func (k *kit) tick() {
	k.t.Helper()
	k.DeliverEvents()
	k.srv.Tick(k.t.Context())
}

// --- Fixture sms.send.v1 caller ---

func (k *kit) installCaller() {
	k.t.Helper()
	k.Serve(caller, func(m coretest.Module) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	})
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		k.t.Fatal(err)
	}
	signed, err := modulekit.Build(priv, map[string][]byte{
		modulekit.ManifestFile: []byte(`# Fixture sms.send.v1 caller for acceptance tests only.
id: ` + caller + `
name: SMS caller fixture
version: "1.0.0"
author: Chariton Media
homepage: https://example.test/sms-caller
license: Same as Togavsu
price: Free
container:
  image: ghcr.io/charitonmedia/togavsu-sms-caller
  digest: sha256:0000000000000000000000000000000000000000000000000000000000000000
  port: 8080
  events: /events
network: []
permissions:
  - scope: contracts:call
    reason: Call sms.send.v1 for acceptance tests.
consumes:
  - contract: sms.send.v1
`),
		"migrations/0001_init.sql": []byte("-- the fixture caller stores nothing\n"),
	})
	if err != nil {
		k.t.Fatal(err)
	}
	k.TrustKey("SMS caller fixture", pub)
	k.Install(signed)
	k.ApproveAll(caller)
	k.Admin.Must(http.StatusCreated, "POST", "/api/v1/modules/contract-links", map[string]any{
		"contract": contractSend, "consumer_id": caller, "provider_id": texting.ID,
	})
}

// smsSend calls sms.send.v1 as the fixture caller for who's context and returns the
// contract response.
func (k *kit) smsSend(who, requestID string, input map[string]any) map[string]any {
	k.t.Helper()
	cl := k.ModuleClient(caller)
	tok := k.ContextFor(who, caller, "")
	raw, _ := json.Marshal(map[string]any{"request_id": requestID, "input": input})
	r := cl.Raw("POST", "/api/v1/modules/contracts/"+contractSend+"/send", raw, "Content-Type", "application/json", coretest.ContextHeader, tok)
	var out map[string]any
	if err := json.Unmarshal([]byte(r.Body), &out); err != nil {
		k.t.Fatalf("sms.send.v1: %d %s", r.Code, r.Body)
	}
	return out
}

func errCode(resp map[string]any) string {
	e, _ := resp["error"].(map[string]any)
	c, _ := e["code"].(string)
	return c
}

// --- Calling Texting as a viewer, through the core's /m/ route ---

func (k *kit) ctx(who, matter string) string {
	k.t.Helper()
	return k.ContextFor(who, texting.ID, matter)
}

func at(path, tok string) string {
	sep := "?"
	if strings.Contains(path, "?") {
		sep = "&"
	}
	return "/m/" + texting.ID + path + sep + "context=" + url.QueryEscape(tok)
}

// do calls a Texting page or endpoint as who. body is nil, JSON or url.Values.
func (k *kit) do(who, method, path string, body any) coretest.Resp {
	k.t.Helper()
	return k.doTok(k.As(who), k.ctx(who, ""), method, path, body)
}

func (k *kit) csrfFor(u *coretest.User, tok string) string {
	u.Do(http.MethodGet, at("/static/style.css", tok), nil)
	v, _ := k.frameCSRF.Load(tok)
	s, _ := v.(string)
	return s
}

func (k *kit) doTok(u *coretest.User, tok, method, path string, body any) coretest.Resp {
	k.t.Helper()
	p := at(path, tok)
	if method == http.MethodGet {
		return u.Do(method, p, nil)
	}
	csrf := k.csrfFor(u, tok)
	if values, ok := body.(url.Values); ok {
		return u.Raw(method, p, []byte(values.Encode()), "Content-Type", "application/x-www-form-urlencoded", "X-CSRF-Token", csrf)
	}
	raw, err := json.Marshal(body)
	if err != nil {
		k.t.Fatal(err)
	}
	return u.Raw(method, p, raw, "Content-Type", "application/json", "X-CSRF-Token", csrf)
}

func (k *kit) want(r coretest.Resp, code int) coretest.Resp {
	k.t.Helper()
	if r.Code != code {
		k.t.Fatalf("status %d, want %d: %s", r.Code, code, r.Body)
	}
	return r
}

func (k *kit) decode(r coretest.Resp, v any) {
	k.t.Helper()
	if err := json.Unmarshal([]byte(r.Body), v); err != nil {
		k.t.Fatalf("not JSON (%d): %s", r.Code, r.Body)
	}
}

func (k *kit) id(r coretest.Resp) string {
	k.t.Helper()
	id, _ := r.JSON["id"].(string)
	if id == "" {
		k.t.Fatalf("no id in %d %s", r.Code, r.Body)
	}
	return id
}

// mdb is Texting's own database login, opened once per test.
func (k *kit) mdb() *sql.DB {
	if k.db == nil {
		k.db = k.ModuleDB(texting.ID)
	}
	return k.db
}

// count runs a counting query on Texting's own schema as its own login.
func (k *kit) count(q string, args ...any) int {
	k.t.Helper()
	var n int
	if err := k.mdb().QueryRow(q, args...).Scan(&n); err != nil {
		k.t.Fatalf("%s: %v", q, err)
	}
	return n
}

func (k *kit) str(q string, args ...any) string {
	k.t.Helper()
	var s string
	if err := k.mdb().QueryRow(q, args...).Scan(&s); err != nil {
		k.t.Fatalf("%s: %v", q, err)
	}
	return s
}

// --- The synthetic firm ---

type world struct {
	Matter, MatterNumber, County string
	Avery, Riley                 string
}

func (k *kit) world() world {
	k.t.Helper()
	a := k.Admin
	for key, v := range map[string]string{
		"firm.name": "Example Law LLC", "firm.time_zone": "America/Chicago", "firm.email": "office@example.test",
	} {
		a.Must(http.StatusOK, "PATCH", "/api/v1/settings/"+key, map[string]any{"value": v})
	}
	w := world{}
	w.County = k.id(a.Must(http.StatusCreated, "POST", "/api/v1/counties", map[string]any{"name": "Testcounty", "state": "MO"}))
	w.Matter = k.openMatter("Sample v. Placeholder", w.County)
	var m struct {
		Number string `json:"number"`
	}
	k.decode(a.Must(http.StatusOK, "GET", "/api/v1/matters/"+w.Matter, nil), &m)
	w.MatterNumber = m.Number
	w.Avery = k.contact("Avery", "Sample", averyNumber)
	k.party(w.Matter, w.Avery, "client")
	w.Riley = k.contact("Riley", "Placeholder", rileyNumber)
	k.party(w.Matter, w.Riley, "opposing party")
	return w
}

func (k *kit) openMatter(name, county string) string {
	k.t.Helper()
	return k.id(k.Admin.Must(http.StatusCreated, "POST", "/api/v1/matters", map[string]any{
		"name": name, "practice_area_id": k.PracticeArea, "billing_type": "hourly",
		"opened_on": time.Now().UTC().Format(time.DateOnly), "county_id": county,
		"responsible_attorney_user_id": k.Attorney.ID,
	}))
}

func (k *kit) contact(given, family, mobile string) string {
	k.t.Helper()
	id := k.id(k.Admin.Must(http.StatusCreated, "POST", "/api/v1/contacts", map[string]any{"kind": "person", "given_name": given, "family_name": family}))
	if mobile != "" {
		k.phone(id, "mobile", mobile, true)
	}
	return id
}

func (k *kit) phone(contact, label, e164 string, primary bool) {
	k.t.Helper()
	k.Admin.Must(http.StatusCreated, "POST", "/api/v1/contact-phones", map[string]any{
		"contact_id": contact, "label": label, "e164": e164, "primary": primary,
		"effective_from": time.Now().UTC().Format(time.DateOnly),
	})
}

func (k *kit) party(matter, contact, role string) {
	k.t.Helper()
	k.Admin.Must(http.StatusCreated, "POST", "/api/v1/matter-parties", map[string]any{
		"matter_id": matter, "contact_id": contact, "role": role, "primary": role == "client",
	})
}

// settings saves texting settings through Texting's own admin endpoint.
func (k *kit) settings(values map[string]any) {
	k.t.Helper()
	k.want(k.do(coretest.Admin, "POST", "/api/settings", values), http.StatusOK)
}

// on turns texting on, sends through provider A and reads the firm numbers.
func (k *kit) on() {
	k.t.Helper()
	k.settings(map[string]any{"texting_on": true, "provider": providerA})
	k.want(k.do(coretest.Admin, "POST", "/api/numbers/refresh", map[string]any{}), http.StatusOK)
}

// consent records consent for e164 as staff.
func (k *kit) consent(who, e164 string) coretest.Resp {
	k.t.Helper()
	return k.do(who, "POST", "/api/consent", map[string]any{"e164": e164, "how": "Said yes on the phone", "source": "staff"})
}

// convFor is the conversation id with the outside number, or "".
func (k *kit) convFor(e164 string) string {
	k.t.Helper()
	var id string
	err := k.mdb().QueryRow(`SELECT id FROM conversations WHERE outside_e164=$1 ORDER BY created_at LIMIT 1`, e164).Scan(&id)
	if err != nil {
		return ""
	}
	return id
}

// timeline counts the matter's texting timeline events in the core.
func (k *kit) timeline(matter, action string) int {
	k.t.Helper()
	return k.Count(`SELECT COUNT(*) FROM core.events WHERE matter_id=$1 AND action=$2`, matter, action)
}

func readAll(r io.Reader) string { b, _ := io.ReadAll(r); return string(b) }
