package acceptance

import (
	"net/http"
	"strings"
	"testing"
)

// Plan notices on the real core's module plan read, and the matcher's use of the core's
// has_hidden_matters flag (core PR 207).

// A plan whose matter is walled after the notice was scheduled: the real core answers
// Texting's own plan read not found, and Texting can't read the matter either, so the
// notice is recorded skipped (can't be read), not cancelled, and no text goes.
func TestPlanNoticeOnWalledMatterIsSkipped(t *testing.T) {
	k, w := setup(t)
	morgan := planWorld(k, w)
	plan := k.OfferPaymentPlan(w.Matter, morgan, 60000, 0, 2, "month", planFirstOn())
	k.future.beforeNext("GET", "/api/v1/payment-plans/"+plan.ID, func() { k.Wall(w.Matter, k.Attorney) })
	k.tick()
	k.tick()
	if n := len(k.fakes[providerA].Sends()); n != 0 {
		t.Fatalf("%d texts went for a plan on a walled matter, want none", n)
	}
	got := k.str(`SELECT state||':'||COALESCE(detail,'') FROM reminder_schedule WHERE record_id=$1`, plan.ID)
	if !strings.HasPrefix(got, "skipped:") || !strings.Contains(got, "can't read the payment plan or its matter") {
		t.Fatalf("plan notice %q, want skipped because the plan and its matter can't be read", got)
	}
}

// A plan read that answers not found while the matter is readable is a plan gone from
// the matter: the notice is recorded cancelled.
func TestPlanNoticeMissingPlanOnReadableMatterIsCancelled(t *testing.T) {
	k, w := setup(t)
	morgan := planWorld(k, w)
	plan := k.OfferPaymentPlan(w.Matter, morgan, 60000, 0, 2, "month", planFirstOn())
	k.future.failNext("GET", "/api/v1/payment-plans/"+plan.ID, 0, 5, http.StatusNotFound)
	k.tick()
	k.tick()
	if n := len(k.fakes[providerA].Sends()); n != 0 {
		t.Fatalf("%d texts went, want none", n)
	}
	if got := k.str(`SELECT state FROM reminder_schedule WHERE record_id=$1`, plan.ID); got != "cancelled" {
		t.Fatalf("plan notice is %s, want cancelled", got)
	}
}

// A 409 from the plan read names something staff must change, so like a portal link's
// 409 it is final: the notice is recorded skipped with the core's message, not retried.
func TestPlanNoticePlanReadConflictIsFinal(t *testing.T) {
	k, w := setup(t)
	morgan := planWorld(k, w)
	plan := k.OfferPaymentPlan(w.Matter, morgan, 60000, 0, 2, "month", planFirstOn())
	k.future.failNext("GET", "/api/v1/payment-plans/"+plan.ID, 0, 5, http.StatusConflict)
	k.tick()
	k.tick()
	if n := len(k.fakes[providerA].Sends()); n != 0 {
		t.Fatalf("%d texts went, want none", n)
	}
	got := k.str(`SELECT state||':'||COALESCE(detail,'') FROM reminder_schedule WHERE record_id=$1`, plan.ID)
	if !strings.HasPrefix(got, "skipped:") || !strings.Contains(got, "The test core refused this request.") {
		t.Fatalf("plan notice %q, want skipped with the core's message", got)
	}
}

// A client with one open matter Texting can read and another matter walled from it texts
// in: the core's lookup says the client has a hidden matter, so the text stays in triage
// under the client instead of being filed on the open matter.
func TestMatcherHiddenMatterStaysInTriage(t *testing.T) {
	k, w := setup(t)
	walled := k.openMatter("Sample v. Placeholder (sealed)", w.County)
	k.party(walled, w.Avery, "client")
	k.Wall(walled, k.Attorney)
	k.received(providerA, "a-in-hidden-matter", averyNumber, "About the other case")
	conv := k.convFor(averyNumber)
	got := k.str(`SELECT state||':'||COALESCE(contact_id,'')||':'||COALESCE(matter_id,'') FROM conversations WHERE id=$1`, conv)
	if got != "triage:"+w.Avery+":" {
		t.Fatalf("conversation %s, want triage under the client with no matter", got)
	}
	if n := k.count(`SELECT COUNT(*) FROM messages m JOIN conversations c ON c.id=m.conversation_id WHERE c.matter_id=$1`, w.Matter); n != 0 {
		t.Fatalf("%d texts filed on the open matter, want none", n)
	}
}
