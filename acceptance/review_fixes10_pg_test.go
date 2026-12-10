package acceptance

import (
	"net/http"
	"testing"
	"time"

	"github.com/CharitonMedia/togavsu/pkg/modulekit/coretest"
)

// Eighth review of texting records: a hand-over refused because the text changed is never
// counted as released or sent, a reminder's move or cancel keeps the "may have been sent"
// note of a text that may have gone, and a queued text the provider already took leaves
// the queue with the status its provider gave.

// A text held for consent is cancelled after recording consent lists it and before it is
// handed over (the hook runs on the providers read between the two). Nothing is sent, the
// text stays cancelled, and the release counts 0, not 1.
func TestEighthReviewCancelledHeldTextNotReleased(t *testing.T) {
	k, w := setup(t)
	k.settings(map[string]any{"require_consent": true})
	words := "The deposition moved to Thursday."
	r, msg := k.sendWith("/api/matters/"+w.Matter+"/send", "held-cancel-8", map[string]any{"contact_id": w.Avery, "body": words})
	k.want(r, http.StatusOK)
	if got := k.str(`SELECT status||':'||hold_reason FROM messages WHERE id=$1`, msg); got != "held:no_consent" {
		t.Fatalf("text before consent is %q, want held for consent", got)
	}
	cancelled := int64(0)
	k.future.beforeNext("GET", providersPath, func() {
		res, err := k.mdb().Exec(`UPDATE messages SET status='cancelled',error_text='Cancelled by staff.',updated_at=now() WHERE id=$1 AND status='held'`, msg)
		if err == nil {
			cancelled, _ = res.RowsAffected()
		}
	})
	var rec struct {
		Released int `json:"released"`
	}
	k.decode(k.want(k.consent(coretest.Staff, averyNumber), http.StatusOK), &rec)
	if cancelled != 1 {
		t.Fatalf("the hook cancelled %d texts, want the listed held text", cancelled)
	}
	if rec.Released != 0 {
		t.Fatalf("released %d, want 0: the cancelled text didn't go", rec.Released)
	}
	if got := k.str(`SELECT status||':'||COALESCE(provider_message_id,'') FROM messages WHERE id=$1`, msg); got != "cancelled:" {
		t.Fatalf("the cancelled text is %q, want it left cancelled", got)
	}
	if n := sendsOf(k.fakes[providerA], words); n != 0 {
		t.Fatalf("the cancelled text reached the provider %d times", n)
	}
}

// A reminder's text stopped while being handed over, and the reminder is still scheduled,
// so the next pass repeats it. Just before the repeat hands it over, the first try fails
// as unavailable (the hook). The reminder used to be recorded as sent with a text that
// failed and never went. Now it stays scheduled, and the next pass sends the text once and
// records the reminder as sent with it.
func TestEighthReviewReminderNotSentWhenFirstTryFailsMeanwhile(t *testing.T) {
	k, w := setup(t)
	k.want(k.consent(coretest.Staff, averyNumber), http.StatusOK)
	k.settings(map[string]any{"event_reminder_offsets": "2h"})
	loc, _ := time.LoadLocation("America/Chicago")
	n := time.Now().In(loc)
	day := time.Date(n.Year(), n.Month(), n.Day()+3, 0, 0, 0, 0, loc)
	title := "Pretrial conference on the lease case"
	ev := k.courtDate(w.Matter, title, "", day.Add(15*time.Hour))
	a := k.fakes[providerA]
	a.failSends(1)
	k.clock.Set(day.Add(13*time.Hour + 30*time.Second))
	k.tick()
	rem := k.str(`SELECT id FROM reminder_schedule WHERE record_id=$1`, ev)
	msg := k.str(`SELECT COALESCE(message_id,'') FROM reminder_schedule WHERE id=$1`, rem)
	if msg == "" || sendsWith(a, title) != 0 {
		t.Fatalf("first fire: message %q, sends %v", msg, a.Sends())
	}
	// The pass stopped while the text was being handed over, before it wrote the
	// reminder's outcome.
	if _, err := k.mdb().Exec(`UPDATE messages SET status='sending',error_code=NULL,error_text=NULL WHERE id=$1`, msg); err != nil {
		t.Fatal(err)
	}
	if _, err := k.mdb().Exec(`UPDATE reminder_schedule SET state='scheduled',detail='',message_id=NULL WHERE id=$1`, rem); err != nil {
		t.Fatal(err)
	}
	failed := int64(0)
	k.future.beforeNext("GET", providersPath, func() {
		res, err := k.mdb().Exec(`UPDATE messages SET status='failed',error_code='unavailable',error_text='The provider didn''t take the text.',updated_at=now() WHERE id=$1 AND status='sending'`, msg)
		if err == nil {
			failed, _ = res.RowsAffected()
		}
	})
	const remState = `SELECT state||':'||COALESCE(message_id,'') FROM reminder_schedule WHERE id=$1`
	k.clock.Set(k.clock.Now().Add(5 * time.Minute))
	k.tick()
	if failed != 1 {
		t.Fatalf("the hook failed %d texts, want the reminder text", failed)
	}
	if got := k.str(remState, rem); got != "scheduled:" {
		t.Fatalf("reminder after its text failed before the hand-over is %q, want it still scheduled", got)
	}
	if got := sendsWith(a, title); got != 0 {
		t.Fatalf("the reminder reached the provider %d times, want none yet", got)
	}
	k.clock.Set(k.clock.Now().Add(5 * time.Minute))
	k.tick()
	if got := k.str(remState, rem); got != "sent:"+msg {
		t.Fatalf("reminder on the next pass is %q, want sent with its text", got)
	}
	if got := k.str(`SELECT status||':'||COALESCE(error_code,'')||':'||(provider_message_id IS NOT NULL) FROM messages WHERE id=$1`, msg); got != "queued::true" {
		t.Fatalf("reminder text on the next pass is %q, want queued with a provider id", got)
	}
	if got := sendsWith(a, title); got != 1 {
		t.Fatalf("the reminder reached the provider %d times, want once", got)
	}
}

// Two reminder texts whose answers were lost wait as scheduled texts carrying no_answer
// (as earlier code could leave them). One reminder moves and the other's event is deleted.
// Both used to cancel their text, which took away its "may have been sent" note. Now each
// goes back to failed:no_answer and is filed once with the note.
func TestEighthReviewReminderMoveAndCancelKeepMaybeSentNote(t *testing.T) {
	k, w := setup(t)
	k.want(k.consent(coretest.Staff, averyNumber), http.StatusOK)
	k.settings(map[string]any{"event_reminder_offsets": "2h", "outbound_file_hours": "6"})
	loc, _ := time.LoadLocation("America/Chicago")
	n := time.Now().In(loc)
	day := time.Date(n.Year(), n.Month(), n.Day()+3, 0, 0, 0, 0, loc)
	moveTitle := "Mediation on the property division"
	dropTitle := "Status hearing on visitation"
	moveEv := k.courtDate(w.Matter, moveTitle, "", day.Add(14*time.Hour))
	dropEv := k.courtDate(w.Matter, dropTitle, "", day.Add(14*time.Hour+30*time.Minute))
	a := k.fakes[providerA]
	a.loseAnswers(2)
	k.clock.Set(day.Add(12*time.Hour + 31*time.Minute))
	k.tick()
	msgFor := func(ev string) string {
		return k.str(`SELECT COALESCE(message_id,'') FROM reminder_schedule WHERE record_id=$1`, ev)
	}
	moveMsg, dropMsg := msgFor(moveEv), msgFor(dropEv)
	if moveMsg == "" || dropMsg == "" || sendsWith(a, moveTitle) != 1 || sendsWith(a, dropTitle) != 1 {
		t.Fatalf("first fire: messages %q %q, sends %v", moveMsg, dropMsg, a.Sends())
	}
	for _, m := range []string{moveMsg, dropMsg} {
		if got := k.str(maybeSentState, m); got != "failed:no_answer:::true" {
			t.Fatalf("reminder text after the lost answer is %q", got)
		}
		if _, err := k.mdb().Exec(`UPDATE messages SET status='scheduled',hold_reason='quiet_hours',send_at=$2 WHERE id=$1`, m, day.AddDate(0, 0, 1).Add(8*time.Hour)); err != nil {
			t.Fatal(err)
		}
	}
	moved := day.AddDate(0, 0, 4).Add(14 * time.Hour)
	k.want(k.Admin.Do("PATCH", "/api/v1/calendar-events/"+moveEv, map[string]any{
		"starts_at": moved.UTC().Format(time.RFC3339), "ends_at": moved.Add(time.Hour).UTC().Format(time.RFC3339)}), http.StatusOK)
	r := k.Admin.Do("DELETE", "/api/v1/calendar-events/"+dropEv, nil)
	if r.Code != http.StatusNoContent && r.Code != http.StatusOK {
		t.Fatalf("delete event: %d %s", r.Code, r.Body)
	}
	k.tick()
	if got := k.str(`SELECT state FROM reminder_schedule WHERE record_id=$1`, moveEv); got != "scheduled" {
		t.Fatalf("moved reminder is %q, want scheduled at its new time", got)
	}
	if got := k.str(maybeSentState, moveMsg); got != "failed:no_answer:::true" {
		t.Fatalf("text of the moved reminder is %q, want failed:no_answer and not cancelled", got)
	}
	if got := k.str(maybeSentState, dropMsg); got != "failed:no_answer:::true" {
		t.Fatalf("text of the cancelled reminder is %q, want failed:no_answer and not cancelled", got)
	}
	k.maybeSentFiledOnce(w.Matter, moveTitle)
	k.maybeSentFiledOnce(w.Matter, dropTitle)
	if got := sendsWith(a, moveTitle) + sendsWith(a, dropTitle); got != 2 {
		t.Fatalf("the two reminders reached the provider %d times, want once each", got)
	}
}

// A scheduled text carries no_answer though the provider already took it (it has a
// provider id and a delivered status), and the number then texts STOP. The pass used to
// skip it in both the keep and the opt-out cancel, and deliver refused it, so it stayed
// scheduled and was listed on every pass. Now it leaves the queue with the status its
// provider gave (delivered), its "may have been sent" mark cleared, and isn't sent again.
func TestEighthReviewScheduledTextProviderTookLeavesQueue(t *testing.T) {
	k, w := setup(t)
	k.want(k.consent(coretest.Staff, averyNumber), http.StatusOK)
	a := k.fakes[providerA]
	words := "Your signed lease is ready to pick up."
	r, msg := k.sendWith("/api/matters/"+w.Matter+"/send", "took-sched-8", map[string]any{"contact_id": w.Avery, "body": words})
	k.want(r, http.StatusOK)
	pmid := k.str(`SELECT COALESCE(provider_message_id,'') FROM messages WHERE id=$1`, msg)
	if pmid == "" {
		t.Fatal("the provider gave the text no provider message id")
	}
	k.status(providerA, pmid, "delivered", nil)
	k.tick()
	if _, err := k.mdb().Exec(`UPDATE messages SET status='scheduled',hold_reason='quiet_hours',send_at=$2,error_code='no_answer',
		error_text='This text may have been sent: Texting handed it to the provider and no answer came back.' WHERE id=$1`, msg, k.clock.Now()); err != nil {
		t.Fatal(err)
	}
	k.received(providerA, "a-in-stop-8", averyNumber, "STOP")
	k.tick()
	const state = `SELECT status||':'||COALESCE(error_code,'')||':'||COALESCE(error_text,'')||':'||COALESCE(provider_message_id,'')||':'||hold_reason||':'||(send_at IS NULL) FROM messages WHERE id=$1`
	want := "delivered:::" + pmid + "::true"
	if got := k.str(state, msg); got != want {
		t.Fatalf("scheduled text the provider took is %q after the pass, want %q", got, want)
	}
	stamp := k.str(`SELECT updated_at::text FROM messages WHERE id=$1`, msg)
	k.clock.Set(k.clock.Now().Add(time.Minute))
	k.tick()
	if got := k.str(`SELECT updated_at::text FROM messages WHERE id=$1`, msg); got != stamp {
		t.Fatalf("the text changed again on the next pass (%s, then %s)", stamp, got)
	}
	if n := sendsOf(a, words); n != 1 {
		t.Fatalf("the text reached the provider %d times, want once", n)
	}
}
