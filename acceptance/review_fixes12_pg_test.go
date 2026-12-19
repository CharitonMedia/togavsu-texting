package acceptance

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/CharitonMedia/togavsu-texting/internal/ids"
	"github.com/CharitonMedia/togavsu/pkg/modulekit/coretest"
)

// Review fixes on the re-pin (PR 6): plan notices go to the plan's payer, read the plan's
// current state before they go, and a portal link the core won't give (409) is final.

const payerNumber = "+15555550104"

// readPlans turns on the fixture's stand-in for the owed service read of a payment plan
// (GET /api/v1/payment-plans/{id} on Texting's own token), answered from the real core
// as the matter's attorney reads it.
func readPlans(k *kit) {
	k.future.servePlanReads(func(id string) (int, string) {
		r := k.Attorney.Do(http.MethodGet, "/api/v1/payment-plans/"+id, nil)
		return r.Code, r.Body
	})
}

// planWorld adds Morgan, an authorized user on the matter with a mobile number, an email
// and consent, and turns payment plans on. Avery, the primary client, has consent too.
func planWorld(k *kit, w world) string {
	k.t.Helper()
	readPlans(k)
	k.want(k.consent(coretest.Staff, averyNumber), http.StatusOK)
	morgan := k.contact("Morgan", "Example", payerNumber)
	k.party(w.Matter, morgan, "authorized user")
	k.want(k.consent(coretest.Staff, payerNumber), http.StatusOK)
	k.EnablePaymentPlans()
	for c, e := range map[string]string{w.Avery: "avery.sample@example.test", morgan: "morgan.example@example.test"} {
		k.Admin.Must(http.StatusCreated, "POST", "/api/v1/contact-emails", map[string]any{
			"contact_id": c, "label": "home", "email": e, "primary": true})
	}
	return morgan
}

func planFirstOn() string {
	loc, _ := time.LoadLocation("America/Chicago")
	return time.Now().In(loc).AddDate(0, 0, 10).Format(time.DateOnly)
}

func sendsTo(f *fakeProvider, to string) int {
	n := 0
	for _, s := range f.Sends() {
		if s.To == to {
			n++
		}
	}
	return n
}

// A plan whose payer is an authorized user, not the primary client: both the offered and
// the failed-payment notices go to the payer, whose portal plan page they link to, and
// the client gets neither.
func TestPlanNoticesGoToThePayer(t *testing.T) {
	k, w := setup(t)
	morgan := planWorld(k, w)
	plan := k.OfferPaymentPlan(w.Matter, morgan, 60000, 0, 2, "month", planFirstOn())
	k.tick()
	k.tick()
	if n := sendsTo(k.fakes[providerA], payerNumber); n != 1 {
		t.Fatalf("the payer got %d plan offered texts, want 1: %+v", n, k.fakes[providerA].Sends())
	}
	plan = k.AuthorizePaymentPlan(k.Attorney, plan.ID)
	k.LawPay.ChargeInstallment(plan.RecurringID, planFirstOn(), false)
	if n := k.CheckPaymentPlans(); n != 1 {
		t.Fatalf("plan check read %d plans", n)
	}
	k.tick()
	k.tick()
	if n := sendsTo(k.fakes[providerA], payerNumber); n != 2 {
		t.Fatalf("the payer got %d plan texts, want 2: %+v", n, k.fakes[providerA].Sends())
	}
	if n := sendsTo(k.fakes[providerA], averyNumber); n != 0 {
		t.Fatalf("the primary client got %d plan texts, want none", n)
	}
	for _, s := range k.fakes[providerA].Sends() {
		if !strings.Contains(s.Body, plan.ID) {
			t.Fatalf("plan text %q doesn't link the plan", s.Body)
		}
	}
	if got := k.str(`SELECT string_agg(DISTINCT contact_id,',') FROM conversations WHERE outside_e164=$1`, payerNumber); got != morgan {
		t.Fatalf("the payer's conversation is on contact %q, want Morgan", got)
	}
	if n := k.count(`SELECT COUNT(*) FROM reminder_schedule WHERE record_id=$1 AND state='sent'`, plan.ID); n != 2 {
		t.Fatalf("%d plan notices recorded as sent, want 2", n)
	}
}

// A payer with no consent on record gets no automated plan text; the notice is recorded
// skipped with the reason, and nothing goes to the primary client instead.
func TestPlanNoticePayerWithoutConsentIsSkipped(t *testing.T) {
	k, w := setup(t)
	k.want(k.consent(coretest.Staff, averyNumber), http.StatusOK)
	k.settings(map[string]any{"require_consent": true})
	readPlans(k)
	morgan := k.contact("Morgan", "Example", payerNumber)
	k.party(w.Matter, morgan, "authorized user")
	k.EnablePaymentPlans()
	k.Admin.Must(http.StatusCreated, "POST", "/api/v1/contact-emails", map[string]any{
		"contact_id": morgan, "label": "home", "email": "morgan.example@example.test", "primary": true})
	plan := k.OfferPaymentPlan(w.Matter, morgan, 60000, 0, 2, "month", planFirstOn())
	k.tick()
	k.tick()
	if n := len(k.fakes[providerA].Sends()); n != 0 {
		t.Fatalf("%d texts went, want none", n)
	}
	if got := k.str(`SELECT state||':'||COALESCE(detail,'') FROM reminder_schedule WHERE record_id=$1`, plan.ID); !strings.HasPrefix(got, "skipped:") || !strings.Contains(got, "consent") {
		t.Fatalf("plan notice %q, want skipped for no consent", got)
	}
}

// A plan withdrawn after it was offered gets no "ready to review" text, and a plan
// cancelled after a failed payment gets no failed-payment text: each notice reads the
// plan's state just before it goes.
func TestPlanNoticeRechecksThePlan(t *testing.T) {
	k, w := setup(t)
	morgan := planWorld(k, w)
	withdrawn := k.OfferPaymentPlan(w.Matter, morgan, 60000, 0, 2, "month", planFirstOn())
	k.Attorney.Do("POST", "/api/v1/payment-plans/"+withdrawn.ID+"/withdraw", nil, "Idempotency-Key", "zz-withdraw-"+ids.New())
	if st := k.GetPaymentPlan(k.Attorney, withdrawn.ID).Status; st != "withdrawn" {
		t.Fatalf("plan is %s after withdraw", st)
	}
	k.tick()
	k.tick()
	if n := len(k.fakes[providerA].Sends()); n != 0 {
		t.Fatalf("%d texts went for a withdrawn plan, want none", n)
	}
	if got := k.str(`SELECT state FROM reminder_schedule WHERE record_id=$1`, withdrawn.ID); got != "cancelled" {
		t.Fatalf("withdrawn plan's notice is %s, want cancelled", got)
	}

	plan := k.OfferPaymentPlan(w.Matter, morgan, 60000, 0, 2, "month", planFirstOn())
	k.tick()
	k.tick()
	plan = k.AuthorizePaymentPlan(k.Attorney, plan.ID)
	k.LawPay.ChargeInstallment(plan.RecurringID, planFirstOn(), false)
	if n := k.CheckPaymentPlans(); n != 1 {
		t.Fatalf("plan check read %d plans", n)
	}
	k.DeliverEvents()
	r := k.Attorney.Do("POST", "/api/v1/payment-plans/"+plan.ID+"/cancel", nil, "Idempotency-Key", "zz-cancel-"+ids.New())
	if r.Code != http.StatusOK {
		t.Fatalf("cancel plan: %d %s", r.Code, r.Body)
	}
	before := len(k.fakes[providerA].Sends())
	k.tick()
	k.tick()
	if n := len(k.fakes[providerA].Sends()) - before; n != 0 {
		t.Fatalf("%d failed-payment texts went for a cancelled plan, want none", n)
	}
	if got := k.str(`SELECT state FROM reminder_schedule WHERE record_id=$1 AND kind='plan_failed'`, plan.ID); got != "cancelled" {
		t.Fatalf("cancelled plan's failed-payment notice is %s, want cancelled", got)
	}
}

// A 409 from the core's portal links (the firm's web address isn't set, or the client
// portal is off) is final: the notice is recorded skipped with the reason instead of
// waiting for a retry that gets the same answer.
func TestPlanNoticePortalLinkConflictIsFinal(t *testing.T) {
	k, w := setup(t)
	morgan := planWorld(k, w)
	k.future.failNext("GET", "/api/v1/portal/links", 0, 5, http.StatusConflict)
	plan := k.OfferPaymentPlan(w.Matter, morgan, 60000, 0, 2, "month", planFirstOn())
	k.tick()
	k.tick()
	if n := len(k.fakes[providerA].Sends()); n != 0 {
		t.Fatalf("%d texts went, want none", n)
	}
	got := k.str(`SELECT state||':'||COALESCE(detail,'') FROM reminder_schedule WHERE record_id=$1`, plan.ID)
	if !strings.HasPrefix(got, "skipped:") || !strings.Contains(got, "portal link") {
		t.Fatalf("plan notice %q, want skipped with the portal link reason", got)
	}
}

// When the core refuses Texting's read of a payment plan (its payments:read was
// declined, say), the payer isn't known: the notice is recorded skipped with the reason,
// and nothing goes to the primary client in the payer's place.
func TestPlanNoticeWithoutPlanReadIsSkipped(t *testing.T) {
	k, w := setup(t)
	k.want(k.consent(coretest.Staff, averyNumber), http.StatusOK)
	k.EnablePaymentPlans()
	k.Admin.Must(http.StatusCreated, "POST", "/api/v1/contact-emails", map[string]any{
		"contact_id": w.Avery, "label": "home", "email": "avery.sample@example.test", "primary": true})
	plan := k.OfferPaymentPlan(w.Matter, w.Avery, 60000, 0, 2, "month", planFirstOn())
	k.future.failNext(http.MethodGet, "/api/v1/payment-plans/"+plan.ID, 0, 5, http.StatusForbidden)
	k.tick()
	k.tick()
	if n := len(k.fakes[providerA].Sends()); n != 0 {
		t.Fatalf("%d texts went with no plan read, want none", n)
	}
	got := k.str(`SELECT state||':'||COALESCE(detail,'') FROM reminder_schedule WHERE record_id=$1`, plan.ID)
	if !strings.HasPrefix(got, "skipped:") || !strings.Contains(got, "payer") {
		t.Fatalf("plan notice %q, want skipped because the payer can't be read", got)
	}
}
