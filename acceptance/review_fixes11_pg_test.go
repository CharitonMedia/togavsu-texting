package acceptance

import (
	"net/http"
	"testing"
	"time"

	"github.com/CharitonMedia/togavsu/pkg/modulekit/coretest"
)

// Ninth review of texting records (P3): a reminder whose text can't be sent again is
// recorded at once and keeps its link to that text, a reminder whose text was just
// scheduled by another pass keeps that link too, a scheduled text the provider took
// leaves the queue while texting is off, and a held release and a reminder cancel leave a
// text with a provider id with the status its provider gave.

// reminderTextStopped fires one event reminder whose first try fails, then puts its text
// back to sending and the reminder back to scheduled with no text, as a pass that stopped
// while handing the text over leaves them. It returns the reminder's id and its text's id.
func (k *kit) reminderTextStopped(matter, title string) (string, string) {
	k.t.Helper()
	k.want(k.consent(coretest.Staff, averyNumber), http.StatusOK)
	k.settings(map[string]any{"event_reminder_offsets": "2h"})
	loc, _ := time.LoadLocation("America/Chicago")
	n := time.Now().In(loc)
	day := time.Date(n.Year(), n.Month(), n.Day()+3, 0, 0, 0, 0, loc)
	ev := k.courtDate(matter, title, "", day.Add(15*time.Hour))
	a := k.fakes[providerA]
	a.failSends(1)
	k.clock.Set(day.Add(13*time.Hour + 30*time.Second))
	k.tick()
	rem := k.str(`SELECT id FROM reminder_schedule WHERE record_id=$1`, ev)
	msg := k.str(`SELECT COALESCE(message_id,'') FROM reminder_schedule WHERE id=$1`, rem)
	if msg == "" || sendsWith(a, title) != 0 {
		k.t.Fatalf("first fire: message %q, sends %v", msg, a.Sends())
	}
	if _, err := k.mdb().Exec(`UPDATE messages SET status='sending',error_code=NULL,error_text=NULL WHERE id=$1`, msg); err != nil {
		k.t.Fatal(err)
	}
	if _, err := k.mdb().Exec(`UPDATE reminder_schedule SET state='scheduled',detail='',message_id=NULL WHERE id=$1`, rem); err != nil {
		k.t.Fatal(err)
	}
	return rem, msg
}

const reminderState = `SELECT state||':'||COALESCE(message_id,'') FROM reminder_schedule WHERE id=$1`

// Just before a reminder's repeat hands its text over, the text fails for good (the
// provider refused it as invalid_input). The refusal used to be marked Retry, so the
// reminder waited a pass and was then recorded skipped with no text. Now it is recorded
// skipped on this pass with its text. A pass that stops before writing the outcome leaves
// it scheduled again; the next pass gets 422 send_failed and still keeps the text.
func TestNinthReviewReminderTextFailedForGoodKeepsText(t *testing.T) {
	k, w := setup(t)
	title := "Hearing on the motion to compel"
	rem, msg := k.reminderTextStopped(w.Matter, title)
	failed := int64(0)
	k.future.beforeNext("GET", providersPath, func() {
		res, err := k.mdb().Exec(`UPDATE messages SET status='failed',error_code='invalid_input',error_text='The fixture provider refused: invalid_input',updated_at=now() WHERE id=$1 AND status='sending'`, msg)
		if err == nil {
			failed, _ = res.RowsAffected()
		}
	})
	k.clock.Set(k.clock.Now().Add(5 * time.Minute))
	k.tick()
	if failed != 1 {
		t.Fatalf("the hook failed %d texts, want the reminder text", failed)
	}
	if got := k.str(reminderState, rem); got != "skipped:"+msg {
		t.Fatalf("reminder whose text failed for good is %q, want skipped with its text on this pass", got)
	}
	// The pass stopped before it wrote the outcome; the next one repeats the text.
	if _, err := k.mdb().Exec(`UPDATE reminder_schedule SET state='scheduled',detail='',message_id=NULL WHERE id=$1`, rem); err != nil {
		t.Fatal(err)
	}
	k.clock.Set(k.clock.Now().Add(5 * time.Minute))
	k.tick()
	if got := k.str(reminderState, rem); got != "skipped:"+msg {
		t.Fatalf("reminder answered send_failed is %q, want skipped with its text", got)
	}
	if got := k.str(`SELECT status||':'||COALESCE(error_code,'') FROM messages WHERE id=$1`, msg); got != "failed:invalid_input" {
		t.Fatalf("reminder text is %q, want it left failed", got)
	}
	if n := sendsWith(k.fakes[providerA], title); n != 0 {
		t.Fatalf("the reminder reached the provider %d times, want none", n)
	}
}

// Just before a reminder's repeat hands its text over, another pass schedules the text
// for quiet hours. The text_changed answer isn't Retry, and the reminder used to be
// recorded skipped with no text, so deleting its event couldn't find the text and it went
// anyway. Now the reminder keeps its text, the delete cancels it and nothing is sent.
func TestNinthReviewReminderTextScheduledMeanwhileKeepsText(t *testing.T) {
	k, w := setup(t)
	title := "Settlement conference on the farm lease"
	rem, msg := k.reminderTextStopped(w.Matter, title)
	ev := k.str(`SELECT record_id FROM reminder_schedule WHERE id=$1`, rem)
	sendAt := k.clock.Now().Add(time.Hour)
	moved := int64(0)
	k.future.beforeNext("GET", providersPath, func() {
		res, err := k.mdb().Exec(`UPDATE messages SET status='scheduled',hold_reason='quiet_hours',send_at=$2,updated_at=now() WHERE id=$1 AND status='sending'`, msg, sendAt)
		if err == nil {
			moved, _ = res.RowsAffected()
		}
	})
	k.clock.Set(k.clock.Now().Add(5 * time.Minute))
	k.tick()
	if moved != 1 {
		t.Fatalf("the hook scheduled %d texts, want the reminder text", moved)
	}
	if got := k.str(reminderState, rem); got != "skipped:"+msg {
		t.Fatalf("reminder whose text was scheduled meanwhile is %q, want skipped with its text", got)
	}
	r := k.Admin.Do("DELETE", "/api/v1/calendar-events/"+ev, nil)
	if r.Code != http.StatusNoContent && r.Code != http.StatusOK {
		t.Fatalf("delete event: %d %s", r.Code, r.Body)
	}
	k.tick()
	if got := k.str(`SELECT status FROM messages WHERE id=$1`, msg); got != "cancelled" {
		t.Fatalf("text of the deleted event's reminder is %q, want cancelled", got)
	}
	k.clock.Set(sendAt.Add(time.Minute))
	k.tick()
	if n := sendsWith(k.fakes[providerA], title); n != 0 {
		t.Fatalf("the reminder for the deleted event reached the provider %d times, want none", n)
	}
}

// tookText sends a staff text, applies a delivered status and returns its id and provider
// message id.
func (k *kit) tookText(matter, contact, key, words string) (string, string) {
	k.t.Helper()
	r, msg := k.sendWith("/api/matters/"+matter+"/send", key, map[string]any{"contact_id": contact, "body": words})
	k.want(r, http.StatusOK)
	pmid := k.str(`SELECT COALESCE(provider_message_id,'') FROM messages WHERE id=$1`, msg)
	if pmid == "" {
		k.t.Fatal("the provider gave the text no provider message id")
	}
	k.status(providerA, pmid, "delivered", nil)
	k.tick()
	return msg, pmid
}

const tookState = `SELECT status||':'||COALESCE(error_code,'')||':'||COALESCE(error_text,'')||':'||COALESCE(provider_message_id,'')||':'||hold_reason||':'||(send_at IS NULL) FROM messages WHERE id=$1`

// A scheduled text carrying no_answer that the provider already took, while texting is
// off. The scheduled pass skipped every text before keepQueuedMaybeSent ran, so it stayed
// scheduled. Now it leaves the queue with its provider's status and isn't sent again.
func TestNinthReviewTextingOffScheduledProviderTookLeavesQueue(t *testing.T) {
	k, w := setup(t)
	k.want(k.consent(coretest.Staff, averyNumber), http.StatusOK)
	words := "Your court date moved to the ninth."
	msg, pmid := k.tookText(w.Matter, w.Avery, "took-off-9", words)
	if _, err := k.mdb().Exec(`UPDATE messages SET status='scheduled',hold_reason='quiet_hours',send_at=$2,error_code='no_answer',
		error_text='This text may have been sent: Texting handed it to the provider and no answer came back.' WHERE id=$1`, msg, k.clock.Now()); err != nil {
		t.Fatal(err)
	}
	k.settings(map[string]any{"texting_on": false})
	k.tick()
	if got, want := k.str(tookState, msg), "delivered:::"+pmid+"::true"; got != want {
		t.Fatalf("scheduled text the provider took is %q with texting off, want %q", got, want)
	}
	if n := sendsOf(k.fakes[providerA], words); n != 1 {
		t.Fatalf("the text reached the provider %d times, want once", n)
	}
}

// A held text the provider already took (it has a provider id and a delivered status)
// meets recording consent again. The release leaves it with its provider's status, doesn't
// count it, and doesn't send it again.
func TestNinthReviewHeldTextProviderTookNotReleased(t *testing.T) {
	k, w := setup(t)
	k.want(k.consent(coretest.Staff, averyNumber), http.StatusOK)
	words := "The mediator confirmed Friday at ten."
	msg, pmid := k.tookText(w.Matter, w.Avery, "took-held-9", words)
	if _, err := k.mdb().Exec(`UPDATE messages SET status='held',hold_reason='no_consent' WHERE id=$1`, msg); err != nil {
		t.Fatal(err)
	}
	var rec struct {
		Released int `json:"released"`
	}
	k.decode(k.want(k.consent(coretest.Staff, averyNumber), http.StatusOK), &rec)
	if rec.Released != 0 {
		t.Fatalf("released %d, want 0: the provider already took the text", rec.Released)
	}
	if got, want := k.str(tookState, msg), "delivered:::"+pmid+"::true"; got != want {
		t.Fatalf("held text the provider took is %q after the release, want %q", got, want)
	}
	if n := sendsOf(k.fakes[providerA], words); n != 1 {
		t.Fatalf("the text reached the provider %d times, want once", n)
	}
}

// Two reminder texts the provider took (provider ids and delivered statuses) wait as a
// scheduled and a held text, as earlier code could leave them. Deleting both events runs
// the reminder cancel on each text, and each takes its provider's status instead of being
// cancelled, and isn't sent again.
func TestNinthReviewReminderCancelMeetsProviderTookText(t *testing.T) {
	k, w := setup(t)
	k.want(k.consent(coretest.Staff, averyNumber), http.StatusOK)
	k.settings(map[string]any{"event_reminder_offsets": "2h"})
	loc, _ := time.LoadLocation("America/Chicago")
	n := time.Now().In(loc)
	day := time.Date(n.Year(), n.Month(), n.Day()+3, 0, 0, 0, 0, loc)
	schedTitle := "Deposition of the county assessor"
	heldTitle := "Review hearing on child support"
	schedEv := k.courtDate(w.Matter, schedTitle, "", day.Add(14*time.Hour))
	heldEv := k.courtDate(w.Matter, heldTitle, "", day.Add(14*time.Hour+30*time.Minute))
	a := k.fakes[providerA]
	k.clock.Set(day.Add(12*time.Hour + 31*time.Minute))
	k.tick()
	textOf := func(ev string) (string, string) {
		msg := k.str(`SELECT COALESCE(message_id,'') FROM reminder_schedule WHERE record_id=$1`, ev)
		pmid := k.str(`SELECT COALESCE(provider_message_id,'') FROM messages WHERE id=$1`, msg)
		if msg == "" || pmid == "" {
			t.Fatalf("reminder for %s: message %q, provider id %q", ev, msg, pmid)
		}
		k.status(providerA, pmid, "delivered", nil)
		return msg, pmid
	}
	schedMsg, schedPmid := textOf(schedEv)
	heldMsg, heldPmid := textOf(heldEv)
	k.tick()
	if _, err := k.mdb().Exec(`UPDATE messages SET status='scheduled',hold_reason='quiet_hours',send_at=$2 WHERE id=$1`, schedMsg, day.AddDate(0, 0, 1).Add(8*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, err := k.mdb().Exec(`UPDATE messages SET status='held',hold_reason='no_consent' WHERE id=$1`, heldMsg); err != nil {
		t.Fatal(err)
	}
	for _, ev := range []string{schedEv, heldEv} {
		r := k.Admin.Do("DELETE", "/api/v1/calendar-events/"+ev, nil)
		if r.Code != http.StatusNoContent && r.Code != http.StatusOK {
			t.Fatalf("delete event: %d %s", r.Code, r.Body)
		}
	}
	k.tick()
	if got, want := k.str(tookState, schedMsg), "delivered:::"+schedPmid+"::true"; got != want {
		t.Fatalf("scheduled reminder text the provider took is %q after the cancel, want %q", got, want)
	}
	if got, want := k.str(tookState, heldMsg), "delivered:::"+heldPmid+"::true"; got != want {
		t.Fatalf("held reminder text the provider took is %q after the cancel, want %q", got, want)
	}
	k.clock.Set(day.AddDate(0, 0, 1).Add(9 * time.Hour))
	k.tick()
	if got := sendsWith(a, schedTitle) + sendsWith(a, heldTitle); got != 2 {
		t.Fatalf("the two reminders reached the provider %d times, want once each", got)
	}
}
