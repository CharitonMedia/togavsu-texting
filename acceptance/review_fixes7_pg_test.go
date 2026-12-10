package acceptance

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/CharitonMedia/togavsu/pkg/modulekit/coretest"
)

// Fifth review of texting records: a lost provider answer as the real core reports it,
// the provider's 7 days of memory for a request, a late answer after a repeat, queued
// texts whose move has to wait, the count of released texts, and the quiet-hours answer
// for a reply that would move.

// sendWith posts a send as staff with a key, returning the stored text's id.
func (k *kit) sendWith(path, key string, body map[string]any) (coretest.Resp, string) {
	k.t.Helper()
	body["send_key"] = key
	r := k.do(coretest.Staff, "POST", path, body)
	return r, k.str(`SELECT id FROM messages WHERE request_key LIKE '%:'||$1`, key)
}

// The fixture provider takes the text and drops the connection, so the real core answers
// Texting with its own 409 conflict ("provider did not answer"). Texting stores that as
// no_answer: the sender is told the text may have gone, its early delivered status is kept
// for it, and a repeat with the same key goes to the same provider, which gives its first
// answer, so the text is sent once and gets its status.
func TestFifthReviewLostAnswerThroughCoreIsNoAnswer(t *testing.T) {
	k, w := setup(t)
	k.want(k.consent(coretest.Staff, averyNumber), http.StatusOK)
	a := k.fakes[providerA]
	a.loseAnswers(1)
	body := map[string]any{"contact_id": w.Avery, "body": "Your hearing moved to Friday."}
	r, msg := k.sendWith("/api/matters/"+w.Matter+"/send", "core-409-key", body)
	if r.Code != http.StatusBadGateway || !strings.Contains(r.Body, "no_answer") || strings.Contains(r.Body, "provider did not answer") {
		t.Fatalf("send whose answer was lost: %d %s", r.Code, r.Body)
	}
	if n := k.Count(`SELECT COUNT(*) FROM core.audit_log WHERE entity='module_contract_call' AND new_value LIKE '%provider=` + providerA + `%result=provider_unreachable%'`); n != 1 {
		t.Fatalf("%d core audit rows for a provider that didn't answer, want 1: the call didn't take the core's 409 path", n)
	}
	if got := k.str(`SELECT status||':'||COALESCE(error_code,'')||':'||COALESCE(provider_message_id,'') FROM messages WHERE id=$1`, msg); got != "failed:no_answer:" {
		t.Fatalf("text %q, want failed:no_answer: with no provider message id", got)
	}
	a.mu.Lock()
	pmid, _ := a.answers[msg]["provider_message_id"].(string)
	a.mu.Unlock()
	k.status(providerA, pmid, "delivered", nil)
	if n := k.count(`SELECT COUNT(*) FROM early_statuses WHERE provider_message_id=$1`, pmid); n != 1 {
		t.Fatalf("%d early statuses kept for the text, want 1", n)
	}

	var res sendAnswer
	k.decode(k.want(k.do(coretest.Staff, "POST", "/api/matters/"+w.Matter+"/send", body), http.StatusOK), &res)
	if res.MessageID != msg || len(a.Sends()) != 1 {
		t.Fatalf("repeat: %+v, %d sends, want the same text sent once", res, len(a.Sends()))
	}
	if got := k.str(`SELECT status||':'||COALESCE(error_code,'')||':'||COALESCE(error_text,'')||':'||provider_message_id FROM messages WHERE id=$1`, msg); got != "delivered:::"+pmid {
		t.Fatalf("text after the repeat %q, want delivered with no error", got)
	}
	if n := k.count(`SELECT COUNT(*) FROM early_statuses`); n != 0 {
		t.Fatalf("%d early statuses left, want them in the text's history", n)
	}
	k.tick()
	if texts := k.records(k.Admin, w.Matter, "Text to Avery Sample "); len(texts) != 1 {
		t.Fatalf("text records %+v, want the text filed once", texts)
	}
}

// A repeat of a text that may have gone goes back to its provider only while the provider
// remembers the request (7 days). After that it isn't sent again: the answer says it may
// have been sent, and a text still sending is marked so and filed as possibly sent.
func TestFifthReviewNoAnswerResendOnlyWithinSevenDays(t *testing.T) {
	k, w := setup(t)
	k.settings(map[string]any{"outbound_file_hours": "6"})
	k.want(k.consent(coretest.Staff, averyNumber), http.StatusOK)
	a := k.fakes[providerA]
	path := "/api/matters/" + w.Matter + "/send"
	a.loseAnswers(3)
	early := map[string]any{"contact_id": w.Avery, "body": "Sent again on day six."}
	late := map[string]any{"contact_id": w.Avery, "body": "Not sent again on day eight."}
	stuck := map[string]any{"contact_id": w.Avery, "body": "Stopped while handed over."}
	_, earlyID := k.sendWith(path, "six-days", early)
	_, lateID := k.sendWith(path, "eight-days", late)
	_, stuckID := k.sendWith(path, "stuck-days", stuck)
	// As a send that stopped while being handed over leaves it.
	if _, err := k.mdb().Exec(`UPDATE messages SET status='sending',error_code=NULL,error_text=NULL WHERE id=$1`, stuckID); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{earlyID, lateID} {
		if got := k.str(`SELECT status||':'||COALESCE(error_code,'') FROM messages WHERE id=$1`, id); got != "failed:no_answer" {
			t.Fatalf("text %s is %q", id, got)
		}
	}
	start := k.clock.Now()
	k.clock.Set(start.Add(6 * 24 * time.Hour))
	var res sendAnswer
	k.decode(k.want(k.do(coretest.Staff, "POST", path, early), http.StatusOK), &res)
	if res.MessageID != earlyID || res.Status != "queued" {
		t.Fatalf("repeat on day six: %+v", res)
	}

	k.clock.Set(start.Add(8 * 24 * time.Hour))
	for _, tc := range []struct {
		body map[string]any
		id   string
	}{{late, lateID}, {stuck, stuckID}} {
		r := k.do(coretest.Staff, "POST", path, tc.body)
		if r.Code != http.StatusUnprocessableEntity || !strings.Contains(r.Body, "send_failed") || !strings.Contains(r.Body, "may have been sent") ||
			!strings.Contains(r.Body, "written more than 7 days ago") {
			t.Fatalf("repeat on day eight: %d %s", r.Code, r.Body)
		}
		// The provider would have given its first answer: no provider id means it wasn't asked.
		if got := k.str(`SELECT status||':'||COALESCE(error_code,'')||':'||COALESCE(provider_message_id,'')||':'||(request_key IS NOT NULL) FROM messages WHERE id=$1`, tc.id); got != "failed:no_answer::true" {
			t.Fatalf("text %s after the day-eight repeat is %q", tc.id, got)
		}
	}
	if !strings.Contains(k.str(`SELECT error_text FROM messages WHERE id=$1`, stuckID), "more than 7 days ago") {
		t.Fatal("the text stopped while handed over has no note that it may have been sent")
	}
	if n := len(a.Sends()); n != 3 {
		t.Fatalf("%d texts reached the provider, want 3 (each once)", n)
	}
	k.tick()
	texts := k.records(k.Admin, w.Matter, "Text to Avery Sample ")
	if len(texts) != 3 {
		t.Fatalf("text records %+v, want all three filed", texts)
	}
	marked := 0
	for _, f := range texts {
		if strings.Contains(k.fileText(k.Admin, f.ID), "Note: this text may have been sent") {
			marked++
		}
	}
	if marked != 2 {
		t.Fatalf("%d records say the text may have been sent, want 2", marked)
	}
}

// A repeat marks a text still waiting on a provider that is no longer linked as possibly
// sent. When that first request's answer then arrives, the text takes it, and the
// no_answer code and its "may have been sent" text go. The record guards allow that and
// still refuse other changes to the text.
func TestFifthReviewLateAnswerClearsNoAnswer(t *testing.T) {
	k, w := setup(t)
	k.settings(map[string]any{"require_consent": false})
	b := k.fakes[providerB]
	k.received(providerB, "b-in-late", averyNumber, "Did you get my papers?")
	old := k.convFor(averyNumber)
	if got := k.str(`SELECT COALESCE(matter_id,'') FROM conversations WHERE id=$1`, old); got != w.Matter {
		t.Fatalf("Avery's conversation is on %q, want the matter", got)
	}
	gate := b.holdNextSend()
	body := map[string]any{"body": "Yes, we have them.", "send_key": "late-key"}
	tok := k.ctx(coretest.Staff, "")
	staff := k.As(coretest.Staff)
	first := make(chan coretest.Resp, 1)
	go func() { first <- k.doTok(staff, tok, "POST", "/api/conversations/"+old+"/send", body) }()
	<-gate.entered
	k.unlinkProvider(providerB)
	r := k.do(coretest.Staff, "POST", "/api/conversations/"+old+"/send", body)
	if r.Code != http.StatusUnprocessableEntity || !strings.Contains(r.Body, "may have been sent") {
		t.Fatalf("repeat while the first try waits: %d %s", r.Code, r.Body)
	}
	msg := k.str(`SELECT id FROM messages WHERE request_key LIKE '%:late-key'`)
	if got := k.str(`SELECT status||':'||COALESCE(error_code,'') FROM messages WHERE id=$1`, msg); got != "failed:no_answer" {
		t.Fatalf("text while the first try waits: %q", got)
	}
	close(gate.release)
	var res sendAnswer
	k.decode(k.want(<-first, http.StatusOK), &res)
	if res.MessageID != msg || res.Status != "queued" {
		t.Fatalf("first try's answer: %+v", res)
	}
	var status, code, text, pmid string
	if err := k.mdb().QueryRow(`SELECT status,COALESCE(error_code,''),COALESCE(error_text,''),COALESCE(provider_message_id,'') FROM messages WHERE id=$1`, msg).
		Scan(&status, &code, &text, &pmid); err != nil {
		t.Fatal(err)
	}
	if status != "queued" || code != "" || text != "" || pmid == "" {
		t.Fatalf("text after the late answer: %q %q %q %q, want queued with no error", status, code, text, pmid)
	}
	k.tick()
	for _, q := range []string{
		`UPDATE messages SET provider_message_id='b-out-other' WHERE id=$1`,
		`UPDATE messages SET body='Changed words' WHERE id=$1`,
		`UPDATE messages SET sent_at=sent_at+interval '1 hour' WHERE id=$1`,
		`UPDATE messages SET sent_by_user_id=NULL WHERE id=$1`,
		`DELETE FROM messages WHERE id=$1`,
	} {
		if _, err := k.mdb().Exec(q, msg); err == nil || !strings.Contains(err.Error(), "texting:") {
			t.Fatalf("%s: %v, want the guard to refuse it", q, err)
		}
	}
	if len(b.Sends()) != 1 || len(k.fakes[providerA].Sends()) != 0 {
		t.Fatalf("sends: B %v, A %v, want the one text through B", b.Sends(), k.fakes[providerA].Sends())
	}
}

// A scheduled text whose move finds the conversation on the firm's other number deleted
// under it (as by the spam sweep at that moment) waits for the next pass instead of
// failing for good, and goes then.
func TestFifthReviewQueuedMoveWaitsOnChangedConversation(t *testing.T) {
	k, w := setup(t)
	k.settings(map[string]any{"require_consent": true})
	a := k.fakes[providerA]
	k.received(providerB, "b-in-sweep", averyNumber, "Send me the order")
	old := k.convFor(averyNumber)
	k.forgetConsent(averyNumber)
	order := k.file(w.Matter, "Signed order.pdf", true)
	var res sendAnswer
	k.decode(k.want(k.do(coretest.Staff, "POST", "/api/conversations/"+old+"/send", map[string]any{"body": "Here is the order.", "file_ids": []string{order}}), http.StatusOK), &res)
	if res.Status != "held" {
		t.Fatalf("reply with no consent: %+v", res)
	}
	k.at("21:30")
	k.want(k.consent(coretest.Staff, averyNumber), http.StatusOK)
	if got := k.str(`SELECT status FROM messages WHERE id=$1`, res.MessageID); got != "scheduled" {
		t.Fatalf("the text is %s, want scheduled", got)
	}
	k.unlinkProvider(providerB)
	swept := 0
	k.future.beforeNext("GET", "/api/v1/files/"+order, func() {
		r, err := k.mdb().Exec(`DELETE FROM conversations WHERE outside_e164=$1 AND id<>$2 AND matter_id IS NULL`, averyNumber, old)
		if err == nil {
			n, _ := r.RowsAffected()
			swept = int(n)
		}
	})
	k.clock.Set(k.clock.Now().Add(12 * time.Hour))
	k.tick()
	if swept != 1 {
		t.Fatalf("the sweep removed %d conversations, want the new empty one", swept)
	}
	if got := k.str(`SELECT status||':'||COALESCE(error_code,'') FROM messages WHERE id=$1`, res.MessageID); got != "scheduled:" {
		t.Fatalf("the text after its move found the conversation gone is %q, want still scheduled", got)
	}
	if len(a.Sends()) != 0 || k.count(`SELECT COUNT(*) FROM conversation_moves`) != 0 {
		t.Fatalf("the waiting text went: A %v", a.Sends())
	}
	k.tick()
	if len(a.Sends()) != 1 || a.Sends()[0].Body != "Here is the order." || len(a.Sends()[0].Media) != 1 {
		t.Fatalf("next pass: A %v", a.Sends())
	}
	if got := k.str(`SELECT status||':'||COALESCE(error_code,'') FROM messages WHERE id=$1`, res.MessageID); got != "cancelled:moved" {
		t.Fatalf("the earlier text is %q", got)
	}
}

// Recording consent counts only the held texts that went out or now wait: one whose move
// is refused (filed_elsewhere) isn't counted.
func TestFifthReviewReleaseCountsOnlyTextsThatGo(t *testing.T) {
	k, w := setup(t)
	k.settings(map[string]any{"require_consent": true})
	a, b := k.fakes[providerA], k.fakes[providerB]
	k.received(providerB, "b-in-count", averyNumber, "Hello on B")
	old := k.convFor(averyNumber)
	other := k.openMatter("Sample v. Placeholder (appeal)", w.County)
	k.party(other, w.Avery, "client")
	k.received(providerA, "a-in-count", averyNumber, "Hello on A")
	aConv := k.otherConv(averyNumber, old)
	k.fileOn(aConv, other, w.Avery)
	k.forgetConsent(averyNumber)
	var refused, goes sendAnswer
	k.decode(k.want(k.do(coretest.Staff, "POST", "/api/conversations/"+old+"/send", map[string]any{"body": "From the first matter."}), http.StatusOK), &refused)
	k.decode(k.want(k.do(coretest.Staff, "POST", "/api/conversations/"+aConv+"/send", map[string]any{"body": "From the appeal."}), http.StatusOK), &goes)
	if refused.Status != "held" || goes.Status != "held" {
		t.Fatalf("held %+v and %+v", refused, goes)
	}
	k.unlinkProvider(providerB)
	var rec struct {
		Released int `json:"released"`
	}
	k.decode(k.want(k.consent(coretest.Staff, averyNumber), http.StatusOK), &rec)
	if rec.Released != 1 {
		t.Fatalf("released %d, want 1", rec.Released)
	}
	if len(a.Sends()) != 1 || a.Sends()[0].Body != "From the appeal." || len(b.Sends()) != 0 {
		t.Fatalf("sends: A %v, B %v", a.Sends(), b.Sends())
	}
	if got := k.str(`SELECT status||':'||COALESCE(error_code,'') FROM messages WHERE id=$1`, refused.MessageID); got != "failed:filed_elsewhere" {
		t.Fatalf("the refused text is %q", got)
	}
}

// A reply in quiet hours that would move to the firm's other number names the
// conversation it was written in, not the one it would move to.
func TestFifthReviewQuietHoursNamesOriginalConversation(t *testing.T) {
	k, _ := setup(t)
	k.settings(map[string]any{"require_consent": false})
	k.received(providerB, "b-in-quiet-id", averyNumber, "Hello")
	old := k.convFor(averyNumber)
	k.unlinkProvider(providerB)
	k.at("21:30")
	r := k.do(coretest.Staff, "POST", "/api/conversations/"+old+"/send", map[string]any{"body": "Late note."})
	if r.Code != http.StatusConflict || !strings.Contains(r.Body, "quiet_hours") {
		t.Fatalf("reply in quiet hours: %d %s", r.Code, r.Body)
	}
	got, _ := r.JSON["conversation_id"].(string)
	if got != old {
		t.Fatalf("quiet hours named conversation %q, want %q", got, old)
	}
	if moved := k.otherConv(averyNumber, old); moved == "" || strings.Contains(r.Body, moved) {
		t.Fatalf("the answer names the other number's conversation %q: %s", moved, r.Body)
	}
}
