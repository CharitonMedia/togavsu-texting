package acceptance

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/CharitonMedia/togavsu/pkg/modulekit/coretest"
)

// Tests for the third review of the texting records change: locking before pictures
// expire, statuses that come early or twice, one filing per picture, the retry queue, a
// send answer that holds a share link, the database guards, finding an earlier copy by
// its bytes, and a repeated delete answered only to its sender.

// refusedNum is a number with no contact, used for a conversation assigned to a matter
// the core refuses to Texting's own token.
const refusedNum = "+15555550177"

// refusedConv makes a matter the core refuses to Texting's own token (people still reach
// it with their context) and a conversation staff assigned to it. Texting's own token
// can't file anything there.
func (k *kit) refusedConv(w world, msgID string) (string, string) {
	k.t.Helper()
	refused := k.openMatter("Sample v. Placeholder (second)", w.County)
	k.future.hideFromModule(refused)
	k.received(providerA, msgID, refusedNum, "About the second case")
	conv := k.convFor(refusedNum)
	k.want(k.do(coretest.Staff, "POST", "/api/conversations/"+conv+"/assign-matter", map[string]any{"matter_id": refused}), http.StatusOK)
	return refused, conv
}

// pictures lists a matter's record files that aren't text records.
func (k *kit) pictures(who *coretest.User, matter string) []coreFileJSON {
	k.t.Helper()
	out := []coreFileJSON{}
	for _, f := range k.matterFiles(who, matter) {
		if !strings.HasSuffix(f.Name, ".txt") {
			out = append(out, f)
		}
	}
	return out
}

// Finding 1: expireMedia deletes staged pictures on no matter once they are older than
// unmatched_media_days, keeps newer ones, and never touches a picture on a matter, even
// one that waits because the core refuses it to Texting's own token.
func TestFix1ExpireMediaKeepsPicturesOnMatter(t *testing.T) {
	k, w := setup(t)
	f := k.fakes[providerA]
	f.media["exp-old"] = []byte("\xff\xd8\xff synthetic old spam picture")
	f.media["exp-new"] = []byte("\xff\xd8\xff synthetic new spam picture")
	f.media["exp-matter"] = []byte("\xff\xd8\xff synthetic matter picture")
	f.media["exp-refused"] = []byte("\xff\xd8\xff synthetic refused picture")
	k.settings(map[string]any{"unmatched_media_days": "7", "unlinked_text_days": "90"})
	start := k.clock.Now()
	second, conv := k.refusedConv(w, "a-in-exp-refused-0")
	k.received(providerA, "a-in-exp-refused", refusedNum, "A photo for the second case", "exp-refused")
	refused := k.str(`SELECT id FROM messages WHERE provider_message_id='a-in-exp-refused'`)
	if got := k.str(`SELECT state FROM media WHERE message_id=$1`, refused); got != "staged" {
		t.Fatalf("the refused picture is %s, want staged because Texting's own token can't file it", got)
	}
	k.received(providerA, "a-in-exp-matter", averyNumber, "A photo for the case", "exp-matter")
	onMatter := k.str(`SELECT id FROM messages WHERE provider_message_id='a-in-exp-matter'`)
	k.received(providerA, "a-in-exp-old", strangerNum, "Old spam", "exp-old")
	k.clock.Set(start.AddDate(0, 0, 6))
	k.received(providerA, "a-in-exp-new", spamNum, "Newer spam", "exp-new")
	k.clock.Set(start.AddDate(0, 0, 8))
	k.tick()
	if got := k.str(`SELECT md.state||':'||(md.staged IS NULL)::text FROM media md JOIN messages m ON m.id=md.message_id WHERE m.provider_message_id='a-in-exp-old'`); got != "expired:true" {
		t.Fatalf("the 8-day-old picture on no matter is %s, want expired:true", got)
	}
	if got := k.str(`SELECT md.state FROM media md JOIN messages m ON m.id=md.message_id WHERE m.provider_message_id='a-in-exp-new'`); got != "staged" {
		t.Fatalf("the 2-day-old picture on no matter is %s, want staged", got)
	}
	k.clock.Set(start.AddDate(0, 0, 60))
	k.tick()
	if got := k.str(`SELECT state FROM media WHERE message_id=$1`, onMatter); got != "filed" {
		t.Fatalf("the picture on the matter is %s after 60 days, want filed", got)
	}
	if n := len(k.pictures(k.As(coretest.Staff), w.Matter)); n != 1 {
		t.Fatalf("%d pictures on the matter, want 1", n)
	}
	if got := k.str(`SELECT state||':'||(staged IS NOT NULL)::text FROM media WHERE message_id=$1`, refused); got != "staged:true" {
		t.Fatalf("the refused picture is %s after 60 days, want staged:true", got)
	}
	// A staff member opens the conversation, and the picture is filed with their context.
	k.page(coretest.Staff, "/conversations/"+conv)
	if got := k.str(`SELECT state FROM media WHERE message_id=$1`, refused); got != "filed" {
		t.Fatalf("the refused picture is %s after staff opened the conversation, want filed", got)
	}
	if n := len(k.pictures(k.As(coretest.Staff), second)); n != 1 {
		t.Fatalf("%d pictures on the second matter, want 1", n)
	}
}

// Findings 1 and 8: an assign that commits while the picture expiry and the spam sweep
// run keeps the conversation's texts and pictures. The test holds the conversation's row
// as an assign does, links it, and lets a processor pass start; the pass waits for the
// lock, then finds the conversation on a matter and leaves it alone.
func TestFix1AssignRacingSweepAndExpire(t *testing.T) {
	k, w := setup(t)
	k.fakes[providerA].media["race-pic"] = []byte("\xff\xd8\xff synthetic race picture")
	k.settings(map[string]any{"unmatched_media_days": "7", "unlinked_text_days": "30"})
	start := k.clock.Now()
	k.received(providerA, "a-in-race", strangerNum, "Please call me about my case", "race-pic")
	conv := k.convFor(strangerNum)
	msg := k.str(`SELECT id FROM messages WHERE provider_message_id='a-in-race'`)
	k.clock.Set(start.AddDate(0, 0, 40))
	tx, err := k.mdb().Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`SELECT id FROM conversations WHERE id=$1 FOR UPDATE`, conv); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(`UPDATE conversations SET matter_id=$2,contact_id=$3,state='open',linked_by='staff' WHERE id=$1`, conv, w.Matter, w.Avery); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		k.srv.Tick(t.Context())
		close(done)
	}()
	time.Sleep(time.Second)
	select {
	case <-done:
		t.Fatal("the processor pass didn't wait for the assign's lock on the conversation")
	default:
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	<-done
	if k.count(`SELECT COUNT(*) FROM messages WHERE id=$1`, msg) != 1 {
		t.Fatal("the sweep deleted a text whose conversation was assigned at the same moment")
	}
	// The pass that waited may file the picture once it sees the matter; it must never
	// expire it.
	if got := k.str(`SELECT state FROM media WHERE message_id=$1`, msg); got != "staged" && got != "filed" {
		t.Fatalf("the picture is %s, want staged or filed: it expired as the conversation was assigned", got)
	}
	k.page(coretest.Staff, "/conversations/"+conv)
	if got := k.str(`SELECT state FROM media WHERE message_id=$1`, msg); got != "filed" {
		t.Fatalf("the picture is %s after the conversation was opened, want filed", got)
	}
	if n := len(k.records(k.Admin, w.Matter, "Text from Avery Sample ")); n != 1 {
		t.Fatalf("%d text records, want 1", n)
	}
}

// Findings 2 and 8: a message.status that comes before Texting has stored the send answer
// (here the answer was lost and a retry recovers it) is kept, and joins the text's status
// history, with its carrier record, when the answer is stored. The text is filed with it.
func TestFix2StatusBeforeSendAnswer(t *testing.T) {
	k, w := setup(t)
	k.settings(map[string]any{"require_consent": false})
	f := k.fakes[providerA]
	f.loseAnswers(1)
	req := uuid()
	in := map[string]any{"contact_id": w.Avery, "matter_id": w.Matter, "body": "Your hearing moved to Friday", "kind": "link_notice"}
	if code := errCode(k.smsSend(coretest.Staff, req, in)); code != "unavailable" {
		t.Fatalf("lost answer: %s", code)
	}
	f.mu.Lock()
	pmid := fmt.Sprintf("%s-out-%d", f.id, f.next)
	f.mu.Unlock()
	k.status(providerA, pmid, "delivered", map[string]any{"status_at": "2026-12-09T18:00:00Z", "cost": "0.0079", "currency": "USD"})
	if k.count(`SELECT COUNT(*) FROM early_statuses WHERE provider=$1 AND provider_message_id=$2`, providerA, pmid) != 1 {
		t.Fatal("the early status wasn't kept")
	}
	if k.count(`SELECT COUNT(*) FROM inbox WHERE action='message.status' AND state='done'`) != 1 {
		t.Fatal("the early status's delivery isn't worked")
	}
	if res, ok := okResult(k.smsSend(coretest.Staff, req, in)); !ok {
		t.Fatalf("retry after a lost answer: %v", res)
	}
	msg := k.str(`SELECT id FROM messages WHERE provider=$1 AND provider_message_id=$2`, providerA, pmid)
	if got := k.str(`SELECT string_agg(source||':'||status, ',' ORDER BY source) FROM status_events WHERE message_id=$1`, msg); got != "event:delivered,send:queued" {
		t.Fatalf("status history %s, want the send answer and the early delivered status", got)
	}
	if got := k.str(`SELECT status FROM messages WHERE id=$1`, msg); got != "delivered" {
		t.Fatalf("text status %s, want delivered", got)
	}
	if k.count(`SELECT COUNT(*) FROM early_statuses`) != 0 || k.count(`SELECT COUNT(*) FROM carrier_records WHERE message_id=$1`, msg) != 2 {
		t.Fatal("the early status's carrier record didn't join the text")
	}
	k.tick()
	texts := k.records(k.Admin, w.Matter, "Text to Avery Sample ")
	if len(texts) != 1 {
		t.Fatalf("sent records %+v", texts)
	}
	c := k.fileText(k.Admin, texts[0].ID)
	for _, want := range []string{"delivered, status_at 2026-12-09T18:00:00Z", "queued, status_at ", "Cost: 0.0079 USD", "Source: api_response", "Source: webhook"} {
		if !strings.Contains(c, want) {
			t.Fatalf("record lacks %q:\n%s", want, c)
		}
	}
}

// Findings 3 and 8: a message.status delivery that is worked twice (the month's recount
// failed after the status was stored, so the delivery stayed pending and ran again) adds
// one status and one carrier record.
func TestFix3StatusReplayAddsOnce(t *testing.T) {
	k, w := setup(t)
	k.want(k.consent(coretest.Staff, averyNumber), http.StatusOK)
	var res struct {
		MessageID string `json:"message_id"`
	}
	k.decode(k.want(k.do(coretest.Staff, "POST", "/api/matters/"+w.Matter+"/send", map[string]any{"contact_id": w.Avery, "body": "See you at nine."}), http.StatusOK), &res)
	pmid := k.str(`SELECT provider_message_id FROM messages WHERE id=$1`, res.MessageID)
	k.future.failNext("GET", "/api/v1/firm-profile", 0, 1, http.StatusServiceUnavailable)
	k.status(providerA, pmid, "sent", nil)
	if k.count(`SELECT COUNT(*) FROM inbox WHERE action='message.status' AND state='pending'`) != 1 {
		t.Fatal("the failed recount didn't leave the delivery pending to run again")
	}
	k.tick()
	if k.count(`SELECT COUNT(*) FROM inbox WHERE action='message.status' AND state='pending'`) != 0 {
		t.Fatal("the delivery didn't finish on the second run")
	}
	if n := k.count(`SELECT COUNT(*) FROM status_events WHERE message_id=$1 AND source='event'`, res.MessageID); n != 1 {
		t.Fatalf("%d statuses from the one delivery, want 1", n)
	}
	if n := k.count(`SELECT COUNT(*) FROM carrier_records WHERE message_id=$1 AND kind='status'`, res.MessageID); n != 1 {
		t.Fatalf("%d status carrier records from the one delivery, want 1", n)
	}
	// Out of order: a delivered status, then the same delivered event again, then a late
	// sent one. Each distinct event is kept once.
	ev := uuid()
	data := map[string]any{"provider_message_id": pmid, "status": "delivered", "status_at": "2026-12-09T18:00:00Z",
		"carrier_record": webhookRecord(map[string]any{"event_type": "message.finalized", "id": pmid})}
	k.push(providerA, "message.status", ev, data)
	k.push(providerA, "message.status", ev, data)
	k.status(providerA, pmid, "sent", map[string]any{"status_at": "2026-12-09T17:59:00Z"})
	if got := k.str(`SELECT string_agg(status, ',' ORDER BY created_at,id) FROM status_events WHERE message_id=$1 AND source='event'`, res.MessageID); got != "sent,delivered,sent" {
		t.Fatalf("statuses %s, want sent,delivered,sent", got)
	}
}

// Findings 4 and 8: a staged picture is filed once though the assign, the processor and
// several people opening the thread try to file it at the same time.
func TestFix4ConcurrentPictureFiling(t *testing.T) {
	k, w := setup(t)
	k.fakes[providerA].media["conc-pic"] = []byte("\xff\xd8\xff synthetic lease photo")
	k.received(providerA, "a-in-conc", strangerNum, "Photo of the lease", "conc-pic")
	conv := k.convFor(strangerNum)
	msg := k.str(`SELECT id FROM messages WHERE provider_message_id='a-in-conc'`)
	// Linked as an assign does before it files anything.
	if _, err := k.mdb().Exec(`UPDATE conversations SET matter_id=$2,contact_id=$3,state='open',linked_by='staff' WHERE id=$1`, conv, w.Matter, w.Avery); err != nil {
		t.Fatal(err)
	}
	staff := k.As(coretest.Staff)
	tok := k.ctx(coretest.Staff, "")
	codes := make(chan int, 8)
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			codes <- staff.Do(http.MethodGet, at("/conversations/"+conv, tok), nil).Code
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		k.srv.Tick(t.Context())
	}()
	wg.Wait()
	close(codes)
	for c := range codes {
		if c != http.StatusOK {
			t.Fatalf("opening the thread: %d", c)
		}
	}
	k.page(coretest.Staff, "/conversations/"+conv)
	pics := k.pictures(k.Admin, w.Matter)
	if len(pics) != 1 {
		t.Fatalf("%d copies of the picture filed, want 1: %+v", len(pics), pics)
	}
	if got := k.str(`SELECT state||':'||COALESCE(file_id,'') FROM media WHERE message_id=$1`, msg); got != "filed:"+pics[0].ID {
		t.Fatalf("picture %s, want filed as %s", got, pics[0].ID)
	}
	if n := len(k.records(k.Admin, w.Matter, "Text from Avery Sample ")); n != 1 {
		t.Fatalf("%d text records, want 1", n)
	}
}

// Findings 5 and 8: records the core refuses to Texting's own token
// don't hold the front of the frequent retry queue, so another matter's queued record is
// filed on the next event. Every failed try is counted. The once-a-day pass still tries
// the refused ones, and a staff member files them all by opening the conversation.
func TestFix5RetryOrderingWithRefusedRecords(t *testing.T) {
	k, w := setup(t)
	second, conv := k.refusedConv(w, "a-in-refused-0")
	for i := 1; i <= 11; i++ {
		k.clock.Set(k.clock.Now().Add(time.Second))
		k.received(providerA, fmt.Sprintf("a-in-refused-%d", i), refusedNum, fmt.Sprintf("Second case note %d", i))
	}
	if n := k.count(`SELECT COUNT(*) FROM record_files WHERE state='queued' AND last_code='refused' AND attempts>0 AND last_attempt_at IS NOT NULL`); n != 11 {
		t.Fatalf("%d refused records queued with their tries counted, want 11", n)
	}
	before := k.count(`SELECT COALESCE(SUM(attempts),0) FROM record_files WHERE last_code='refused'`)
	k.clock.Set(k.clock.Now().Add(time.Minute))
	k.future.failNext("POST", "/api/v1/files", 0, 1, http.StatusServiceUnavailable)
	k.received(providerA, "a-in-order", averyNumber, "An ordinary note")
	msg := k.str(`SELECT id FROM messages WHERE provider_message_id='a-in-order'`)
	if got := k.str(`SELECT state||':'||attempts FROM record_files WHERE message_id=$1 AND seq=0`, msg); got != "filed:2" {
		t.Fatalf("the ordinary record is %s, want filed on the retry after the event", got)
	}
	if after := k.count(`SELECT COALESCE(SUM(attempts),0) FROM record_files WHERE last_code='refused'`); after != before {
		t.Fatalf("the frequent retry tried the refused records again (%d tries, was %d)", after, before)
	}
	k.clock.Set(k.clock.Now().AddDate(0, 0, 1).Add(time.Minute))
	k.tick()
	if after := k.count(`SELECT COALESCE(SUM(attempts),0) FROM record_files WHERE last_code='refused'`); after <= before {
		t.Fatal("the once-a-day pass didn't try the refused records")
	}
	k.page(coretest.Staff, "/conversations/"+conv)
	if n := k.count(`SELECT COUNT(*) FROM record_files WHERE state='queued'`); n != 0 {
		t.Fatalf("%d records still queued after staff opened the conversation", n)
	}
	if n := len(k.records(k.As(coretest.Staff), second, "Text from ")); n != 12 {
		t.Fatalf("%d text records on the second matter, want 12", n)
	}
}

// Finding 6: a provider that leaves a share link in the send answer's carrier record has
// that record stored as null, and only the fact is logged. The filed record says why.
func TestFix6SendAnswerEchoingLinkStoredAsNull(t *testing.T) {
	k, w := setup(t)
	k.future.enable()
	k.want(k.consent(coretest.Staff, averyNumber), http.StatusOK)
	f := k.fakes[providerA]
	f.mu.Lock()
	f.echo = true
	f.mu.Unlock()
	shared := k.file(w.Matter, "Signed engagement letter.pdf", true)
	var res struct {
		MessageID string `json:"message_id"`
	}
	k.decode(k.want(k.do(coretest.Staff, "POST", "/api/matters/"+w.Matter+"/send", map[string]any{"contact_id": w.Avery, "body": "Your copy", "file_ids": []string{shared}}), http.StatusOK), &res)
	links := k.future.shareLinks()
	if len(links) != 1 || len(f.Sends()) != 1 || len(f.Sends()[0].Media) != 1 {
		t.Fatalf("share links %v, sends %+v", links, f.Sends())
	}
	if n := k.count(`SELECT COUNT(*) FROM carrier_records WHERE message_id=$1`, res.MessageID); n != 0 {
		t.Fatalf("%d carrier records stored from an answer holding a share link, want 0", n)
	}
	if got := k.str(`SELECT carrier_note FROM status_events WHERE message_id=$1 AND source='send'`, res.MessageID); got != "withheld" {
		t.Fatalf("send status note %q, want withheld", got)
	}
	logs := k.logs.String()
	if !strings.Contains(logs, "held a share link Texting sent, so it is stored as null") {
		t.Fatalf("the log doesn't say the carrier record was stored as null:\n%s", logs)
	}
	pmid := k.str(`SELECT provider_message_id FROM messages WHERE id=$1`, res.MessageID)
	k.status(providerA, pmid, "delivered", nil)
	texts := k.records(k.Admin, w.Matter, "Text to Avery Sample ")
	if len(texts) != 1 {
		t.Fatalf("records %+v", texts)
	}
	c := k.fileText(k.Admin, texts[0].ID)
	if !strings.Contains(c, "Carrier record: null (the provider passed one on, but it held a file share link Texting sent with the text, so Texting didn't keep it).") {
		t.Fatalf("record:\n%s", c)
	}
	host := "files.example.test"
	for where, b := range map[string]string{"record": c, "log": k.logs.String()} {
		if strings.Contains(b, host) || strings.Contains(b, links[0]) {
			t.Fatalf("the share link reached the %s", where)
		}
	}
	for _, q := range []string{`SELECT COUNT(*) FROM carrier_records WHERE strpos(record,$1)>0`, `SELECT COUNT(*) FROM record_files WHERE strpos(encode(content,'escape'),$1)>0`} {
		if n := k.count(q, host); n != 0 {
			t.Fatalf("%s: %d rows hold the share link", q, n)
		}
	}
}

// Finding 7: the database refuses to delete or change a text on a matter, whatever runs
// the SQL, while deleting spam on no matter still works.
func TestFix7GuardsRefuseRawChanges(t *testing.T) {
	k, w := setup(t)
	k.fakes[providerA].media["guard-pic"] = []byte("\xff\xd8\xff synthetic guarded picture")
	k.received(providerA, "a-in-guard", averyNumber, "This threat must stay", "guard-pic")
	msg := k.str(`SELECT id FROM messages WHERE provider_message_id='a-in-guard'`)
	conv := k.convFor(averyNumber)
	if got := k.str(`SELECT state FROM record_files WHERE message_id=$1 AND seq=0`, msg); got != "filed" {
		t.Fatalf("record %s, want filed", got)
	}
	other := k.openMatter("Placeholder v. Sample", w.County)
	db := k.mdb()
	for _, c := range []struct {
		q    string
		args []any
	}{
		{`DELETE FROM messages WHERE id=$1`, []any{msg}},
		{`DELETE FROM media WHERE message_id=$1`, []any{msg}},
		{`DELETE FROM carrier_records WHERE message_id=$1`, []any{msg}},
		{`DELETE FROM record_files WHERE message_id=$1`, []any{msg}},
		{`DELETE FROM conversations WHERE id=$1`, []any{conv}},
		{`UPDATE messages SET body='I never sent that' WHERE id=$1`, []any{msg}},
		{`UPDATE conversations SET matter_id=NULL WHERE id=$1`, []any{conv}},
		{`UPDATE carrier_records SET record='{}' WHERE message_id=$1`, []any{msg}},
		{`UPDATE record_files SET content='changed' WHERE message_id=$1`, []any{msg}},
		{`UPDATE media SET state='expired' WHERE message_id=$1`, []any{msg}},
		{`TRUNCATE carrier_records`, nil},
	} {
		if _, err := db.Exec(c.q, c.args...); err == nil || !strings.Contains(err.Error(), "texting: ") {
			t.Fatalf("%s: %v, want the guard to refuse it", c.q, err)
		}
	}
	// A status on a sent text on the matter is guarded too.
	k.want(k.consent(coretest.Staff, averyNumber), http.StatusOK)
	var res struct {
		MessageID string `json:"message_id"`
	}
	k.decode(k.want(k.do(coretest.Staff, "POST", "/api/matters/"+w.Matter+"/send", map[string]any{"contact_id": w.Avery, "body": "Noted."}), http.StatusOK), &res)
	for _, q := range []string{`DELETE FROM status_events WHERE message_id=$1`, `UPDATE status_events SET status='failed' WHERE message_id=$1`} {
		if _, err := db.Exec(q, res.MessageID); err == nil || !strings.Contains(err.Error(), "texting: ") {
			t.Fatalf("%s: %v, want the guard to refuse it", q, err)
		}
	}
	if k.count(`SELECT COUNT(*) FROM messages WHERE id=$1 AND body='This threat must stay'`, msg) != 1 || k.count(`SELECT COUNT(*) FROM media WHERE message_id=$1 AND state='filed'`, msg) != 1 ||
		k.count(`SELECT COUNT(*) FROM conversations WHERE id=$1 AND matter_id=$2`, conv, w.Matter) != 1 || k.count(`SELECT COUNT(*) FROM carrier_records WHERE message_id=$1`, msg) != 1 {
		t.Fatal("a guarded row changed")
	}
	// Moving the conversation and its record files from one matter to another, as a core
	// matter merge does, is allowed: the texts stay on a matter and nothing is deleted.
	for _, q := range []string{`UPDATE conversations SET matter_id=$2 WHERE id=$1`, `UPDATE record_files SET matter_id=$2 WHERE message_id IN (SELECT id FROM messages WHERE conversation_id=$1)`} {
		if _, err := db.Exec(q, conv, other); err != nil {
			t.Fatalf("%s: %v, want it allowed", q, err)
		}
	}
	if k.count(`SELECT COUNT(*) FROM conversations WHERE id=$1 AND matter_id=$2`, conv, other) != 1 || k.count(`SELECT COUNT(*) FROM messages WHERE id=$1`, msg) != 1 {
		t.Fatal("the move to another matter didn't hold")
	}
	if _, err := db.Exec(`UPDATE conversations SET matter_id=NULL WHERE id=$1`, conv); err == nil || !strings.Contains(err.Error(), "texting: ") {
		t.Fatalf("taking the moved conversation off its matter: %v, want the guard to refuse it", err)
	}
	// Spam on no matter still goes, by hand.
	k.fakes[providerA].media["spam-pic"] = []byte("\xff\xd8\xff synthetic spam picture")
	k.received(providerA, "a-in-guard-spam", strangerNum, "WIN A PRIZE", "spam-pic")
	spam := k.convFor(strangerNum)
	k.want(k.do(coretest.Staff, "POST", "/api/conversations/"+spam+"/delete", map[string]any{"confirm": true}), http.StatusOK)
	if k.count(`SELECT COUNT(*) FROM conversations WHERE id=$1`, spam) != 0 {
		t.Fatal("the spam conversation wasn't deleted")
	}
}

// Finding 9: a record file an earlier try filed before its answer was lost is found by
// its bytes even after someone renamed it, so it isn't filed twice.
func TestFix9RenamedCopyFoundByBytes(t *testing.T) {
	k, w := setup(t)
	k.future.loseNext("POST", "/api/v1/files", 1, http.StatusBadGateway)
	// The retries in the same delivery can't list the matter's files, so the record
	// stays queued while someone renames the copy.
	k.future.failNext("GET", "/api/v1/files", 0, 20, http.StatusServiceUnavailable)
	k.received(providerA, "a-in-renamed", averyNumber, "Renamed later")
	k.future.mu.Lock()
	k.future.faults = nil
	k.future.mu.Unlock()
	msg := k.str(`SELECT id FROM messages WHERE provider_message_id='a-in-renamed'`)
	if got := k.str(`SELECT state FROM record_files WHERE message_id=$1 AND seq=0`, msg); got != "queued" {
		t.Fatalf("record %s, want queued after the lost answer", got)
	}
	copies := k.records(k.Admin, w.Matter, "Text from Avery Sample ")
	if len(copies) != 1 {
		t.Fatalf("copies %+v", copies)
	}
	k.want(k.Admin.Do("POST", "/api/v1/files/"+copies[0].ID+"/rename", map[string]any{"name": "Threat from Avery.txt"}), http.StatusOK)
	k.clock.Set(k.clock.Now().Add(2 * time.Minute))
	k.received(providerA, "a-in-renamed-next", rileyNumber, "Unrelated")
	if got := k.str(`SELECT state||':'||COALESCE(file_id,'') FROM record_files WHERE message_id=$1 AND seq=0`, msg); got != "filed:"+copies[0].ID {
		t.Fatalf("record %s, want filed as the renamed copy %s", got, copies[0].ID)
	}
	if n := len(k.records(k.Admin, w.Matter, "Text from Avery Sample ")); n != 0 {
		t.Fatalf("%d new copies filed beside the renamed one, want 0", n)
	}
}

// Finding 14: a repeated delete with a request_key is answered as done only to the person
// who sent it with that key. Anyone else, another key, and an id that never was a
// conversation get not found.
func TestFix14DeleteRepeatAnswersOnlyTheSender(t *testing.T) {
	k, _ := setup(t)
	k.received(providerA, "a-in-del-repeat", strangerNum, "Spam to delete")
	conv := k.convFor(strangerNum)
	body := map[string]any{"confirm": true, "request_key": "del-1"}
	k.want(k.do(coretest.Staff, "POST", "/api/conversations/"+conv+"/delete", body), http.StatusOK)
	if r := k.want(k.do(coretest.Staff, "POST", "/api/conversations/"+conv+"/delete", body), http.StatusOK); !strings.Contains(r.Body, `"deleted":0`) {
		t.Fatalf("repeat: %s", r.Body)
	}
	for _, c := range []struct {
		who, id string
		body    map[string]any
	}{
		{coretest.Admin, conv, body},
		{coretest.Staff, conv, map[string]any{"confirm": true, "request_key": "del-2"}},
		{coretest.Staff, "never-a-conversation", body},
	} {
		if r := k.do(c.who, "POST", "/api/conversations/"+c.id+"/delete", c.body); r.Code != http.StatusNotFound {
			raw, _ := json.Marshal(c.body)
			t.Fatalf("%s delete of %s with %s: %d %s, want 404", c.who, c.id, raw, r.Code, r.Body)
		}
	}
}
