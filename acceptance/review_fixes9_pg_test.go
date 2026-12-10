package acceptance

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/CharitonMedia/togavsu/pkg/modulekit/coretest"
)

// Seventh review of texting records: a queued text that may already have gone goes back to
// failed:no_answer before an opt-out cancel or a quiet-hours reschedule can touch it, a
// text cancelled after a pass listed it is never handed over, a reminder refused for a
// reason that clears up by itself stays scheduled, and a repeat refused while the first
// try still waits leaves that try's answer to land.

// sendsWith counts the texts holding part that reached the provider.
func sendsWith(f *fakeProvider, part string) int {
	n := 0
	for _, s := range f.Sends() {
		if strings.Contains(s.Body, part) {
			n++
		}
	}
	return n
}

// lostAnswer sends a matter text whose answer is lost, so it is stored failed:no_answer
// with no provider id, and returns its id.
func (k *kit) lostAnswer(w world, key, words string) string {
	k.t.Helper()
	k.fakes[providerA].loseAnswers(1)
	r, msg := k.sendWith("/api/matters/"+w.Matter+"/send", key, map[string]any{"contact_id": w.Avery, "body": words})
	if r.Code != http.StatusBadGateway || !strings.Contains(r.Body, "no_answer") {
		k.t.Fatalf("send whose answer was lost: %d %s", r.Code, r.Body)
	}
	return msg
}

const maybeSentState = `SELECT status||':'||COALESCE(error_code,'')||':'||COALESCE(provider_message_id,'')||':'||hold_reason||':'||(send_at IS NULL) FROM messages WHERE id=$1`

// A scheduled text carrying no_answer (as earlier code could leave one) whose number then
// opts out. The scheduled pass used to cancel it as opted_out, which took away its "may
// have been sent" note. Now it goes back to failed:no_answer and is filed once with the
// note.
func TestSeventhReviewScheduledMaybeSentOptedOutKeepsNote(t *testing.T) {
	k, w := setup(t)
	k.settings(map[string]any{"outbound_file_hours": "6"})
	k.want(k.consent(coretest.Staff, averyNumber), http.StatusOK)
	words := "Your mediation is set for Tuesday."
	msg := k.lostAnswer(w, "sched-stop-7", words)
	k.received(providerA, "a-in-stop-7a", averyNumber, "STOP")
	if got := k.str(`SELECT state FROM consent WHERE e164=$1`, averyNumber); got != "opted_out" {
		t.Fatalf("consent after STOP is %q", got)
	}
	if _, err := k.mdb().Exec(`UPDATE messages SET status='scheduled',hold_reason='quiet_hours',send_at=$2 WHERE id=$1`, msg, k.clock.Now()); err != nil {
		t.Fatal(err)
	}
	k.tick()
	if got := k.str(maybeSentState, msg); got != "failed:no_answer:::true" {
		t.Fatalf("scheduled text after the pass is %q, want failed:no_answer and not cancelled", got)
	}
	if n := sendsOf(k.fakes[providerA], words); n != 1 {
		t.Fatalf("the text reached the provider %d times, want once", n)
	}
	k.maybeSentFiledOnce(w.Matter, words)
}

// A held text carrying no_answer is released by recording consent in quiet hours. The
// release used to schedule it for the morning, to be handed over then with no 7-day check,
// and counted it as released. Now it goes back to failed:no_answer, isn't counted, and is
// filed once with the note.
func TestSeventhReviewHeldMaybeSentQuietHoursNotReleased(t *testing.T) {
	k, w := setup(t)
	k.settings(map[string]any{"require_consent": true, "outbound_file_hours": "6"})
	k.want(k.consent(coretest.Staff, averyNumber), http.StatusOK)
	words := "The appraisal came back today."
	msg := k.lostAnswer(w, "held-quiet-7", words)
	if _, err := k.mdb().Exec(`UPDATE messages SET status='held',hold_reason='no_consent' WHERE id=$1`, msg); err != nil {
		t.Fatal(err)
	}
	k.forgetConsent(averyNumber)
	k.at("21:30")
	var rec struct {
		Released int `json:"released"`
	}
	k.decode(k.want(k.consent(coretest.Staff, averyNumber), http.StatusOK), &rec)
	if rec.Released != 0 {
		t.Fatalf("released %d, want 0", rec.Released)
	}
	if got := k.str(maybeSentState, msg); got != "failed:no_answer:::true" {
		t.Fatalf("held text after the quiet-hours release is %q, want failed:no_answer and not scheduled", got)
	}
	k.clock.Set(k.clock.Now().Add(12 * time.Hour))
	k.tick()
	if n := sendsOf(k.fakes[providerA], words); n != 1 {
		t.Fatalf("the text reached the provider %d times, want once", n)
	}
	k.maybeSentFiledOnce(w.Matter, words)
}

// A court date reminder due in quiet hours waits as a scheduled text. The morning pass
// lists it, and before it hands the text over the reminder moves, which cancels the text
// (the hook runs the update reminders.go makes when a reminder moves). The pass must not
// set the cancelled text back to sending and send the old reminder.
func TestSeventhReviewCancelledReminderTextNotHandedOver(t *testing.T) {
	k, w := setup(t)
	k.want(k.consent(coretest.Staff, averyNumber), http.StatusOK)
	k.settings(map[string]any{"event_reminder_offsets": "2h"})
	loc, _ := time.LoadLocation("America/Chicago")
	n := time.Now().In(loc)
	day := time.Date(n.Year(), n.Month(), n.Day()+3, 0, 0, 0, 0, loc)
	title := "Hearing on the motion to compel"
	k.courtDate(w.Matter, title, "", day.Add(23*time.Hour))
	k.clock.Set(day.Add(21*time.Hour + 30*time.Second))
	k.tick()
	a := k.fakes[providerA]
	if sendsWith(a, title) != 0 {
		t.Fatal("the reminder went out in quiet hours")
	}
	msg := k.str(`SELECT id FROM messages WHERE status='scheduled' AND hold_reason='quiet_hours'`)
	k.clock.Set(day.AddDate(0, 0, 1).Add(8*time.Hour + 30*time.Second))
	cancelled := int64(0)
	k.future.beforeNext("GET", providersPath, func() {
		r, err := k.mdb().Exec(`UPDATE messages SET status='cancelled',error_text='The reminder moved.',updated_at=now() WHERE id=$1 AND status IN ('scheduled','held')`, msg)
		if err == nil {
			cancelled, _ = r.RowsAffected()
		}
	})
	k.tick()
	if cancelled != 1 {
		t.Fatalf("the hook cancelled %d texts, want the listed reminder text", cancelled)
	}
	if got := sendsWith(a, title); got != 0 {
		t.Fatalf("the cancelled reminder reached the provider %d times: %v", got, a.Sends())
	}
	if got := k.str(`SELECT status||':'||COALESCE(provider_message_id,'') FROM messages WHERE id=$1`, msg); got != "cancelled:" {
		t.Fatalf("the cancelled reminder text is %q, want it left cancelled", got)
	}
}

// A reminder's first send loses its answer and the pass stops before it writes the
// reminder's outcome, so the reminder is still scheduled with a text that may have gone.
// The next pass runs in quiet hours, where a repeat of such a text is refused with Retry.
// The reminder used to be recorded as skipped with no text. Now it stays scheduled, and
// the first pass after quiet hours sends it again to the same provider, which gives its
// first answer, so the text goes once and the reminder is recorded as sent with it.
func TestSeventhReviewReminderQuietRetryStaysScheduled(t *testing.T) {
	k, w := setup(t)
	k.want(k.consent(coretest.Staff, averyNumber), http.StatusOK)
	k.settings(map[string]any{"event_reminder_offsets": "2h"})
	loc, _ := time.LoadLocation("America/Chicago")
	n := time.Now().In(loc)
	day := time.Date(n.Year(), n.Month(), n.Day()+3, 0, 0, 0, 0, loc)
	title := "Status conference on custody"
	ev := k.courtDate(w.Matter, title, "", day.Add(21*time.Hour))
	a := k.fakes[providerA]
	a.loseAnswers(1)
	k.clock.Set(day.Add(19*time.Hour + 30*time.Second))
	k.tick()
	rem := k.str(`SELECT id FROM reminder_schedule WHERE record_id=$1`, ev)
	msg := k.str(`SELECT COALESCE(message_id,'') FROM reminder_schedule WHERE id=$1`, rem)
	if msg == "" || sendsWith(a, title) != 1 {
		t.Fatalf("first fire: message %q, sends %v", msg, a.Sends())
	}
	if got := k.str(maybeSentState, msg); got != "failed:no_answer:::true" {
		t.Fatalf("reminder text after the lost answer is %q", got)
	}
	if _, err := k.mdb().Exec(`UPDATE reminder_schedule SET state='scheduled',detail='',message_id=NULL WHERE id=$1`, rem); err != nil {
		t.Fatal(err)
	}
	const remState = `SELECT state||':'||COALESCE(message_id,'') FROM reminder_schedule WHERE id=$1`
	k.clock.Set(day.Add(20*time.Hour + 30*time.Minute))
	k.tick()
	if got := k.str(remState, rem); got != "scheduled:" {
		t.Fatalf("reminder after the quiet-hours pass is %q, want it still scheduled", got)
	}
	if got := k.str(maybeSentState, msg); got != "failed:no_answer:::true" {
		t.Fatalf("reminder text after the quiet-hours pass is %q, want it kept", got)
	}
	k.clock.Set(day.AddDate(0, 0, 1).Add(8*time.Hour + 30*time.Second))
	k.tick()
	if got := k.str(remState, rem); got != "sent:"+msg {
		t.Fatalf("reminder after quiet hours is %q, want sent with its text", got)
	}
	if got := k.str(`SELECT status||':'||COALESCE(error_code,'')||':'||(provider_message_id IS NOT NULL) FROM messages WHERE id=$1`, msg); got != "queued::true" {
		t.Fatalf("reminder text after quiet hours is %q, want queued with the provider's first answer", got)
	}
	if got := sendsWith(a, title); got != 1 {
		t.Fatalf("the reminder reached the provider %d times, want once", got)
	}
}

// The first try of a matter text waits at the provider while the client texts STOP, and a
// repeat with the same key comes in. The repeat is refused as opted_out with the note,
// and the text, still sending, is marked failed:no_answer. When the first try's answer
// lands, the text takes it: queued with the provider id and no error, sent once, and filed
// once with no note that it may have been sent.
func TestSeventhReviewSendingTextTakesLandedAnswerAfterRefusedRepeat(t *testing.T) {
	k, w := setup(t)
	k.settings(map[string]any{"outbound_file_hours": "6"})
	k.want(k.consent(coretest.Staff, averyNumber), http.StatusOK)
	a := k.fakes[providerA]
	gate := a.holdNextSend()
	words := "Your settlement check has cleared."
	key := "sending-stop-7"
	body := map[string]any{"contact_id": w.Avery, "body": words, "send_key": key}
	tok := k.ctx(coretest.Staff, "")
	staff := k.As(coretest.Staff)
	first := make(chan coretest.Resp, 1)
	go func() { first <- k.doTok(staff, tok, "POST", "/api/matters/"+w.Matter+"/send", body) }()
	<-gate.entered
	released := false
	release := func() {
		if !released {
			released = true
			close(gate.release)
		}
	}
	// A failed check still lets the first try finish, so the test never hangs on it.
	t.Cleanup(release)
	msg := k.str(`SELECT id FROM messages WHERE request_key LIKE '%:'||$1`, key)
	if got := k.str(maybeSentState, msg); got != "sending::::true" {
		t.Fatalf("text waiting at the provider is %q", got)
	}
	k.received(providerA, "a-in-stop-7b", averyNumber, "STOP")
	r := k.do(coretest.Staff, "POST", "/api/matters/"+w.Matter+"/send", body)
	if r.Code != http.StatusConflict || !strings.Contains(r.Body, "opted_out") || !strings.Contains(r.Body, "may have been sent already") {
		t.Fatalf("repeat after STOP: %d %s", r.Code, r.Body)
	}
	if got := k.str(maybeSentState, msg); got != "failed:no_answer:::true" {
		t.Fatalf("text after the refused repeat is %q, want failed:no_answer", got)
	}
	release()
	got := <-first
	if got.Code != http.StatusOK {
		t.Fatalf("first try: %d %s", got.Code, got.Body)
	}
	var pmid string
	a.mu.Lock()
	pmid, _ = a.answers[msg]["provider_message_id"].(string)
	a.mu.Unlock()
	if pmid == "" {
		t.Fatal("the provider gave the first try no provider message id")
	}
	if s := k.str(`SELECT status||':'||COALESCE(error_code,'')||':'||COALESCE(error_text,'')||':'||COALESCE(provider_message_id,'') FROM messages WHERE id=$1`, msg); s != "queued:::"+pmid {
		t.Fatalf("text after the first answer landed is %q, want queued with its provider id and no error", s)
	}
	if n := sendsOf(a, words); n != 1 {
		t.Fatalf("the text reached the provider %d times, want once", n)
	}
	k.clock.Set(k.clock.Now().Add(7 * time.Hour))
	k.tick()
	found := 0
	for _, f := range k.records(k.Admin, w.Matter, "Text to Avery Sample ") {
		text := k.fileText(k.Admin, f.ID)
		if !strings.Contains(text, words) {
			continue
		}
		found++
		if strings.Contains(text, "may have been sent") {
			t.Fatal("the record of a text the provider took says it may have been sent")
		}
	}
	if found != 1 {
		t.Fatalf("%d records of the text, want it filed once", found)
	}
}
