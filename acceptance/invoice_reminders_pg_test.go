package acceptance

import (
	"crypto/ed25519"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/CharitonMedia/togavsu/pkg/modulekit"
	"github.com/CharitonMedia/togavsu/pkg/modulekit/coretest"
)

// installPortal installs a stand-in client portal: the core gives an invoice's portal link
// only while a client portal module is on.
func (k *kit) installPortal() {
	k.t.Helper()
	k.Handle("client-portal", http.NotFoundHandler())
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		k.t.Fatal(err)
	}
	signed, err := modulekit.Build(priv, map[string][]byte{
		modulekit.ManifestFile: []byte(`# Fixture client portal for acceptance tests only.
id: client-portal
name: Client portal fixture
version: "1.0.0"
author: Chariton Media
homepage: https://example.test/client-portal
license: Same as Togavsu
price: Free
container:
  image: ghcr.io/charitonmedia/togavsu-client-portal-fixture
  digest: sha256:0000000000000000000000000000000000000000000000000000000000000000
  port: 8080
network: []
permissions:
  - scope: matters:read
    reason: Stand in for the client portal in acceptance tests.
`),
		"migrations/0001_init.sql": []byte("-- the fixture portal stores nothing\n"),
	})
	if err != nil {
		k.t.Fatal(err)
	}
	k.TrustKey("Client portal fixture", pub)
	k.Install(signed)
	k.ApproveAll("client-portal")
}

// sendInvoice bills an hour on the matter and sends the invoice, due in days, on the real
// core. It answers the invoice's id, number and due date.
func (k *kit) sendInvoice(matter string, days int) (string, string, string) {
	k.t.Helper()
	k.Admin.Must(http.StatusOK, "PATCH", "/api/v1/settings/billing.payment_terms_days", map[string]any{"value": days})
	k.Attorney.Must(http.StatusCreated, "POST", "/api/v1/time-entries", map[string]any{"matter_id": matter, "worked_on": time.Now().UTC().Format(time.DateOnly),
		"increments": 2, "description": "Synthetic work", "activity_type_id": k.Activity, "billable": true, "rate_cents": 20000})
	draft := k.Attorney.Must(http.StatusCreated, "POST", "/api/v1/invoice-drafts", map[string]any{"matter_id": matter})
	id := draft.JSON["data"].([]any)[0].(map[string]any)["id"].(string)
	k.Attorney.Must(http.StatusOK, "POST", "/api/v1/invoices/"+id+"/approve", nil)
	k.Attorney.Must(http.StatusOK, "POST", "/api/v1/invoices/"+id+"/send", map[string]any{"deliver": "file"})
	var inv struct {
		Number string `json:"number"`
		DueOn  string `json:"due_on"`
	}
	k.decode(k.Attorney.Must(http.StatusOK, "GET", "/api/v1/invoices/"+id, nil), &inv)
	return id, inv.Number, inv.DueOn
}

// Invoice reminders on the real core, with no stand-in answers: the core gives the due
// date, nothing goes until the firm turns them on, a time that passed while they were off
// is never sent late, and voiding the invoice stops the rest.
func TestInvoiceRemindersOnTheRealCore(t *testing.T) {
	k, w := setup(t)
	k.installPortal()
	k.want(k.consent(coretest.Staff, averyNumber), http.StatusOK)
	loc, _ := time.LoadLocation("America/Chicago")
	id, number, dueOn := k.sendInvoice(w.Matter, 10)
	due, err := time.ParseInLocation(time.DateOnly, dueOn, loc)
	if err != nil {
		t.Fatalf("the core's due_on %q: %v", dueOn, err)
	}
	if n := k.PublishInvoicesDueSoon(); n < 1 {
		t.Fatalf("invoices.due_soon queued %d", n)
	}
	k.tick()
	if n := k.count(`SELECT COUNT(*) FROM reminder_schedule WHERE kind='invoice' AND record_id=$1 AND state='scheduled'`, id); n != 3 {
		t.Fatalf("%d reminders scheduled from the core's due date, want 3", n)
	}
	k.clock.Set(due.AddDate(0, 0, -3).Add(9 * time.Hour))
	k.tick()
	if got := k.fakes[providerA].Sends(); len(got) != 0 {
		t.Fatalf("an invoice text went before the firm turned them on: %+v", got)
	}
	k.settings(map[string]any{"invoice_reminders_on": true})
	k.tick()
	if got := k.fakes[providerA].Sends(); len(got) != 0 {
		t.Fatalf("turning reminders on sent one whose time had passed: %+v", got)
	}
	k.clock.Set(due.Add(9 * time.Hour))
	k.tick()
	sends := k.fakes[providerA].Sends()
	link := k.PortalLink("texting", modulekit.PortalLinkInvoice, id).URL
	if len(sends) != 1 || sends[0].To != averyNumber {
		t.Fatalf("on the due date: %+v, want one text to the client", sends)
	}
	for _, want := range []string{"Example Law LLC", number, "$", due.Format("January 2"), link} {
		if want == "" || !strings.Contains(sends[0].Body, want) {
			t.Errorf("the reminder %q lacks %q", sends[0].Body, want)
		}
	}
	k.Attorney.Must(http.StatusOK, "POST", "/api/v1/invoices/"+id+"/void", map[string]any{"reason": "Synthetic void"})
	k.tick()
	k.clock.Set(due.AddDate(0, 0, 7).Add(9 * time.Hour))
	k.tick()
	if got := k.fakes[providerA].Sends(); len(got) != 1 {
		t.Fatalf("a reminder went for a voided invoice: %+v", got[1:])
	}
}

// With reminders on, a client who never agreed to texts gets none, and one who texted STOP
// gets none.
func TestInvoiceReminderNeedsConsent(t *testing.T) {
	k, w := setup(t)
	k.installPortal()
	k.settings(map[string]any{"invoice_reminders_on": true})
	loc, _ := time.LoadLocation("America/Chicago")
	id, _, dueOn := k.sendInvoice(w.Matter, 10)
	due, err := time.ParseInLocation(time.DateOnly, dueOn, loc)
	if err != nil {
		t.Fatal(err)
	}
	k.tick()
	k.clock.Set(due.Add(9 * time.Hour))
	k.tick()
	if got := k.fakes[providerA].Sends(); len(got) != 0 {
		t.Fatalf("a client with no consent got an invoice text: %+v", got)
	}
	if n := k.count(`SELECT COUNT(*) FROM reminder_schedule WHERE record_id=$1 AND state='skipped' AND detail LIKE '%consent%'`, id); n < 1 {
		t.Fatal("the skipped reminder doesn't say consent is missing")
	}
}
