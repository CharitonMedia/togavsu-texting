package acceptance

import (
	"crypto/ed25519"
	"database/sql"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/CharitonMedia/togavsu-texting/internal/ids"
	"github.com/CharitonMedia/togavsu/pkg/modulekit"
	"github.com/CharitonMedia/togavsu/pkg/modulekit/coretest"
)

// These tests run on the pinned core alone, with the CORE-41/42/44 fixture
// (future_core_pg_test.go) left off, for the parts the core now serves: signing links
// (CORE-42 kind signature), attachments as CORE-44 share links, payment plan notices
// (payments.plan_offered and the CORE-42 plan link) and the CORE-43 phone lookup.

// signingFixture is a stand-in for lawpay-docuseal with only what the core reads for a
// signing link: the signature_requests view (lawpay-docuseal SPEC 4.4) and the client
// sign tab (SPEC 4.5), as the core's own portal signature tests use.
const signingFixture = "lawpay-docuseal"

const signingFixtureManifest = `# Signing stand-in for acceptance tests only.
id: lawpay-docuseal
name: Signing fixture
version: "1.0.0"
author: Chariton Media
homepage: https://example.test/signing-fixture
license: Same as Togavsu
price: Free
container:
  image: ghcr.io/charitonmedia/togavsu-signing-fixture
  digest: sha256:0000000000000000000000000000000000000000000000000000000000000000
  port: 8080
network: []
permissions:
  - scope: files:read
    reason: Key signer rows to the file being signed.
  - scope: matters:read
    reason: Name the matter on signer rows.
tabs:
  - id: sign
    title: Sign
    placement: client
    path: /client/sign
    params: [signing_request_id, return_to]
    nav: false
data:
  views:
    - name: signature_requests
      record: file
      key: file_id
      columns:
        - name: file_id
        - name: signing_request_id
        - name: matter_id
        - name: signer_contact_id
        - name: status
        - name: sent_at
        - name: expires_at
`

const signingFixtureMigration = `CREATE TABLE signer_slots (
  id TEXT PRIMARY KEY,
  file_id TEXT NOT NULL REFERENCES core.files (id) ON DELETE RESTRICT,
  signing_request_id TEXT NOT NULL,
  matter_id TEXT NOT NULL REFERENCES core.matters (id) ON DELETE RESTRICT,
  signer_contact_id TEXT NOT NULL,
  status TEXT NOT NULL,
  sent_at BIGINT NOT NULL,
  expires_at BIGINT
);

CREATE VIEW signature_requests AS
  SELECT s.file_id, s.signing_request_id, s.matter_id, s.signer_contact_id, s.status, s.sent_at, s.expires_at
  FROM signer_slots s;
`

// installSigning installs the signing stand-in and returns its database.
func (k *kit) installSigning() *sql.DB {
	k.t.Helper()
	var db *sql.DB
	k.Serve(signingFixture, func(m coretest.Module) http.Handler {
		db = m.DB
		return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	})
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		k.t.Fatal(err)
	}
	signed, err := modulekit.Build(priv, map[string][]byte{
		modulekit.ManifestFile:     []byte(signingFixtureManifest),
		"migrations/0001_init.sql": []byte(signingFixtureMigration),
	})
	if err != nil {
		k.t.Fatal(err)
	}
	k.TrustKey("Signing fixture", pub)
	k.Install(signed)
	k.ApproveAll(signingFixture)
	if db == nil {
		db = k.ModuleDB(signingFixture)
	}
	return db
}

// A signing link by text on the real core: the core's CORE-42 signature kind gives the
// portal signing page for the request, and Texting texts that address in place of {link}.
func TestSigningLinkOnPinnedCore(t *testing.T) {
	k, w := setup(t)
	db := k.installSigning()
	k.want(k.consent(coretest.Staff, averyNumber), http.StatusOK)
	file := k.file(w.Matter, "Engagement letter.pdf", true)
	sig := ids.New()
	if _, err := db.Exec(`INSERT INTO signer_slots(id,file_id,signing_request_id,matter_id,signer_contact_id,status,sent_at) VALUES($1,$2,$3,$4,$5,'sent',$6)`,
		ids.New(), file, sig, w.Matter, w.Avery, time.Now().Unix()); err != nil {
		t.Fatal(err)
	}
	words := "Example Law LLC: your engagement letter is ready to sign: {link}"
	res := smsOK(t, "signing link", k.smsSend(coretest.Staff, uuid(), map[string]any{"contact_id": w.Avery, "matter_id": w.Matter,
		"body": words, "kind": "link_notice", "link_kind": "signature", "link_id": sig}))
	sends := k.fakes[providerA].Sends()
	if len(sends) != 1 || !strings.HasPrefix(sends[0].Body, "Example Law LLC: your engagement letter is ready to sign: https://") ||
		!strings.HasSuffix(sends[0].Body, "/portal/signatures/"+sig) || strings.Contains(sends[0].Body, "{link}") {
		t.Fatalf("signing link sends %+v", sends)
	}
	if got := k.str(`SELECT body FROM messages WHERE id=$1`, res["message_id"]); got != sends[0].Body {
		t.Fatalf("stored signing text %q, sent %q", got, sends[0].Body)
	}
	// A signing request the core has no rows for sends nothing.
	if code := errCode(k.smsSend(coretest.Staff, uuid(), map[string]any{"contact_id": w.Avery, "matter_id": w.Matter,
		"body": words, "kind": "link_notice", "link_kind": "signature", "link_id": ids.New()})); code != "not_found" {
		t.Fatalf("unknown signing request answered %q, want not_found", code)
	}
	if n := len(k.fakes[providerA].Sends()); n != 1 {
		t.Fatalf("%d texts went, want only the first", n)
	}
}

// Review fix: with the signing module off, the core answers a signing link with 409. That
// is a link the core won't give, so the send answers invalid_input (sms.send.v1), sends
// nothing and keeps that answer for a repeat of the same request_id.
func TestSigningLinkCoreConflictIsInvalidInput(t *testing.T) {
	k, w := setup(t)
	k.want(k.consent(coretest.Staff, averyNumber), http.StatusOK)
	input := map[string]any{"contact_id": w.Avery, "matter_id": w.Matter, "body": "Please sign: {link}",
		"kind": "link_notice", "link_kind": "signature", "link_id": ids.New()}
	req := uuid()
	for i := 0; i < 2; i++ {
		resp := k.smsSend(coretest.Staff, req, input)
		if code := errCode(resp); code != "invalid_input" {
			t.Fatalf("try %d with the signing module off answered %v, want invalid_input", i+1, resp)
		}
	}
	if n := len(k.fakes[providerA].Sends()); n != 0 {
		t.Fatalf("%d texts went", n)
	}
	if n := k.count(`SELECT COUNT(*) FROM messages WHERE direction='out'`); n != 0 {
		t.Fatalf("%d outbound texts stored, want none", n)
	}
}

// Review fix: a sms.send.v1 body may carry a web address only over https, and a text
// with a link_kind (signing, invoice, plan, payment method) carries no address of its own. Either is refused as invalid_input before the core
// is asked, and nothing is sent or stored.
func TestSmsSendBodyAddresses(t *testing.T) {
	k, w := setup(t)
	k.want(k.consent(coretest.Staff, averyNumber), http.StatusOK)
	base := func(body string, extra map[string]any) map[string]any {
		in := map[string]any{"contact_id": w.Avery, "matter_id": w.Matter, "body": body, "kind": "message"}
		for key, v := range extra {
			in[key] = v
		}
		return in
	}
	sig := map[string]any{"kind": "link_notice", "link_kind": "signature", "link_id": ids.New()}
	refused := map[string]map[string]any{
		"plain http":              base("See http://example.test/letter", nil),
		"upper-case http":         base("See HTTP://example.test/letter", nil),
		"http beside {link}":      base("Pay at {link} or http://example.test/pay", map[string]any{"kind": "link_notice", "link_kind": "invoice", "link_id": ids.New()}),
		"signing https address":   base("Sign at {link} or https://sign.example.test/s/abc", sig),
		"signing http address":    base("Sign at {link} or http://sign.example.test/s/abc", sig),
		"signing address in caps": base("Sign at {link} or HTTPS://sign.example.test/s/abc", sig),
		// Review fix: a body with any link_kind carries no address of its own, with or
		// without a scheme.
		"scheme-less signing address": base("Sign at {link} or docuseal.example/s/abc", sig),
		"www signing address":         base("Sign at {link} or www.example.net/sign", sig),
		"https beside invoice {link}": base("Pay at {link} or https://pay.example.test/i/1", map[string]any{"kind": "link_notice", "link_kind": "invoice", "link_id": ids.New()}),
		"scheme-less beside plan":     base("Review at {link} or example.com/plan", map[string]any{"kind": "link_notice", "link_kind": "plan", "link_id": ids.New()}),
	}
	for name, in := range refused {
		if code := errCode(k.smsSend(coretest.Staff, uuid(), in)); code != "invalid_input" {
			t.Errorf("%s answered %q, want invalid_input", name, code)
		}
	}
	if n := len(k.fakes[providerA].Sends()); n != 0 {
		t.Fatalf("%d refused texts went", n)
	}
	if n := k.count(`SELECT COUNT(*) FROM messages WHERE direction='out'`); n != 0 {
		t.Fatalf("%d refused texts stored", n)
	}
	// An https address in a text that isn't a signing link goes.
	smsOK(t, "https address", k.smsSend(coretest.Staff, uuid(), base("Directions: https://example.test/map", nil)))
	if n := sendsOf(k.fakes[providerA], "Directions: https://example.test/map"); n != 1 {
		t.Fatalf("the https text went %d times, want once", n)
	}
}

// MOD-TXT-13 on the real core: an attachment goes to the provider as the core's CORE-44
// share link, and no module table holds that link.
func TestShareLinkOnPinnedCore(t *testing.T) {
	k, w := setup(t)
	k.want(k.consent(coretest.Staff, averyNumber), http.StatusOK)
	shared := k.file(w.Matter, "Signed engagement letter.pdf", true)
	k.want(k.do(coretest.Staff, "POST", "/api/matters/"+w.Matter+"/send", map[string]any{"contact_id": w.Avery, "body": "Your copy", "file_ids": []string{shared}}), http.StatusOK)
	sends := k.fakes[providerA].Sends()
	if len(sends) != 1 || len(sends[0].Media) != 1 || !strings.HasPrefix(sends[0].Media[0], "https://") {
		t.Fatalf("sends %+v, want one with the core's share link", sends)
	}
	link := sends[0].Media[0]
	token := link[strings.LastIndex(link, "/")+1:]
	if len(token) < 16 {
		t.Fatalf("share link %q has no token", link)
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
		if n := k.count(`SELECT COUNT(*) FROM "`+c.table+`" WHERE strpos(encode(convert_to("`+c.column+`"::text,'UTF8'),'escape'), $1) > 0`, token); n != 0 {
			t.Fatalf("%s.%s holds the share link", c.table, c.column)
		}
	}
	if k.count(`SELECT COUNT(*) FROM media WHERE direction='out' AND file_id=$1 AND state='attached'`, shared) != 1 {
		t.Fatal("the outbound attachment isn't recorded by its file id")
	}
}

// A payment plan offered on the real core reaches Texting as payments.plan_offered, and
// the notice carries the core's CORE-42 plan link.
func TestPlanOfferedNoticeOnPinnedCore(t *testing.T) {
	k, w := setup(t)
	k.want(k.consent(coretest.Staff, averyNumber), http.StatusOK)
	// The plan's payer comes from the plan read the core owes Texting's own token; the
	// links still come from the pinned core's CORE-42.
	readPlans(k)
	k.EnablePaymentPlans()
	k.Admin.Must(http.StatusCreated, "POST", "/api/v1/contact-emails", map[string]any{
		"contact_id": w.Avery, "label": "home", "email": "avery.sample@example.test", "primary": true})
	loc, _ := time.LoadLocation("America/Chicago")
	plan := k.OfferPaymentPlan(w.Matter, w.Avery, 60000, 0, 2, "month", time.Now().In(loc).AddDate(0, 0, 10).Format(time.DateOnly))
	k.tick()
	k.tick()
	sends := k.fakes[providerA].Sends()
	if len(sends) != 1 || sends[0].To != averyNumber || !strings.Contains(sends[0].Body, "https://") ||
		!strings.Contains(sends[0].Body, "/portal/plans/"+plan.ID) {
		t.Fatalf("plan notice sends %+v, want one with the plan's portal link", sends)
	}
	if n := k.count(`SELECT COUNT(*) FROM reminder_schedule WHERE record_id=$1 AND state='sent'`, plan.ID); n != 1 {
		t.Fatalf("%d plan notices recorded as sent, want 1", n)
	}
	// A failed installment reaches Texting as payments.plan_occurrence_failed, and its
	// notice carries the core's payment method link for the plan.
	first := time.Now().In(loc).AddDate(0, 0, 10).Format(time.DateOnly)
	plan = k.AuthorizePaymentPlan(k.Attorney, plan.ID)
	k.LawPay.ChargeInstallment(plan.RecurringID, first, false)
	if n := k.CheckPaymentPlans(); n != 1 {
		t.Fatalf("plan check read %d plans", n)
	}
	k.tick()
	k.tick()
	sends = k.fakes[providerA].Sends()
	if len(sends) != 2 || !strings.Contains(sends[1].Body, "https://") || !strings.Contains(sends[1].Body, plan.ID) || sends[1].Body == sends[0].Body {
		t.Fatalf("failed installment sends %+v, want a second text with the plan's payment method link", sends)
	}
}

// The matcher finds a number's contact through the core's CORE-43 phone lookup. A
// contact whose only matter is walled from Texting is still named on the conversation,
// which stays in triage with no matter, rather than looking like an unknown number that
// everyone in triage sees (CU3-04).
func TestMatcherPhoneLookupOnPinnedCore(t *testing.T) {
	k, w := setup(t)
	const jordanNumber = "+15555550102"
	sealed := k.openMatter("Sample v. Placeholder (sealed)", w.County)
	jordan := k.contact("Jordan", "Sample", jordanNumber)
	k.party(sealed, jordan, "client")
	k.Wall(sealed, k.Attorney)
	k.received(providerA, "a-in-lookup-walled", jordanNumber, "About my case")
	conv := k.convFor(jordanNumber)
	if got := k.str(`SELECT state||':'||COALESCE(contact_id,'')||':'||COALESCE(matter_id,'') FROM conversations WHERE id=$1`, conv); got != "triage:"+jordan+":" {
		t.Fatalf("conversation %s, want triage on Jordan with no matter", got)
	}
	// Staff outside the wall can't read Jordan, so they don't see the text; the attorney
	// inside the wall sees it in triage under Jordan's name.
	if hasConv(k.convs(coretest.Staff, "triage"), conv) || hasConv(k.convs(coretest.Staff, ""), conv) {
		t.Fatal("staff outside the wall see the walled client's text")
	}
	found := false
	for _, c := range k.convs(coretest.Attorney, "triage") {
		if c.ID == conv && c.ContactName == "Jordan Sample" {
			found = true
		}
	}
	if !found {
		t.Fatal("the attorney inside the wall doesn't see the text in triage under Jordan's name")
	}
	// Avery's number still matches the one open matter.
	k.received(providerA, "a-in-lookup-avery", averyNumber, "Hello")
	avery := k.convFor(averyNumber)
	if got := k.str(`SELECT state||':'||COALESCE(contact_id,'')||':'||COALESCE(matter_id,'') FROM conversations WHERE id=$1`, avery); got != "open:"+w.Avery+":"+w.Matter {
		t.Fatalf("Avery's conversation %s, want open on the matter", got)
	}
}
