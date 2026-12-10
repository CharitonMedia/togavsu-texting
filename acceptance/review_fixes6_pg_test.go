package acceptance

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/CharitonMedia/togavsu/pkg/modulekit/coretest"
)

// Fourth review of texting records: a text moved to the firm's other number after its
// conversation's provider was unlinked (sms.provider.v1 Setup).

const providerSendPath = "/api/v1/modules/contracts/" + contractProvider + "/send"

// otherConv is the conversation with outside other than old.
func (k *kit) otherConv(outside, old string) string {
	k.t.Helper()
	return k.str(`SELECT id FROM conversations WHERE outside_e164=$1 AND id<>$2 ORDER BY created_at LIMIT 1`, outside, old)
}

// fileOn puts a conversation on a matter, as a link made earlier by staff would.
func (k *kit) fileOn(conv, matter, contact string) {
	k.t.Helper()
	if _, err := k.mdb().Exec(`UPDATE conversations SET matter_id=$2,contact_id=$3,state='open',linked_by='staff' WHERE id=$1`, conv, matter, contact); err != nil {
		k.t.Fatal(err)
	}
}

// forgetConsent removes the consent a client's first text recorded, so a staff reply is
// held until someone records it.
func (k *kit) forgetConsent(numbers ...string) {
	k.t.Helper()
	for _, n := range numbers {
		if _, err := k.mdb().Exec(`DELETE FROM consent WHERE e164=$1`, n); err != nil {
			k.t.Fatal(err)
		}
	}
}

func (k *kit) at(clock string) {
	k.t.Helper()
	loc, _ := time.LoadLocation("America/Chicago")
	n := time.Now().In(loc)
	hm, _ := time.Parse("15:04", clock)
	k.clock.Set(time.Date(n.Year(), n.Month(), n.Day(), hm.Hour(), hm.Minute(), 0, 0, loc))
}

// A reply moved to the firm's other number goes into a conversation on the same matter.
// When the client's conversation on that number is on a different matter, the reply is
// refused as filed_elsewhere, though the sender can read that matter, and nothing is
// written: no note, no link, no text. A repeat of a failed send is refused the same way.
func TestFourthReviewMovedReplyNeverLandsOnAnotherMatter(t *testing.T) {
	k, w := setup(t)
	k.settings(map[string]any{"require_consent": false})
	a, b := k.fakes[providerA], k.fakes[providerB]
	k.received(providerB, "b-in-elsewhere", averyNumber, "Hello from the B number")
	old := k.convFor(averyNumber)
	b.failSends(1)
	repeat := map[string]any{"body": "Call me back.", "send_key": "elsewhere-key"}
	if r := k.do(coretest.Staff, "POST", "/api/conversations/"+old+"/send", repeat); r.Code != http.StatusBadGateway {
		t.Fatalf("first try: %d %s", r.Code, r.Body)
	}
	first := k.str(`SELECT id FROM messages WHERE request_key LIKE '%:elsewhere-key'`)

	other := k.openMatter("Sample v. Placeholder (appeal)", w.County)
	k.party(other, w.Avery, "client")
	k.received(providerA, "a-in-elsewhere", averyNumber, "Hello from the A number")
	aConv := k.otherConv(averyNumber, old)
	k.fileOn(aConv, other, w.Avery)
	k.unlinkProvider(providerB)
	outBefore := k.count(`SELECT COUNT(*) FROM messages WHERE direction='out'`)

	r := k.do(coretest.Staff, "POST", "/api/conversations/"+old+"/send", map[string]any{"body": "Your hearing is on Friday."})
	if r.Code != http.StatusConflict || !strings.Contains(r.Body, "filed_elsewhere") || strings.Contains(r.Body, aConv) {
		t.Fatalf("reply with the other number's conversation on another matter: %d %s", r.Code, r.Body)
	}
	r = k.do(coretest.Staff, "POST", "/api/conversations/"+old+"/send", repeat)
	if r.Code != http.StatusConflict || !strings.Contains(r.Body, "filed_elsewhere") || strings.Contains(r.Body, aConv) {
		t.Fatalf("repeat with the other number's conversation on another matter: %d %s", r.Code, r.Body)
	}
	if len(a.Sends()) != 0 || len(b.Sends()) != 0 {
		t.Fatalf("a text went: A %v, B %v", a.Sends(), b.Sends())
	}
	if n := k.count(`SELECT COUNT(*) FROM conversation_moves`); n != 0 {
		t.Fatalf("%d notes, want none", n)
	}
	if n := k.count(`SELECT COUNT(*) FROM messages WHERE direction='out'`); n != outBefore {
		t.Fatalf("%d sent texts, want %d", n, outBefore)
	}
	if got := k.str(`SELECT COALESCE(matter_id,'') FROM conversations WHERE id=$1`, aConv); got != other {
		t.Fatalf("the other number's conversation moved to matter %q", got)
	}
	var status, key, text string
	if err := k.mdb().QueryRow(`SELECT status,COALESCE(request_key,''),COALESCE(error_text,'') FROM messages WHERE id=$1`, first).Scan(&status, &key, &text); err != nil {
		t.Fatal(err)
	}
	if status != "failed" || key == "" || strings.Contains(text, "no longer linked") {
		t.Fatalf("the earlier text: status %q key %q text %q", status, key, text)
	}
}

// A conversation on no matter whose client's conversation on the firm's other number is
// on a matter: a reply moved there would land on that matter, so it is refused too.
func TestFourthReviewMovedReplyFromNoMatterRefused(t *testing.T) {
	k, w := setup(t)
	k.settings(map[string]any{"require_consent": false})
	stranger := "+15555550177"
	k.received(providerB, "b-in-stranger", stranger, "Who is this?")
	old := k.convFor(stranger)
	if got := k.str(`SELECT COALESCE(matter_id,'') FROM conversations WHERE id=$1`, old); got != "" {
		t.Fatalf("the stranger's conversation is on matter %q", got)
	}
	k.received(providerA, "a-in-stranger", stranger, "Hello again")
	aConv := k.otherConv(stranger, old)
	k.fileOn(aConv, w.Matter, w.Avery)
	k.unlinkProvider(providerB)
	r := k.do(coretest.Staff, "POST", "/api/conversations/"+old+"/send", map[string]any{"body": "This is the firm."})
	if r.Code != http.StatusConflict || !strings.Contains(r.Body, "filed_elsewhere") {
		t.Fatalf("reply: %d %s", r.Code, r.Body)
	}
	if len(k.fakes[providerA].Sends()) != 0 || k.count(`SELECT COUNT(*) FROM conversation_moves`) != 0 {
		t.Fatal("a refused reply sent a text or left a note")
	}
}

// A repeat that moves a failed text checks its files against the new conversation first,
// and a file that no longer passes stops the move: nothing sent, no note, the earlier
// text keeps the request. Once the file passes again the repeat moves it with its file.
func TestFourthReviewMoveChecksAttachments(t *testing.T) {
	k, w := setup(t)
	k.settings(map[string]any{"require_consent": false, "attach_only_shared_files": false})
	a, b := k.fakes[providerA], k.fakes[providerB]
	k.received(providerB, "b-in-attach", averyNumber, "Send me the memo")
	old := k.convFor(averyNumber)
	memo := k.file(w.Matter, "Unshared memo.pdf", false)
	b.failSends(1)
	body := map[string]any{"body": "Here is the memo.", "file_ids": []string{memo}, "send_key": "attach-key"}
	if r := k.do(coretest.Staff, "POST", "/api/conversations/"+old+"/send", body); r.Code != http.StatusBadGateway {
		t.Fatalf("first try: %d %s", r.Code, r.Body)
	}
	first := k.str(`SELECT id FROM messages WHERE request_key LIKE '%:attach-key'`)
	k.settings(map[string]any{"attach_only_shared_files": true})
	k.unlinkProvider(providerB)

	r := k.do(coretest.Staff, "POST", "/api/conversations/"+old+"/send", body)
	if r.Code != http.StatusUnprocessableEntity || !strings.Contains(r.Body, "not_shared") {
		t.Fatalf("repeat with a file that no longer passes: %d %s", r.Code, r.Body)
	}
	if len(a.Sends()) != 0 || k.count(`SELECT COUNT(*) FROM conversation_moves`) != 0 {
		t.Fatalf("the refused move sent %v or left a note", a.Sends())
	}
	if got := k.str(`SELECT status||':'||(request_key IS NOT NULL) FROM messages WHERE id=$1`, first); got != "failed:true" {
		t.Fatalf("the earlier text after the refused move: %q, want failed and still holding its request", got)
	}
	if strings.Contains(k.str(`SELECT COALESCE(error_text,'') FROM messages WHERE id=$1`, first), "no longer linked") {
		t.Fatal("the earlier text got the moved note though the move was refused")
	}
	if n := k.count(`SELECT COUNT(*) FROM messages WHERE direction='out'`); n != 1 {
		t.Fatalf("%d sent texts, want only the earlier one", n)
	}

	k.settings(map[string]any{"attach_only_shared_files": false})
	var res sendAnswer
	k.decode(k.want(k.do(coretest.Staff, "POST", "/api/conversations/"+old+"/send", body), http.StatusOK), &res)
	if res.MovedFrom != old || len(a.Sends()) != 1 || len(a.Sends()[0].Media) != 1 {
		t.Fatalf("repeat once the file passes: %+v, A %v", res, a.Sends())
	}
	if n := k.count(`SELECT COUNT(*) FROM media WHERE message_id=$1 AND file_id=$2`, res.MessageID, memo); n != 1 {
		t.Fatalf("the moved text has %d copies of the file, want 1", n)
	}
}

// A text whose first try may have reached the old provider (no answer came back, or it
// stopped while being handed over) is never moved to another provider, which couldn't
// tell it apart from a new text. The repeat answers send_failed, saying it may have been
// sent, and the text is filed as one whose answer was lost.
func TestFourthReviewMaybeSentTextNotMoved(t *testing.T) {
	k, w := setup(t)
	k.settings(map[string]any{"require_consent": false, "outbound_file_hours": "6"})
	a, b := k.fakes[providerA], k.fakes[providerB]
	k.received(providerB, "b-in-maybe", averyNumber, "Hello")
	old := k.convFor(averyNumber)
	b.loseAnswers(1)
	lost := map[string]any{"body": "Did this go?", "send_key": "lost-key"}
	if r := k.do(coretest.Staff, "POST", "/api/conversations/"+old+"/send", lost); r.Code != http.StatusBadGateway {
		t.Fatalf("lost answer: %d %s", r.Code, r.Body)
	}
	lostID := k.str(`SELECT id FROM messages WHERE request_key LIKE '%:lost-key'`)
	if got := k.str(`SELECT status||':'||COALESCE(error_code,'') FROM messages WHERE id=$1`, lostID); got != "failed:no_answer" {
		t.Fatalf("lost answer stored as %q", got)
	}
	b.failSends(1)
	stuck := map[string]any{"body": "Stuck on the way.", "send_key": "stuck-key"}
	if r := k.do(coretest.Staff, "POST", "/api/conversations/"+old+"/send", stuck); r.Code != http.StatusBadGateway {
		t.Fatalf("stuck try: %d %s", r.Code, r.Body)
	}
	stuckID := k.str(`SELECT id FROM messages WHERE request_key LIKE '%:stuck-key'`)
	// As a send that stopped while being handed over leaves it.
	if _, err := k.mdb().Exec(`UPDATE messages SET status='sending',error_code=NULL,error_text=NULL WHERE id=$1`, stuckID); err != nil {
		t.Fatal(err)
	}
	k.unlinkProvider(providerB)

	for i := 0; i < 2; i++ {
		for _, body := range []map[string]any{lost, stuck} {
			r := k.do(coretest.Staff, "POST", "/api/conversations/"+old+"/send", body)
			if r.Code != http.StatusUnprocessableEntity || !strings.Contains(r.Body, "send_failed") || !strings.Contains(r.Body, "may have been sent") {
				t.Fatalf("repeat %d of %v: %d %s", i+1, body["send_key"], r.Code, r.Body)
			}
		}
	}
	if len(a.Sends()) != 0 || k.count(`SELECT COUNT(*) FROM conversation_moves`) != 0 {
		t.Fatalf("a text that may have gone was moved: A %v", a.Sends())
	}
	for _, id := range []string{lostID, stuckID} {
		if got := k.str(`SELECT status||':'||COALESCE(error_code,'')||':'||(request_key IS NOT NULL) FROM messages WHERE id=$1`, id); got != "failed:no_answer:true" {
			t.Fatalf("text %s is %q, want failed:no_answer and still holding its request", id, got)
		}
	}
	if n := k.count(`SELECT COUNT(*) FROM messages WHERE direction='out'`); n != 2 {
		t.Fatalf("%d sent texts, want 2", n)
	}
	k.clock.Set(k.clock.Now().Add(7 * time.Hour))
	k.tick()
	texts := k.records(k.Admin, w.Matter, "Text to Avery Sample ")
	if len(texts) != 2 {
		t.Fatalf("text records %+v, want both filed", texts)
	}
	for _, f := range texts {
		if !strings.Contains(k.fileText(k.Admin, f.ID), "Note: this text may have been sent") {
			t.Fatalf("record %s lacks the lost-answer note", f.Name)
		}
	}
}

// The checks a text has to pass run before anything of the move is written: a reply
// refused for quiet hours, opt-out or a file leaves no note and links no conversation.
func TestFourthReviewRefusedReplyLeavesNoNote(t *testing.T) {
	k, w := setup(t)
	k.settings(map[string]any{"require_consent": false})
	k.received(providerB, "b-in-quiet", averyNumber, "Hello")
	k.received(providerB, "b-in-riley", rileyNumber, "Hi")
	k.received(providerB, "b-in-riley-stop", rileyNumber, "STOP")
	avery, riley := k.convFor(averyNumber), k.convFor(rileyNumber)
	memo := k.file(w.Matter, "Unshared memo.pdf", false)
	k.unlinkProvider(providerB)

	r := k.do(coretest.Staff, "POST", "/api/conversations/"+avery+"/send", map[string]any{"body": "See attached.", "file_ids": []string{memo}})
	if r.Code != http.StatusUnprocessableEntity || !strings.Contains(r.Body, "not_shared") {
		t.Fatalf("reply with an unshared file: %d %s", r.Code, r.Body)
	}
	r = k.do(coretest.Staff, "POST", "/api/conversations/"+riley+"/send", map[string]any{"body": "Please call."})
	if r.Code != http.StatusConflict || !strings.Contains(r.Body, "opted_out") {
		t.Fatalf("reply to a number that opted out: %d %s", r.Code, r.Body)
	}
	k.at("21:30")
	r = k.do(coretest.Staff, "POST", "/api/conversations/"+avery+"/send", map[string]any{"body": "Late note."})
	if r.Code != http.StatusConflict || !strings.Contains(r.Body, "quiet_hours") {
		t.Fatalf("reply in quiet hours: %d %s", r.Code, r.Body)
	}
	if n := k.count(`SELECT COUNT(*) FROM conversation_moves`); n != 0 {
		t.Fatalf("%d notes after refused replies, want none", n)
	}
	if n := k.count(`SELECT COUNT(*) FROM conversations WHERE matter_id IS NOT NULL AND id NOT IN ($1,$2)`, avery, riley); n != 0 {
		t.Fatalf("%d conversations on the other number were linked to the matter", n)
	}
	if n := k.count(`SELECT COUNT(*) FROM messages WHERE sent_by='user'`); n != 0 || len(k.fakes[providerA].Sends()) != 0 {
		t.Fatalf("%d texts stored after refused replies", n)
	}
	// Confirmed, the reply goes, and the note is written with it.
	var res sendAnswer
	k.decode(k.want(k.do(coretest.Staff, "POST", "/api/conversations/"+avery+"/send", map[string]any{"body": "Late note.", "confirm_quiet": "true"}), http.StatusOK), &res)
	if res.MovedFrom != avery || k.count(`SELECT COUNT(*) FROM conversation_moves WHERE conversation_id=$1 AND to_conversation_id=$2`, avery, res.ConversationID) != 1 {
		t.Fatalf("confirmed reply: %+v", res)
	}
}

// A repeat of a failed text runs opt-out, consent and quiet hours before it moves: a
// refusal leaves the earlier text where it was, with no note that it went elsewhere and no
// copy stuck in sending, and once the sender confirms it moves and goes.
func TestFourthReviewRepeatChecksBeforeMove(t *testing.T) {
	k, _ := setup(t)
	k.settings(map[string]any{"require_consent": false})
	a, b := k.fakes[providerA], k.fakes[providerB]
	k.received(providerB, "b-in-repeat-quiet", averyNumber, "Hello")
	k.received(providerB, "b-in-repeat-riley", rileyNumber, "Hi")
	avery, riley := k.convFor(averyNumber), k.convFor(rileyNumber)
	b.failSends(2)
	quiet := map[string]any{"body": "Your papers are ready.", "send_key": "quiet-key"}
	stop := map[string]any{"body": "Please call.", "send_key": "stop-key"}
	k.want(k.do(coretest.Staff, "POST", "/api/conversations/"+avery+"/send", quiet), http.StatusBadGateway)
	k.want(k.do(coretest.Staff, "POST", "/api/conversations/"+riley+"/send", stop), http.StatusBadGateway)
	quietID := k.str(`SELECT id FROM messages WHERE request_key LIKE '%:quiet-key'`)
	stopID := k.str(`SELECT id FROM messages WHERE request_key LIKE '%:stop-key'`)
	k.received(providerB, "b-in-repeat-stop", rileyNumber, "STOP")
	k.unlinkProvider(providerB)

	r := k.do(coretest.Staff, "POST", "/api/conversations/"+riley+"/send", stop)
	if r.Code != http.StatusConflict || !strings.Contains(r.Body, "opted_out") {
		t.Fatalf("repeat after STOP: %d %s", r.Code, r.Body)
	}
	if got := k.str(`SELECT status||':'||COALESCE(error_code,'') FROM messages WHERE id=$1`, stopID); got != "cancelled:opted_out" {
		t.Fatalf("the text to a number that opted out is %q", got)
	}
	k.at("21:30")
	r = k.do(coretest.Staff, "POST", "/api/conversations/"+avery+"/send", quiet)
	if r.Code != http.StatusConflict || !strings.Contains(r.Body, "quiet_hours") {
		t.Fatalf("repeat in quiet hours: %d %s", r.Code, r.Body)
	}
	var status, code, key, text string
	if err := k.mdb().QueryRow(`SELECT status,COALESCE(error_code,''),COALESCE(request_key,''),COALESCE(error_text,'') FROM messages WHERE id=$1`, quietID).Scan(&status, &code, &key, &text); err != nil {
		t.Fatal(err)
	}
	if status != "failed" || code != "unavailable" || key == "" || strings.Contains(text, "no longer linked") {
		t.Fatalf("the earlier text after the quiet-hours answer: %q %q %q %q", status, code, key, text)
	}
	if n := k.count(`SELECT COUNT(*) FROM messages WHERE status='sending'`); n != 0 {
		t.Fatalf("%d texts stuck in sending", n)
	}
	if n := k.count(`SELECT COUNT(*) FROM conversation_moves`) + k.count(`SELECT COUNT(*) FROM messages WHERE sent_by='user'`); n != 2 || len(a.Sends()) != 0 {
		t.Fatalf("refused repeats left notes or texts (%d), A %v", n, a.Sends())
	}

	confirmed := map[string]any{"body": "Your papers are ready.", "send_key": "quiet-key", "confirm_quiet": "true"}
	var res sendAnswer
	k.decode(k.want(k.do(coretest.Staff, "POST", "/api/conversations/"+avery+"/send", confirmed), http.StatusOK), &res)
	if res.MessageID == quietID || res.MovedFrom != avery || len(a.Sends()) != 1 || res.Status != "queued" {
		t.Fatalf("confirmed repeat: %+v, A %v", res, a.Sends())
	}
	if got := k.str(`SELECT COALESCE(error_text,'') FROM messages WHERE id=$1`, quietID); !strings.Contains(got, "no longer linked") || !strings.Contains(got, "moved to the firm's number") {
		t.Fatalf("the earlier text's note: %q", got)
	}
}

// A provider's refusal (unavailable) and a 429 sent nothing and are stored as
// unavailable; no answer, or a 5xx after the call was sent, is no_answer. Only no_answer
// texts are filed as possibly sent.
func TestFourthReviewNoAnswerCodeOnlyWhenMaybeSent(t *testing.T) {
	k, w := setup(t)
	k.settings(map[string]any{"require_consent": false, "outbound_file_hours": "6"})
	a := k.fakes[providerA]
	send := func(body string) string {
		k.do(coretest.Staff, "POST", "/api/matters/"+w.Matter+"/send", map[string]any{"contact_id": w.Avery, "body": body})
		return k.str(`SELECT status||':'||COALESCE(error_code,'')||':'||COALESCE(provider_message_id,'') FROM messages WHERE body=$1`, body)
	}
	a.failSends(1)
	if got := send("Refused by the provider."); got != "failed:unavailable:" {
		t.Fatalf("provider refusal stored as %q", got)
	}
	k.future.failNext("POST", providerSendPath, 0, 1, http.StatusTooManyRequests)
	if got := send("Slowed down."); got != "failed:unavailable:" {
		t.Fatalf("429 stored as %q", got)
	}
	a.loseAnswers(1)
	if got := send("Answer lost."); got != "failed:no_answer:" {
		t.Fatalf("lost answer stored as %q", got)
	}
	k.future.loseNext("POST", providerSendPath, 1, http.StatusServiceUnavailable)
	if got := send("A 503 after it went."); got != "failed:no_answer:" {
		t.Fatalf("5xx after the call stored as %q", got)
	}
	if n := len(a.Sends()); n != 2 {
		t.Fatalf("%d texts reached the provider, want 2", n)
	}
	k.clock.Set(k.clock.Now().Add(7 * time.Hour))
	k.tick()
	if n := k.count(`SELECT COUNT(*) FROM record_files r JOIN messages m ON m.id=r.message_id WHERE m.error_code='no_answer'`); n != 2 {
		t.Fatalf("%d no_answer texts filed, want 2", n)
	}
	if n := k.count(`SELECT COUNT(*) FROM record_files r JOIN messages m ON m.id=r.message_id WHERE m.error_code='unavailable'`); n != 0 {
		t.Fatalf("%d texts that sent nothing were filed as possibly sent", n)
	}
}

// A held or scheduled reply whose conversation's provider is unlinked before it goes goes
// from the firm's other number, as an immediate reply would: from the scheduled pass and
// when consent is recorded. The earlier text is cancelled with a note saying where it
// went. A move refused because the other number's conversation is on another matter
// marks the text failed with that reason and sends nothing.
func TestFourthReviewQueuedReplyMovesWhenItGoes(t *testing.T) {
	k, w := setup(t)
	k.settings(map[string]any{"require_consent": true})
	a, b := k.fakes[providerA], k.fakes[providerB]
	k.received(providerB, "b-in-held", averyNumber, "Hello")
	k.received(providerB, "b-in-held-riley", rileyNumber, "Hi")
	avery, riley := k.convFor(averyNumber), k.convFor(rileyNumber)
	k.forgetConsent(averyNumber, rileyNumber)
	var held, scheduled sendAnswer
	k.decode(k.want(k.do(coretest.Staff, "POST", "/api/conversations/"+avery+"/send", map[string]any{"body": "Held for consent."}), http.StatusOK), &held)
	k.decode(k.want(k.do(coretest.Staff, "POST", "/api/conversations/"+riley+"/send", map[string]any{"body": "Scheduled for morning."}), http.StatusOK), &scheduled)
	if held.Status != "held" || scheduled.Status != "held" {
		t.Fatalf("held %+v, scheduled %+v", held, scheduled)
	}
	// Riley's consent is recorded in quiet hours, so the text waits for morning.
	k.at("21:30")
	k.want(k.consent(coretest.Staff, rileyNumber), http.StatusOK)
	if got := k.str(`SELECT status FROM messages WHERE id=$1`, scheduled.MessageID); got != "scheduled" {
		t.Fatalf("Riley's text is %s, want scheduled", got)
	}
	k.daytime()
	k.unlinkProvider(providerB)

	// Released by recording consent.
	k.want(k.consent(coretest.Staff, averyNumber), http.StatusOK)
	if len(a.Sends()) != 1 || a.Sends()[0].Body != "Held for consent." || a.Sends()[0].To != averyNumber || len(b.Sends()) != 0 {
		t.Fatalf("after consent: A %v, B %v", a.Sends(), b.Sends())
	}
	if got := k.str(`SELECT status||':'||COALESCE(error_code,'') FROM messages WHERE id=$1`, held.MessageID); got != "cancelled:moved" {
		t.Fatalf("the held text is %q", got)
	}
	if !strings.Contains(k.str(`SELECT COALESCE(error_text,'') FROM messages WHERE id=$1`, held.MessageID), "no longer linked") {
		t.Fatal("the held text has no note saying where it went")
	}
	aAvery := k.otherConv(averyNumber, avery)
	if got := k.str(`SELECT COALESCE(matter_id,'') FROM conversations WHERE id=$1`, aAvery); got != w.Matter {
		t.Fatalf("Avery's conversation on the other number is on matter %q", got)
	}
	if k.count(`SELECT COUNT(*) FROM messages WHERE conversation_id=$1 AND body='Held for consent.' AND status='queued'`, aAvery) != 1 ||
		k.count(`SELECT COUNT(*) FROM conversation_moves WHERE conversation_id=$1 AND to_conversation_id=$2`, avery, aAvery) != 1 {
		t.Fatal("the released text didn't go in Avery's conversation on the other number with a note")
	}

	// Sent by the scheduled pass.
	k.clock.Set(k.clock.Now().Add(24 * time.Hour))
	k.tick()
	if len(a.Sends()) != 2 || a.Sends()[1].Body != "Scheduled for morning." || a.Sends()[1].To != rileyNumber || len(b.Sends()) != 0 {
		t.Fatalf("after the scheduled pass: A %v, B %v", a.Sends(), b.Sends())
	}
	if got := k.str(`SELECT status||':'||COALESCE(error_code,'') FROM messages WHERE id=$1`, scheduled.MessageID); got != "cancelled:moved" {
		t.Fatalf("the scheduled text is %q", got)
	}
}

// A scheduled reply whose move is refused (the other number's conversation is on another
// matter) is marked failed with that reason and never goes.
func TestFourthReviewQueuedReplyRefusedOnOtherMatter(t *testing.T) {
	k, w := setup(t)
	k.settings(map[string]any{"require_consent": true})
	a := k.fakes[providerA]
	k.received(providerB, "b-in-sched-elsewhere", averyNumber, "Hello")
	old := k.convFor(averyNumber)
	k.forgetConsent(averyNumber)
	var res sendAnswer
	k.decode(k.want(k.do(coretest.Staff, "POST", "/api/conversations/"+old+"/send", map[string]any{"body": "Morning text."}), http.StatusOK), &res)
	if res.Status != "held" {
		t.Fatalf("reply with no consent: %+v", res)
	}
	k.at("21:30")
	k.want(k.consent(coretest.Staff, averyNumber), http.StatusOK)
	other := k.openMatter("Sample v. Placeholder (appeal)", w.County)
	k.party(other, w.Avery, "client")
	k.received(providerA, "a-in-sched-elsewhere", averyNumber, "Other number")
	k.fileOn(k.otherConv(averyNumber, old), other, w.Avery)
	k.unlinkProvider(providerB)
	k.clock.Set(k.clock.Now().Add(12 * time.Hour))
	k.tick()
	if len(a.Sends()) != 0 || k.count(`SELECT COUNT(*) FROM conversation_moves`) != 0 {
		t.Fatalf("a refused scheduled text went: A %v", a.Sends())
	}
	if got := k.str(`SELECT status||':'||COALESCE(error_code,'') FROM messages WHERE id=$1`, res.MessageID); got != "failed:filed_elsewhere" {
		t.Fatalf("the scheduled text is %q", got)
	}
	k.tick()
	if len(a.Sends()) != 0 {
		t.Fatal("a later pass sent the refused text")
	}
}
