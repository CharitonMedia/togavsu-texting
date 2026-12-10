package acceptance

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/CharitonMedia/togavsu/pkg/modulekit/coretest"
)

// Sixth review of texting records: a repeat of a text that may already have gone is never
// cancelled, held or queued (each of which loses its "may have been sent" mark or hands it
// over later with no 7-day check), a try never sets back or fails a text another try's
// answer already gave a provider id, and a held text whose move has to wait is counted and
// sent on the next pass.

const providersPath = "/api/v1/modules/contracts/" + contractProvider + "/providers"

// maybeSentFiledOnce files the texts due and checks that exactly one record holds body, and
// that it says the text may have been sent.
func (k *kit) maybeSentFiledOnce(matter, body string) {
	k.t.Helper()
	k.clock.Set(k.clock.Now().Add(7 * time.Hour))
	k.tick()
	found := 0
	for _, f := range k.records(k.Admin, matter, "Text to Avery Sample ") {
		text := k.fileText(k.Admin, f.ID)
		if !strings.Contains(text, body) {
			continue
		}
		found++
		if !strings.Contains(text, "Note: this text may have been sent") {
			k.t.Fatalf("the record of %q has no note that it may have been sent", body)
		}
	}
	if found != 1 {
		k.t.Fatalf("%d records of %q, want it filed once", found, body)
	}
}

// sendsOf counts the texts with body that reached the provider.
func sendsOf(f *fakeProvider, body string) int {
	n := 0
	for _, s := range f.Sends() {
		if s.Body == body {
			n++
		}
	}
	return n
}

// The provider took a matter text but its answer was lost; the client then texted STOP;
// staff repeats the send with the same key. The repeat is refused as opted_out, and the
// text stays failed:no_answer with no provider id, so it is filed once with the note that
// it may have been sent.
func TestSixthReviewLostAnswerThenStopKeepsText(t *testing.T) {
	k, w := setup(t)
	k.settings(map[string]any{"outbound_file_hours": "6"})
	k.want(k.consent(coretest.Staff, averyNumber), http.StatusOK)
	a := k.fakes[providerA]
	a.loseAnswers(1)
	words := "Your deposition is on Monday."
	body := map[string]any{"contact_id": w.Avery, "body": words}
	r, msg := k.sendWith("/api/matters/"+w.Matter+"/send", "stop-key", body)
	if r.Code != http.StatusBadGateway || !strings.Contains(r.Body, "no_answer") {
		t.Fatalf("send whose answer was lost: %d %s", r.Code, r.Body)
	}
	k.received(providerA, "a-in-stop-6", averyNumber, "STOP")
	if got := k.str(`SELECT state FROM consent WHERE e164=$1`, averyNumber); got != "opted_out" {
		t.Fatalf("consent after STOP is %q", got)
	}
	for i := 0; i < 2; i++ {
		r = k.do(coretest.Staff, "POST", "/api/matters/"+w.Matter+"/send", body)
		if r.Code != http.StatusConflict || !strings.Contains(r.Body, "opted_out") || !strings.Contains(r.Body, "may have been sent already") {
			t.Fatalf("repeat %d after STOP: %d %s", i+1, r.Code, r.Body)
		}
		if got := k.str(`SELECT status||':'||COALESCE(error_code,'')||':'||COALESCE(provider_message_id,'') FROM messages WHERE id=$1`, msg); got != "failed:no_answer:" {
			t.Fatalf("text after repeat %d is %q, want failed:no_answer: with no provider id", i+1, got)
		}
	}
	if n := sendsOf(a, words); n != 1 {
		t.Fatalf("the text reached the provider %d times, want once", n)
	}
	k.maybeSentFiledOnce(w.Matter, words)
}

// The held variant: a reply whose answer was lost, then the client's consent is gone, then
// staff repeats it. Before this fix the repeat held the text, and recording consent later
// handed it over with no 7-day check; with its provider unlinked it would have moved and
// gone through the other provider. Now the repeat is refused as no_consent, nothing is
// held, recording consent releases nothing, and no pass sends or moves it.
func TestSixthReviewLostAnswerNoConsentNeverHeld(t *testing.T) {
	k, w := setup(t)
	k.settings(map[string]any{"require_consent": true, "outbound_file_hours": "6"})
	a, b := k.fakes[providerA], k.fakes[providerB]
	k.received(providerB, "b-in-held-6", averyNumber, "Please text me back")
	old := k.convFor(averyNumber)
	b.loseAnswers(1)
	words := "We filed it today."
	body := map[string]any{"body": words}
	r, msg := k.sendWith("/api/conversations/"+old+"/send", "held-6-key", body)
	if r.Code != http.StatusBadGateway || !strings.Contains(r.Body, "no_answer") {
		t.Fatalf("reply whose answer was lost: %d %s", r.Code, r.Body)
	}
	k.forgetConsent(averyNumber)
	r = k.do(coretest.Staff, "POST", "/api/conversations/"+old+"/send", body)
	if r.Code != http.StatusConflict || !strings.Contains(r.Body, "no_consent") || !strings.Contains(r.Body, "may have been sent already") {
		t.Fatalf("repeat with no consent: %d %s", r.Code, r.Body)
	}
	const state = `SELECT status||':'||COALESCE(error_code,'')||':'||COALESCE(provider_message_id,'')||':'||hold_reason FROM messages WHERE id=$1`
	if got := k.str(state, msg); got != "failed:no_answer::" {
		t.Fatalf("text after the repeat is %q, want failed:no_answer: and not held", got)
	}
	var rec struct {
		Released int `json:"released"`
	}
	k.decode(k.want(k.consent(coretest.Staff, averyNumber), http.StatusOK), &rec)
	if rec.Released != 0 {
		t.Fatalf("recording consent released %d texts, want 0", rec.Released)
	}
	k.unlinkProvider(providerB)
	k.tick()
	k.tick()
	if sendsOf(b, words) != 1 || sendsOf(a, words) != 0 || k.count(`SELECT COUNT(*) FROM conversation_moves`) != 0 {
		t.Fatalf("sends: B %v, A %v; the text went again or moved", b.Sends(), a.Sends())
	}
	if got := k.str(state, msg); got != "failed:no_answer::" {
		t.Fatalf("text after the passes is %q", got)
	}
	k.maybeSentFiledOnce(w.Matter, words)
}

// The quiet-hours variant: an automated text (sms.send.v1) whose answer was lost is
// repeated in quiet hours. Before this fix the repeat queued it for the morning, to be
// handed over later with no 7-day check. Now the repeat is refused with nothing queued;
// the morning pass sends nothing, and a repeat after quiet hours goes back to the same
// provider, which gives its first answer, so the text is sent once.
func TestSixthReviewLostAnswerQuietHoursNotQueued(t *testing.T) {
	k, w := setup(t)
	k.want(k.consent(coretest.Staff, averyNumber), http.StatusOK)
	a := k.fakes[providerA]
	a.loseAnswers(1)
	words := "Your payment is due Friday."
	req := uuid()
	input := map[string]any{"contact_id": w.Avery, "matter_id": w.Matter, "body": words, "kind": "message"}
	if code := errCode(k.smsSend(coretest.Staff, req, input)); code != "unavailable" {
		t.Fatalf("send whose answer was lost: %s", code)
	}
	msg := k.str(`SELECT id FROM messages WHERE request_key=$1`, "contract:"+caller+":"+req)
	const state = `SELECT status||':'||COALESCE(error_code,'')||':'||COALESCE(provider_message_id,'')||':'||hold_reason||':'||(send_at IS NULL) FROM messages WHERE id=$1`
	if got := k.str(state, msg); got != "failed:no_answer:::true" {
		t.Fatalf("text after the lost answer is %q", got)
	}
	k.at("21:30")
	resp := k.smsSend(coretest.Staff, req, input)
	e, _ := resp["error"].(map[string]any)
	text, _ := e["message"].(string)
	if errCode(resp) != "unavailable" || !strings.Contains(text, "quiet hours") || !strings.Contains(text, "may have been sent already") {
		t.Fatalf("repeat in quiet hours: %v", resp)
	}
	if got := k.str(state, msg); got != "failed:no_answer:::true" {
		t.Fatalf("text after the quiet-hours repeat is %q, want it kept and not queued", got)
	}
	k.clock.Set(k.clock.Now().Add(12 * time.Hour))
	k.tick()
	if n := sendsOf(a, words); n != 1 {
		t.Fatalf("the text reached the provider %d times by the morning pass, want once", n)
	}
	if got := k.str(state, msg); got != "failed:no_answer:::true" {
		t.Fatalf("text after the morning pass is %q", got)
	}
	resp = k.smsSend(coretest.Staff, req, input)
	if ok, _ := resp["ok"].(bool); !ok {
		t.Fatalf("repeat after quiet hours: %v", resp)
	}
	if got := k.str(`SELECT status||':'||COALESCE(error_code,'')||':'||(provider_message_id IS NOT NULL) FROM messages WHERE id=$1`, msg); got != "queued::true" {
		t.Fatalf("text after the morning repeat is %q, want queued with the provider's first answer", got)
	}
	if n := sendsOf(a, words); n != 1 {
		t.Fatalf("the text reached the provider %d times, want once", n)
	}
}

// heldFirstTry starts a matter send that waits at provider A, and marks it failed:no_answer
// as a first try whose wait ran out leaves it. It returns the request, the stored text and
// the channel the first try's answer comes on.
func (k *kit) heldFirstTry(w world, key, words string) (map[string]any, string, *sendGate, chan coretest.Resp) {
	k.t.Helper()
	a := k.fakes[providerA]
	gate := a.holdNextSend()
	body := map[string]any{"contact_id": w.Avery, "body": words, "send_key": key}
	tok := k.ctx(coretest.Staff, "")
	staff := k.As(coretest.Staff)
	first := make(chan coretest.Resp, 1)
	go func() { first <- k.doTok(staff, tok, "POST", "/api/matters/"+w.Matter+"/send", body) }()
	<-gate.entered
	msg := k.str(`SELECT id FROM messages WHERE request_key LIKE '%:'||$1`, key)
	if _, err := k.mdb().Exec(`UPDATE messages SET status='failed',error_code='no_answer',error_text='The texting provider didn''t answer. Try again in a minute.' WHERE id=$1`, msg); err != nil {
		k.t.Fatal(err)
	}
	return body, msg, gate, first
}

// landFirst lets the first try finish and reports its provider message id, then the
// carrier's delivered status for it, and makes the provider's next send drop its answer.
func (k *kit) landFirst(gate *sendGate, first chan coretest.Resp, msg string, got *coretest.Resp, pmid *string) {
	a := k.fakes[providerA]
	close(gate.release)
	*got = <-first
	a.mu.Lock()
	*pmid, _ = a.answers[msg]["provider_message_id"].(string)
	a.mu.Unlock()
	k.status(providerA, *pmid, "delivered", nil)
	a.dropSends(1)
}

// A repeat of a no_answer text is with the provider when the first try's answer lands
// (provider id, then delivered), and then the repeat's own answer is lost. The repeat's
// failure doesn't touch the text: it stays delivered with its provider id and no error.
func TestSixthReviewRepeatFailureKeepsLandedAnswer(t *testing.T) {
	k, w := setup(t)
	k.want(k.consent(coretest.Staff, averyNumber), http.StatusOK)
	words := "The judge signed the order."
	body, msg, gate, first := k.heldFirstTry(w, "landed-key", words)
	var got coretest.Resp
	var pmid string
	k.future.beforeNext("POST", providerSendPath, func() { k.landFirst(gate, first, msg, &got, &pmid) })
	var res sendAnswer
	k.decode(k.want(k.do(coretest.Staff, "POST", "/api/matters/"+w.Matter+"/send", body), http.StatusOK), &res)
	if got.Code != http.StatusOK || pmid == "" {
		t.Fatalf("first try: %d %s", got.Code, got.Body)
	}
	if res.MessageID != msg || res.Status != "delivered" {
		t.Fatalf("repeat: %+v, want the text as delivered", res)
	}
	if s := k.str(`SELECT status||':'||COALESCE(error_code,'')||':'||COALESCE(error_text,'')||':'||COALESCE(provider_message_id,'') FROM messages WHERE id=$1`, msg); s != "delivered:::"+pmid {
		t.Fatalf("text after the repeat's lost answer is %q, want delivered with no error", s)
	}
	if n := sendsOf(k.fakes[providerA], words); n != 1 {
		t.Fatalf("the text reached the provider %d times, want once", n)
	}
}

// A repeat of a no_answer text starts, and the first try's answer lands before the repeat
// hands the text over. The repeat doesn't set the text back to sending or hand it over
// again: it answers with the text as delivered.
func TestSixthReviewRepeatAfterLandedAnswerNotHandedOver(t *testing.T) {
	k, w := setup(t)
	k.want(k.consent(coretest.Staff, averyNumber), http.StatusOK)
	words := "Your copy of the lease is ready."
	body, msg, gate, first := k.heldFirstTry(w, "landed-early-key", words)
	var got coretest.Resp
	var pmid string
	k.future.beforeNext("GET", providersPath, func() { k.landFirst(gate, first, msg, &got, &pmid) })
	var res sendAnswer
	k.decode(k.want(k.do(coretest.Staff, "POST", "/api/matters/"+w.Matter+"/send", body), http.StatusOK), &res)
	if got.Code != http.StatusOK || pmid == "" {
		t.Fatalf("first try: %d %s", got.Code, got.Body)
	}
	if res.MessageID != msg || res.Status != "delivered" {
		t.Fatalf("repeat: %+v, want the text as delivered", res)
	}
	if s := k.str(`SELECT status||':'||COALESCE(error_code,'')||':'||COALESCE(provider_message_id,'') FROM messages WHERE id=$1`, msg); s != "delivered::"+pmid {
		t.Fatalf("text after the repeat is %q, want delivered", s)
	}
	a := k.fakes[providerA]
	a.mu.Lock()
	left := a.drop
	a.mu.Unlock()
	if left != 1 || sendsOf(a, words) != 1 {
		t.Fatalf("the repeat handed the text over again (drops left %d, sends %d)", left, sendsOf(a, words))
	}
}

// Recording consent releases a held reply whose provider is no longer linked. Its move
// finds the conversation on the firm's other number deleted under it, so it waits: the
// text is scheduled for now with no hold reason, counted as released, and nothing is sent
// or noted. The next pass moves it and sends it with its file.
func TestSixthReviewReleaseWaitsOnChangedConversation(t *testing.T) {
	k, w := setup(t)
	k.settings(map[string]any{"require_consent": true})
	a := k.fakes[providerA]
	k.received(providerB, "b-in-release-6", averyNumber, "Send me the decree")
	old := k.convFor(averyNumber)
	k.forgetConsent(averyNumber)
	decree := k.file(w.Matter, "Signed decree.pdf", true)
	var res sendAnswer
	k.decode(k.want(k.do(coretest.Staff, "POST", "/api/conversations/"+old+"/send", map[string]any{"body": "Here is the decree.", "file_ids": []string{decree}}), http.StatusOK), &res)
	if res.Status != "held" {
		t.Fatalf("reply with no consent: %+v", res)
	}
	k.unlinkProvider(providerB)
	swept := 0
	k.future.beforeNext("GET", "/api/v1/files/"+decree, func() {
		r, err := k.mdb().Exec(`DELETE FROM conversations WHERE outside_e164=$1 AND id<>$2 AND matter_id IS NULL`, averyNumber, old)
		if err == nil {
			n, _ := r.RowsAffected()
			swept = int(n)
		}
	})
	var rec struct {
		Released int `json:"released"`
	}
	k.decode(k.want(k.consent(coretest.Staff, averyNumber), http.StatusOK), &rec)
	if swept != 1 {
		t.Fatalf("the sweep removed %d conversations, want the new empty one", swept)
	}
	if rec.Released != 1 {
		t.Fatalf("released %d, want the waiting text counted", rec.Released)
	}
	if got := k.str(`SELECT status||':'||COALESCE(error_code,'')||':'||hold_reason||':'||(send_at<=$2) FROM messages WHERE id=$1`, res.MessageID, k.clock.Now()); got != "scheduled:::true" {
		t.Fatalf("the waiting text is %q, want scheduled for now with no hold reason", got)
	}
	if len(a.Sends()) != 0 || k.count(`SELECT COUNT(*) FROM conversation_moves`) != 0 {
		t.Fatalf("the waiting text went: A %v", a.Sends())
	}
	k.tick()
	if len(a.Sends()) != 1 || a.Sends()[0].Body != "Here is the decree." || len(a.Sends()[0].Media) != 1 {
		t.Fatalf("next pass: A %v", a.Sends())
	}
	if got := k.str(`SELECT status||':'||COALESCE(error_code,'') FROM messages WHERE id=$1`, res.MessageID); got != "cancelled:moved" {
		t.Fatalf("the earlier text is %q", got)
	}
}

// A queued text that may already have reached its provider (no_answer, no provider id), as
// the code before this fix left one, is never handed over by the scheduled pass or by
// recording consent: each sets it back to failed:no_answer, so it is filed as possibly sent.
func TestSixthReviewQueuedMaybeSentNeverHandedOver(t *testing.T) {
	k, w := setup(t)
	k.settings(map[string]any{"require_consent": true, "outbound_file_hours": "6"})
	k.want(k.consent(coretest.Staff, averyNumber), http.StatusOK)
	a := k.fakes[providerA]
	a.loseAnswers(2)
	path := "/api/matters/" + w.Matter + "/send"
	_, scheduled := k.sendWith(path, "queued-6-a", map[string]any{"contact_id": w.Avery, "body": "Queued after a lost answer."})
	_, held := k.sendWith(path, "queued-6-b", map[string]any{"contact_id": w.Avery, "body": "Held after a lost answer."})
	if _, err := k.mdb().Exec(`UPDATE messages SET status='scheduled',hold_reason='quiet_hours',send_at=$2 WHERE id=$1`, scheduled, k.clock.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := k.mdb().Exec(`UPDATE messages SET status='held',hold_reason='no_consent' WHERE id=$1`, held); err != nil {
		t.Fatal(err)
	}
	k.tick()
	k.forgetConsent(averyNumber)
	var rec struct {
		Released int `json:"released"`
	}
	k.decode(k.want(k.consent(coretest.Staff, averyNumber), http.StatusOK), &rec)
	if rec.Released != 0 {
		t.Fatalf("released %d, want 0", rec.Released)
	}
	for _, id := range []string{scheduled, held} {
		if got := k.str(`SELECT status||':'||COALESCE(error_code,'')||':'||COALESCE(provider_message_id,'')||':'||hold_reason||':'||(send_at IS NULL) FROM messages WHERE id=$1`, id); got != "failed:no_answer:::true" {
			t.Fatalf("queued text %s is %q, want failed:no_answer", id, got)
		}
	}
	if n := len(a.Sends()); n != 2 {
		t.Fatalf("%d texts reached the provider, want each once", n)
	}
	k.maybeSentFiledOnce(w.Matter, "Queued after a lost answer.")
	k.maybeSentFiledOnce(w.Matter, "Held after a lost answer.")
}
