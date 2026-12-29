package acceptance

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	texting "github.com/CharitonMedia/togavsu-texting"
	"github.com/CharitonMedia/togavsu/pkg/modulekit"
	"github.com/CharitonMedia/togavsu/pkg/modulekit/coretest"
)

// futureCore stands in front of the real composed core. When a test turns it on, it
// answers CORE-42 portal links and CORE-44 file share links with fixed addresses a test
// can match, and an invoice with a due date (CORE-41), which the pinned core's invoice
// read doesn't carry yet. Every other request goes to the real core unchanged. Each
// endpoint is off until a test turns it on, so the rest of the suite, repin_pg_test.go
// included, runs against the pinned core alone, which serves portal links (the signature
// kind too) and share links itself.
type futureCore struct {
	*httptest.Server
	mu       sync.Mutex
	core     *url.URL
	on       bool
	invoices map[string]map[string]any
	shares   []string
	// Fault injection for the review fixes: failures on chosen core paths, matters the
	// core has deleted, and matters refused to the module's own principal. These apply
	// whether or not the CORE-41/42/44 endpoints are on.
	faults []*fault
	gone   map[string]bool
	hidden map[string]bool
	// decoys puts this many record files with other bytes at the top of every matter's
	// file list (review_fixes5_pg_test.go), and decoyReads counts the version reads of them.
	decoys, decoyReads int
	// before runs a function once, before the next request for its method and path goes
	// on to the core, as another process acting at that moment would.
	before map[string]func()
	// signatures are the signing request ids the CORE-42 signature kind gives an address
	// for (the integration core's portal page, /portal/signatures/{id}); any other id is
	// not found. noSignature makes the portal links endpoint refuse kind=signature as a
	// validation error, as a core without the signature kind does. linkReads lists each
	// portal link read as kind, id and whether it carried a viewer context.
	signatures  map[string]bool
	noSignature bool
	linkReads   []linkRead
	// planRead, when set, answers GET /api/v1/payment-plans/{id} on Texting's own token
	// (no viewer context) in place of the core's service read, for a plan the core doesn't
	// hold or a read the core refuses.
	planRead func(id string) (int, string)
}

// linkRead is one GET /api/v1/portal/links the fixture answered.
type linkRead struct {
	kind, id string
	context  bool
}

// fault answers the next requests to one core path with an error. skip lets that many
// matching requests through first.
type fault struct {
	method, path string
	skip, left   int
	status       int
	// lose passes the request to the core and then answers status anyway, as when the
	// core did the work and the answer was lost on the way back.
	lose bool
}

func newFutureCore(t *testing.T, coreURL string) *futureCore {
	f := &futureCore{invoices: map[string]map[string]any{}, gone: map[string]bool{}, hidden: map[string]bool{}, signatures: map[string]bool{}}
	f.setCore(coreURL)
	f.Server = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.Close)
	return f
}

func (f *futureCore) setCore(raw string) {
	u, err := url.Parse(raw)
	if err != nil {
		panic(err)
	}
	f.mu.Lock()
	f.core = u
	f.mu.Unlock()
}

func (f *futureCore) enable() {
	f.mu.Lock()
	f.on = true
	f.mu.Unlock()
}

func (f *futureCore) invoice(id string, inv map[string]any) {
	f.mu.Lock()
	f.invoices[id] = inv
	f.mu.Unlock()
}

// signingRequest makes the signature kind give an address for this signing request id.
func (f *futureCore) signingRequest(id string) {
	f.mu.Lock()
	f.signatures[id] = true
	f.mu.Unlock()
}

// withoutSignatureKind makes the portal links endpoint refuse kind=signature as a core
// that doesn't serve it does.
func (f *futureCore) withoutSignatureKind() {
	f.mu.Lock()
	f.noSignature = true
	f.mu.Unlock()
}

func (f *futureCore) portalLinkReads() []linkRead {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]linkRead(nil), f.linkReads...)
}

func (f *futureCore) shareLinks() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.shares...)
}

// failNext makes the core answer status to n requests for method and path, after letting
// skip of them through.
func (f *futureCore) failNext(method, path string, skip, n, status int) {
	f.mu.Lock()
	f.faults = append(f.faults, &fault{method: method, path: path, skip: skip, left: n, status: status})
	f.mu.Unlock()
}

// loseNext lets n requests for method and path reach the core, then answers each with
// status as if the answer was lost.
func (f *futureCore) loseNext(method, path string, n, status int) {
	f.mu.Lock()
	f.faults = append(f.faults, &fault{method: method, path: path, left: n, status: status, lose: true})
	f.mu.Unlock()
}

// goneMatter makes the core answer not found for the matter to everyone, the module's own
// principal included, as it does for a matter it has deleted. The row stays in core.matters
// because Texting's links hold it until the release.
func (f *futureCore) goneMatter(id string) {
	f.mu.Lock()
	f.gone[id] = true
	f.mu.Unlock()
}

// hideFromModule makes the core refuse the matter to Texting's own principal, as a race
// would, while people still read it with their own context: a read of the matter, and an
// upload filed on it, without a viewer context answer not found.
func (f *futureCore) hideFromModule(id string) {
	f.mu.Lock()
	f.hidden[id] = true
	f.mu.Unlock()
}

// injected answers a request from the fault table, or reports false to pass it on.
func (f *futureCore) injected(w http.ResponseWriter, r *http.Request) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, ft := range f.faults {
		if ft.left == 0 || ft.method != r.Method || ft.path != r.URL.Path {
			continue
		}
		if ft.skip > 0 {
			ft.skip--
			continue
		}
		ft.left--
		if ft.lose {
			rec := httptest.NewRecorder()
			httputil.NewSingleHostReverseProxy(f.core).ServeHTTP(rec, r)
		}
		code := "unavailable"
		if ft.status == http.StatusNotFound {
			code = "not_found"
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(ft.status)
		_ = json.NewEncoder(w).Encode(map[string]string{"code": code, "message": "The test core refused this request."})
		return true
	}
	if f.serveDecoys(w, r) {
		return true
	}
	if r.Method == http.MethodPost && r.URL.Path == "/api/v1/file-uploads" && r.Header.Get(texting.ContextHeader) == "" && len(f.hidden) > 0 {
		body, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(body))
		var start struct {
			MatterID string `json:"matter_id"`
		}
		if json.Unmarshal(body, &start) == nil && f.hidden[start.MatterID] {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(map[string]string{"code": "not_found", "message": "That isn't here."})
			return true
		}
	}
	id, isMatter := strings.CutPrefix(r.URL.Path, "/api/v1/matters/")
	if isMatter && !strings.Contains(id, "/") && r.Method == http.MethodGet && (f.gone[id] || f.hidden[id] && r.Header.Get(texting.ContextHeader) == "") {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_ = json.NewEncoder(w).Encode(map[string]string{"code": "not_found", "message": "That isn't here."})
		return true
	}
	return false
}

// beforeNext runs fn once, before the next request for method and path reaches the core.
func (f *futureCore) beforeNext(method, path string, fn func()) {
	f.mu.Lock()
	if f.before == nil {
		f.before = map[string]func(){}
	}
	f.before[method+" "+path] = fn
	f.mu.Unlock()
}

// servePlanReads answers the service read of a payment plan in the core's place; read
// gives the answer for a plan id.
func (f *futureCore) servePlanReads(read func(id string) (int, string)) {
	f.mu.Lock()
	f.planRead = read
	f.mu.Unlock()
}

func (f *futureCore) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	fn := f.before[r.Method+" "+r.URL.Path]
	delete(f.before, r.Method+" "+r.URL.Path)
	planRead := f.planRead
	f.mu.Unlock()
	if fn != nil {
		fn()
	}
	if f.injected(w, r) {
		return
	}
	if id, ok := strings.CutPrefix(r.URL.Path, "/api/v1/payment-plans/"); ok && planRead != nil && r.Method == http.MethodGet &&
		!strings.Contains(id, "/") && r.Header.Get(texting.ContextHeader) == "" {
		code, body := planRead(id)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_, _ = w.Write([]byte(body))
		return
	}
	f.mu.Lock()
	on, core := f.on, f.core
	inv, isInvoice := f.invoices[strings.TrimPrefix(r.URL.Path, "/api/v1/invoices/")]
	f.mu.Unlock()
	if on && r.Header.Get("Authorization") != "" {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/portal/links":
			q := r.URL.Query()
			kind, id := q.Get("kind"), q.Get("id")
			f.mu.Lock()
			f.linkReads = append(f.linkReads, linkRead{kind: kind, id: id, context: r.Header.Get(texting.ContextHeader) != ""})
			known, noSig := f.signatures[id], f.noSignature
			f.mu.Unlock()
			switch {
			case kind == "invoice" || kind == "plan" || kind == "payment_method":
				writeOK(w, map[string]string{"url": "https://portal.example.test/portal/pay?kind=" + kind + "&id=" + id})
			case kind == "signature" && !noSig && known:
				writeOK(w, map[string]string{"kind": kind, "id": id, "url": "https://portal.example.test/portal/signatures/" + url.PathEscape(id)})
			case kind == "signature" && !noSig:
				writeProblemJSON(w, http.StatusNotFound, "not_found", "signature request not found")
			default:
				writeProblemJSON(w, http.StatusBadRequest, "validation", "kind must be invoice, plan or payment_method.")
			}
			return
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/api/v1/files/") && strings.HasSuffix(r.URL.Path, "/share-link"):
			link := "https://files.example.test/s/" + strings.ReplaceAll(uuid(), "-", "") + "?sig=" + strings.ReplaceAll(uuid(), "-", "")
			f.mu.Lock()
			f.shares = append(f.shares, link)
			f.mu.Unlock()
			writeOK(w, map[string]string{"url": link, "expires_at": time.Now().Add(time.Hour).UTC().Format(time.RFC3339)})
			return
		case r.Method == http.MethodGet && isInvoice:
			writeOK(w, inv)
			return
		}
	}
	httputil.NewSingleHostReverseProxy(core).ServeHTTP(w, r)
}

// writeProblemJSON answers as the core's writeErr does.
func writeProblemJSON(w http.ResponseWriter, status int, code, msg string) {
	w.Header().Set("Content-Type", "application/problem+json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"code": code, "message": msg, "status": status})
}

func writeOK(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

// coreEvent delivers a core event to Texting signed as the core, as the core's pump
// does, for a test that needs an event about a record the fixture answers for.
func (k *kit) coreEvent(action, recordType, recordID, matter string) {
	k.t.Helper()
	body, _ := json.Marshal(map[string]any{"id": uuid(), "action": action, "record_type": recordType, "record_id": recordID,
		"matter_id": matter, "occurred_at": time.Now().UTC().Format(time.RFC3339), "module": ""})
	req := httptest.NewRequest(http.MethodPost, "/events", bytes.NewReader(body))
	for key, v := range modulekit.SignCoreWebhookHeaders(k.secret, time.Now(), body) {
		req.Header[key] = v
	}
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	k.srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		k.t.Fatalf("core event %s: %d %s", action, rec.Code, rec.Body.String())
	}
	k.tick()
}

// MOD-TXT-07: an invoice reminder carries the CORE-42 link for that invoice and stops
// once the balance is zero. Runs on the CORE-41 and CORE-42 fixture above.
func TestModTxt07InvoiceReminderLinkAndStop(t *testing.T) {
	k, w := setup(t)
	k.future.enable()
	k.want(k.consent(coretest.Staff, averyNumber), http.StatusOK)
	k.settings(map[string]any{"invoice_reminders_on": true})
	loc, _ := time.LoadLocation("America/Chicago")
	n := time.Now().In(loc)
	dueDay := time.Date(n.Year(), n.Month(), n.Day()+10, 0, 0, 0, 0, loc)
	const inv = "6d1b9a52-6a52-4c39-9d3e-1f0c2b7a7a07"
	k.future.invoice(inv, map[string]any{"id": inv, "number": "INV-0007", "status": "sent", "balance_due_cents": 12500,
		"matter_id": w.Matter, "due_on": dueDay.Format("2006-01-02")})
	k.coreEvent("invoices.due_soon", "invoice", inv, w.Matter)
	if n := k.count(`SELECT COUNT(*) FROM reminder_schedule WHERE record_id=$1 AND state='scheduled'`, inv); n != 3 {
		t.Fatalf("%d invoice reminders scheduled, want 3", n)
	}
	k.clock.Set(dueDay.AddDate(0, 0, -3).Add(9 * time.Hour))
	k.tick()
	sends := k.fakes[providerA].Sends()
	if len(sends) != 1 || !strings.Contains(sends[0].Body, "INV-0007") || !strings.Contains(sends[0].Body, "$125.00") ||
		!strings.Contains(sends[0].Body, "https://portal.example.test/portal/pay?kind=invoice&id="+inv) {
		t.Fatalf("invoice reminder: %+v", sends)
	}
	k.future.invoice(inv, map[string]any{"id": inv, "number": "INV-0007", "status": "paid", "balance_due_cents": 0,
		"matter_id": w.Matter, "due_on": dueDay.Format("2006-01-02")})
	k.clock.Set(dueDay.Add(9 * time.Hour))
	k.tick()
	k.clock.Set(dueDay.AddDate(0, 0, 7).Add(9 * time.Hour))
	k.tick()
	if len(k.fakes[providerA].Sends()) != 1 {
		t.Fatal("an invoice reminder went after the balance reached zero")
	}
	if n := k.count(`SELECT COUNT(*) FROM reminder_schedule WHERE record_id=$1 AND state='cancelled'`, inv); n != 2 {
		t.Fatalf("%d reminders cancelled, want 2", n)
	}
}

// Payment plan notices follow payments.plan_offered with the plan's portal link.
func TestPlanOfferedNotice(t *testing.T) {
	k, w := setup(t)
	k.future.enable()
	k.want(k.consent(coretest.Staff, averyNumber), http.StatusOK)
	const plan = "0b6f0c55-5b47-4f43-8a51-5a8f3c0e0b01"
	k.future.servePlanReads(func(id string) (int, string) {
		if id != plan {
			return http.StatusNotFound, `{"code":"not_found","message":"payment plan not found"}`
		}
		raw, _ := json.Marshal(map[string]any{"id": plan, "matter_id": w.Matter, "payer_contact_id": w.Avery, "status": "offered"})
		return http.StatusOK, string(raw)
	})
	k.coreEvent("payments.plan_offered", "payment_plan", plan, w.Matter)
	sends := k.fakes[providerA].Sends()
	if len(sends) != 1 || !strings.Contains(sends[0].Body, "https://portal.example.test/portal/pay?kind=plan&id="+plan) {
		t.Fatalf("plan notice: %+v", sends)
	}
}

// MOD-TXT-13: an attachment goes to the provider as a CORE-44 share link, and no module
// table, log, page or response holds that link.
func TestModTxt13ShareLinkNeverKept(t *testing.T) {
	k, w := setup(t)
	k.future.enable()
	k.want(k.consent(coretest.Staff, averyNumber), http.StatusOK)
	shared := k.file(w.Matter, "Signed engagement letter.pdf", true)
	resp := k.want(k.do(coretest.Staff, "POST", "/api/matters/"+w.Matter+"/send", map[string]any{"contact_id": w.Avery, "body": "Your copy", "file_ids": []string{shared}}), http.StatusOK)
	links := k.future.shareLinks()
	sends := k.fakes[providerA].Sends()
	if len(links) != 1 || len(sends) != 1 || len(sends[0].Media) != 1 || sends[0].Media[0] != links[0] {
		t.Fatalf("links %v, sends %+v", links, sends)
	}
	link := links[0]
	token := link[strings.LastIndex(link, "/")+1:]
	conv := k.convFor(averyNumber)
	bodies := []string{resp.Body, k.logs.String()}
	for _, p := range []string{"/conversations/" + conv, "/api/conversations/" + conv, "/matter?matter_id=" + w.Matter, "/"} {
		bodies = append(bodies, k.do(coretest.Staff, "GET", p, nil).Body)
	}
	for _, b := range bodies {
		if strings.Contains(b, "files.example.test") || strings.Contains(b, token) {
			t.Fatal("a page, response or log holds the share link")
		}
	}
	rows, err := k.mdb().Query(`SELECT table_name, column_name FROM information_schema.columns WHERE table_schema = current_schema() AND data_type IN ('text','jsonb','bytea','character varying')`)
	if err != nil {
		t.Fatal(err)
	}
	type col struct{ table, column string }
	cols := []col{}
	for rows.Next() {
		var c col
		if err := rows.Scan(&c.table, &c.column); err != nil {
			t.Fatal(err)
		}
		cols = append(cols, c)
	}
	rows.Close()
	for _, c := range cols {
		if n := k.count(`SELECT COUNT(*) FROM "` + c.table + `" WHERE strpos(encode(convert_to("` + c.column + `"::text,'UTF8'),'escape'), 'files.example.test') > 0`); n != 0 {
			t.Fatalf("%s.%s holds the share link", c.table, c.column)
		}
	}
	if k.count(`SELECT COUNT(*) FROM media WHERE direction='out' AND file_id=$1 AND state='attached'`, shared) != 1 {
		t.Fatal("the outbound attachment isn't recorded by its file id")
	}
}
