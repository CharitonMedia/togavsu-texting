package acceptance

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/CharitonMedia/togavsu/pkg/modulekit/coretest"
)

// Tests for the second review of the texting records change: statuses that come after a
// text is filed, the tighter database guards, a repeated delete of one text, a status
// carrier record holding a share link, and the narrower search for an earlier copy.

// sendFiled sends a text to Avery on the matter, reports it delivered, and returns the
// message id and the provider message id once its record is filed.
func (k *kit) sendFiled(matter, contact, body string) (string, string) {
	k.t.Helper()
	k.want(k.consent(coretest.Staff, averyNumber), http.StatusOK)
	var res struct {
		MessageID string `json:"message_id"`
	}
	k.decode(k.want(k.do(coretest.Staff, "POST", "/api/matters/"+matter+"/send", map[string]any{"contact_id": contact, "body": body}), http.StatusOK), &res)
	pmid := k.str(`SELECT provider_message_id FROM messages WHERE id=$1`, res.MessageID)
	k.status(providerA, pmid, "delivered", nil)
	if got := k.str(`SELECT state FROM record_files WHERE message_id=$1 AND seq=0`, res.MessageID); got != "filed" {
		k.t.Fatalf("text record %s, want filed at delivered", got)
	}
	return res.MessageID, pmid
}

// loose counts the statuses and carrier records of a text that are in no record file.
func (k *kit) loose(msg string) int {
	k.t.Helper()
	return k.count(`SELECT (SELECT COUNT(*) FROM status_events WHERE message_id=$1 AND record_file_id IS NULL)+
		(SELECT COUNT(*) FROM carrier_records WHERE message_id=$1 AND record_file_id IS NULL)`, msg)
}

// P1: the reviewer's probe. A late "sent" after "delivered" is filed as an update record
// with its carrier record, the text's status stays delivered, and later passes add nothing.
func TestSecondReviewLateStatusFiledAsUpdate(t *testing.T) {
	k, w := setup(t)
	msg, pmid := k.sendFiled(w.Matter, w.Avery, "Late status probe.")
	texts := k.records(k.Admin, w.Matter, "Text to Avery Sample ")
	if len(texts) != 1 {
		t.Fatalf("text records %+v", texts)
	}
	k.status(providerA, pmid, "sent", map[string]any{"status_at": "2026-12-09T18:00:00Z"})
	start := k.clock.Now()
	for _, h := range []time.Duration{26, 50} {
		k.clock.Set(start.Add(h * time.Hour))
		k.tick()
	}
	if got := k.str(`SELECT status FROM messages WHERE id=$1`, msg); got != "delivered" {
		t.Fatalf("message status %q after a late sent, want delivered", got)
	}
	if got := k.str(`SELECT string_agg(status, ',' ORDER BY created_at, id) FROM status_events WHERE message_id=$1`, msg); got != "queued,delivered,sent" {
		t.Fatalf("status history %q, want queued,delivered,sent", got)
	}
	if n := k.loose(msg); n != 0 {
		t.Fatalf("%d statuses or carrier records in no record file, want 0", n)
	}
	if n := k.count(`SELECT COUNT(*) FROM record_files WHERE message_id=$1 AND state='filed'`, msg); n != 2 {
		t.Fatalf("%d record files filed, want the text and one update", n)
	}
	updates := k.records(k.Admin, w.Matter, "Text status update ")
	if len(updates) != 1 {
		t.Fatalf("update records %+v", updates)
	}
	up := k.fileText(k.Admin, updates[0].ID)
	for _, want := range []string{"This adds to \"" + texts[0].Name + "\"", "1. sent, status_at 2026-12-09T18:00:00Z", "Carrier record: carrier record 1 below.",
		"Carrier record 1 (with a message.status event)"} {
		if !strings.Contains(up, want) {
			t.Fatalf("update lacks %q:\n%s", want, up)
		}
	}
}

// P1: statuses and carrier records left in no record file on a filed text (as the earlier
// version left them) are filed as an update record by the next processor pass.
func TestSecondReviewStrandedStatusesFiledByPass(t *testing.T) {
	k, w := setup(t)
	msg, _ := k.sendFiled(w.Matter, w.Avery, "Stranded status probe.")
	db := k.mdb()
	ev := uuid()
	if _, err := db.Exec(`INSERT INTO status_events(id,created_at,message_id,source,event_id,status,status_at) VALUES($1,now(),$2,'event','stranded-ev','sent','2026-12-09T17:00:00Z')`, ev, msg); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO carrier_records(id,created_at,message_id,status_event_id,kind,record) VALUES($1,now(),$2,$3,'status',$4)`,
		uuid(), msg, ev, `{"source":"webhook","marker":"stranded-carrier"}`); err != nil {
		t.Fatal(err)
	}
	k.tick()
	if n := k.loose(msg); n != 0 {
		t.Fatalf("%d stranded rows still in no record file after a pass, want 0", n)
	}
	updates := k.records(k.Admin, w.Matter, "Text status update ")
	if len(updates) != 1 {
		t.Fatalf("update records %+v", updates)
	}
	up := k.fileText(k.Admin, updates[0].ID)
	for _, want := range []string{"1. sent, status_at 2026-12-09T17:00:00Z", "stranded-carrier"} {
		if !strings.Contains(up, want) {
			t.Fatalf("update lacks %q:\n%s", want, up)
		}
	}
	if got := k.str(`SELECT status FROM messages WHERE id=$1`, msg); got != "delivered" {
		t.Fatalf("message status %q, want delivered", got)
	}
}

// P1: a late status on a filed text is filed even while the core can't give Texting its
// settings, because the text's filing wait isn't asked again once its record exists.
func TestSecondReviewLateStatusFiledWhileSettingsFail(t *testing.T) {
	k, w := setup(t)
	msg, pmid := k.sendFiled(w.Matter, w.Avery, "Settings probe.")
	k.future.failNext("GET", "/api/v1/modules/texting/settings", 0, 1000, http.StatusServiceUnavailable)
	k.status(providerA, pmid, "sent", nil)
	k.future.mu.Lock()
	k.future.faults = nil
	k.future.mu.Unlock()
	if n := k.loose(msg); n != 0 {
		t.Fatalf("%d statuses or carrier records in no record file while settings failed, want 0", n)
	}
	if n := k.count(`SELECT COUNT(*) FROM record_files WHERE message_id=$1 AND seq>0 AND state='filed'`, msg); n != 1 {
		t.Fatalf("%d update records filed, want 1", n)
	}
	if got := k.str(`SELECT status FROM messages WHERE id=$1`, msg); got != "delivered" {
		t.Fatalf("message status %q, want delivered", got)
	}
}

// P2: the guards refuse a raw change to the facts of a text, its conversation's numbers,
// and a picture's bytes and details once on a matter, and the module's own paths still work.
func TestSecondReviewGuardsFreezeFacts(t *testing.T) {
	k, w := setup(t)
	k.fakes[providerA].media["facts-pic"] = []byte("\xff\xd8\xff synthetic picture of a threat")
	k.received(providerA, "a-in-facts", averyNumber, "Facts must stay", "facts-pic")
	in := k.str(`SELECT id FROM messages WHERE provider_message_id='a-in-facts'`)
	conv := k.convFor(averyNumber)
	out, _ := k.sendFiled(w.Matter, w.Avery, "Sent facts must stay.")
	db := k.mdb()
	if _, err := db.Exec(`INSERT INTO numbers(id,created_at,updated_at,provider,provider_number_id,e164) VALUES('guard-num',now(),now(),$1,'guard-num-id','+15555550199')`, providerA); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		q  string
		id string
	}{
		{`UPDATE messages SET direction='out' WHERE id=$1`, in},
		{`UPDATE messages SET provider='other' WHERE id=$1`, in},
		{`UPDATE messages SET created_at=created_at - interval '1 day' WHERE id=$1`, in},
		{`UPDATE messages SET received_at='2020-01-01T00:00:00Z' WHERE id=$1`, in},
		{`UPDATE messages SET sent_by='system' WHERE id=$1`, in},
		{`UPDATE messages SET sent_by_user_id=NULL WHERE id=$1`, out},
		{`UPDATE messages SET sent_by_module='forged' WHERE id=$1`, out},
		{`UPDATE messages SET provider_message_id='forged' WHERE id=$1`, out},
		{`UPDATE messages SET provider_message_id=NULL WHERE id=$1`, out},
		{`UPDATE messages SET sent_at=sent_at + interval '1 hour' WHERE id=$1`, out},
		{`UPDATE messages SET sent_at=NULL WHERE id=$1`, out},
		{`UPDATE conversations SET outside_e164='+15555550198' WHERE id=$1`, conv},
		{`UPDATE conversations SET number_id='guard-num' WHERE id=$1`, conv},
		{`UPDATE media SET staged='swapped' WHERE message_id=$1`, in},
		{`UPDATE media SET content_type='text/html' WHERE message_id=$1`, in},
		{`UPDATE media SET file_name='other.jpg' WHERE message_id=$1`, in},
		{`UPDATE media SET size_bytes=1 WHERE message_id=$1`, in},
		{`UPDATE media SET message_id=(SELECT id FROM messages WHERE id<>$1 LIMIT 1) WHERE message_id=$1`, in},
	} {
		if _, err := db.Exec(c.q, c.id); err == nil || !strings.Contains(err.Error(), "texting: ") {
			t.Fatalf("%s: %v, want the guard to refuse it", c.q, err)
		}
	}
	if k.count(`SELECT COUNT(*) FROM messages WHERE id=$1 AND direction='in' AND sent_by='contact' AND provider=$2`, in, providerA) != 1 ||
		k.count(`SELECT COUNT(*) FROM messages WHERE id=$1 AND sent_at IS NOT NULL AND provider_message_id IS NOT NULL AND sent_by_user_id IS NOT NULL`, out) != 1 ||
		k.count(`SELECT COUNT(*) FROM conversations WHERE id=$1 AND outside_e164=$2`, conv, averyNumber) != 1 {
		t.Fatal("a guarded fact changed")
	}

	// A picture still staged on a linked conversation, because the core is refusing files:
	// its bytes can't be swapped or dropped, and the module's own filing still goes.
	k.future.failNext("POST", "/api/v1/files", 0, 1000, http.StatusServiceUnavailable)
	k.fakes[providerA].media["staged-pic"] = []byte("\xff\xd8\xff synthetic staged picture")
	k.received(providerA, "a-in-staged", averyNumber, "Picture waits", "staged-pic")
	staged := k.str(`SELECT id FROM messages WHERE provider_message_id='a-in-staged'`)
	if got := k.str(`SELECT state FROM media WHERE message_id=$1`, staged); got != "staged" {
		t.Fatalf("picture %s, want staged while the core refuses files", got)
	}
	for _, q := range []string{
		`UPDATE media SET staged='swapped' WHERE message_id=$1`,
		`UPDATE media SET staged=NULL WHERE message_id=$1`,
		`UPDATE media SET staged=NULL,state='filed' WHERE message_id=$1`,
		`UPDATE media SET content_type='text/html' WHERE message_id=$1`,
	} {
		if _, err := db.Exec(q, staged); err == nil || !strings.Contains(err.Error(), "texting: ") {
			t.Fatalf("%s: %v, want the guard to refuse it", q, err)
		}
	}
	k.future.mu.Lock()
	k.future.faults = nil
	k.future.mu.Unlock()
	k.page(coretest.Staff, "/conversations/"+conv)
	if got := k.str(`SELECT state||':'||(staged IS NULL)::text||':'||(file_id IS NOT NULL)::text FROM media WHERE message_id=$1`, staged); got != "filed:true:true" {
		t.Fatalf("picture %s, want filed by the module once the core takes files", got)
	}
	if got := k.str(`SELECT state FROM record_files WHERE message_id=$1 AND seq=0`, staged); got != "filed" {
		t.Fatalf("text record %s, want filed", got)
	}

	// On a conversation with no matter, the numbers and the facts can still be changed by
	// hand (nothing there is a record yet), and spam still goes.
	k.received(providerA, "a-in-facts-spam", strangerNum, "WIN A PRIZE")
	spam := k.convFor(strangerNum)
	spamMsg := k.str(`SELECT id FROM messages WHERE provider_message_id='a-in-facts-spam'`)
	if _, err := db.Exec(`UPDATE messages SET received_at='2020-01-01T00:00:00Z' WHERE id=$1`, spamMsg); err != nil {
		t.Fatalf("changing a text on no matter: %v, want it allowed", err)
	}
	k.want(k.do(coretest.Staff, "POST", "/api/conversations/"+spam+"/delete", map[string]any{"confirm": true}), http.StatusOK)
}

// P3: a repeated delete of one text is answered as done only to the person who sent it,
// with the same request_key and text id. Anything else gets not found.
func TestSecondReviewTextDeleteRepeat(t *testing.T) {
	k, _ := setup(t)
	k.received(providerA, "a-in-del-one", strangerNum, "Spam one")
	k.received(providerA, "a-in-del-two", strangerNum, "Spam two")
	conv := k.convFor(strangerNum)
	one := k.str(`SELECT id FROM messages WHERE provider_message_id='a-in-del-one'`)
	body := map[string]any{"confirm": true, "message_id": one, "request_key": "del-text-1"}
	k.want(k.do(coretest.Staff, "POST", "/api/conversations/"+conv+"/delete", body), http.StatusOK)
	if r := k.want(k.do(coretest.Staff, "POST", "/api/conversations/"+conv+"/delete", body), http.StatusOK); !strings.Contains(r.Body, `"deleted":0`) {
		t.Fatalf("repeat: %s", r.Body)
	}
	for _, c := range []struct {
		who  string
		body map[string]any
	}{
		{coretest.Admin, body},
		{coretest.Staff, map[string]any{"confirm": true, "message_id": one, "request_key": "del-text-2"}},
		{coretest.Staff, map[string]any{"confirm": true, "message_id": "never-a-text", "request_key": "del-text-1"}},
	} {
		if r := k.do(c.who, "POST", "/api/conversations/"+conv+"/delete", c.body); r.Code != http.StatusNotFound {
			t.Fatalf("%s delete %v: %d %s, want 404", c.who, c.body, r.Code, r.Body)
		}
	}
	if n := k.count(`SELECT COUNT(*) FROM messages WHERE conversation_id=$1`, conv); n != 1 {
		t.Fatalf("%d texts left, want the second one", n)
	}
}

// P3: a message.status whose carrier record still holds a share link Texting sent, in
// its payload or URL-encoded in a header, is stored as null with a note, as a send answer
// is. A status without one keeps its carrier record.
func TestSecondReviewStatusEchoingLinkStoredAsNull(t *testing.T) {
	k, w := setup(t)
	k.future.enable()
	k.want(k.consent(coretest.Staff, averyNumber), http.StatusOK)
	shared := k.file(w.Matter, "Signed lease.pdf", true)
	var res struct {
		MessageID string `json:"message_id"`
	}
	k.decode(k.want(k.do(coretest.Staff, "POST", "/api/matters/"+w.Matter+"/send", map[string]any{"contact_id": w.Avery, "body": "Your lease", "file_ids": []string{shared}}), http.StatusOK), &res)
	links := k.future.shareLinks()
	if len(links) != 1 {
		t.Fatalf("share links %v", links)
	}
	if k.count(`SELECT COUNT(*) FROM messages WHERE id=$1 AND strpos(share_link_marks::text, 'files.example.test') = 0 AND jsonb_array_length(share_link_marks) > 0`, res.MessageID) != 1 {
		t.Fatal("the text keeps no marks of its share link, or keeps the link itself")
	}
	pmid := k.str(`SELECT provider_message_id FROM messages WHERE id=$1`, res.MessageID)
	k.status(providerA, pmid, "sent", map[string]any{"carrier_record": webhookRecord(map[string]any{"event_type": "message.sent", "id": pmid, "media": []string{links[0]}})})
	echoed := carrierRecordOf("webhook", true, map[string]string{"x-media": url.QueryEscape(links[0])}, []byte(`{"id":"x"}`), []byte(`{"id":"x"}`), []string{})
	k.status(providerA, pmid, "sent", map[string]any{"carrier_record": echoed})
	k.status(providerA, pmid, "delivered", nil)
	if got := k.str(`SELECT string_agg(carrier_note, ',' ORDER BY created_at, id) FROM status_events WHERE message_id=$1 AND source='event'`, res.MessageID); got != "withheld,withheld," {
		t.Fatalf("status notes %q, want withheld twice, then none", got)
	}
	if n := k.count(`SELECT COUNT(*) FROM carrier_records WHERE message_id=$1 AND kind='status'`, res.MessageID); n != 1 {
		t.Fatalf("%d status carrier records stored, want only the one without a link", n)
	}
	if !strings.Contains(k.logs.String(), "the provider's carrier record held a share link Texting sent, so it is stored as null") {
		t.Fatal("the log doesn't say the status carrier record was stored as null")
	}
	texts := k.records(k.Admin, w.Matter, "Text to Avery Sample ")
	if len(texts) != 1 {
		t.Fatalf("records %+v", texts)
	}
	c := k.fileText(k.Admin, texts[0].ID)
	if strings.Count(c, "Carrier record: null (the provider passed one on, but it held a file share link Texting sent with the text, so Texting didn't keep it).") != 2 {
		t.Fatalf("record:\n%s", c)
	}
	for where, b := range map[string]string{"record": c, "log": k.logs.String()} {
		if strings.Contains(b, "files.example.test") || strings.Contains(b, links[0]) {
			t.Fatalf("the share link reached the %s", where)
		}
	}
	for _, q := range []string{`SELECT COUNT(*) FROM carrier_records WHERE strpos(record,$1)>0`, `SELECT COUNT(*) FROM record_files WHERE strpos(encode(content,'escape'),$1)>0`} {
		if n := k.count(q, "files.example.test"); n != 0 {
			t.Fatalf("%s: %d rows hold the share link", q, n)
		}
	}
}

// P3: Texting looks for an earlier copy of a record only after a try whose answer may have
// been lost. After a plain refusal it files again without listing the matter's files.
func TestSecondReviewEarlierCopySearchedOnlyAfterLostAnswer(t *testing.T) {
	k, w := setup(t)
	// Listing the matter's files fails for the whole test, so a retry that lists them
	// can't file anything.
	k.future.failNext("GET", "/api/v1/files", 0, 1000, http.StatusServiceUnavailable)
	k.future.failNext("POST", "/api/v1/files", 0, 1, http.StatusNotFound)
	k.received(providerA, "a-in-refused-once", averyNumber, "Refused once")
	msg := k.str(`SELECT id FROM messages WHERE provider_message_id='a-in-refused-once'`)
	if got := k.str(`SELECT state FROM record_files WHERE message_id=$1 AND seq=0`, msg); got == "queued" {
		if mf := k.str(`SELECT maybe_filed::text FROM record_files WHERE message_id=$1 AND seq=0`, msg); mf != "false" {
			t.Fatalf("maybe_filed %s after a plain refusal, want false", mf)
		}
		k.page(coretest.Staff, "/conversations/"+k.convFor(averyNumber))
	}
	if got := k.str(`SELECT state||':'||maybe_filed::text FROM record_files WHERE message_id=$1 AND seq=0`, msg); got != "filed:true" {
		t.Fatalf("record %s, want filed without listing the matter's files", got)
	}
	if n := len(k.records(k.Admin, w.Matter, "Text from Avery Sample ")); n != 1 {
		t.Fatalf("%d copies, want 1", n)
	}
	// A lost answer marks the record, so the next try looks for the copy first (and here
	// waits, because the list fails).
	k.future.loseNext("POST", "/api/v1/files", 1, http.StatusBadGateway)
	k.received(providerA, "a-in-lost-once", averyNumber, "Lost once")
	lost := k.str(`SELECT id FROM messages WHERE provider_message_id='a-in-lost-once'`)
	if got := k.str(`SELECT state||':'||maybe_filed::text FROM record_files WHERE message_id=$1 AND seq=0`, lost); got != "queued:true" {
		t.Fatalf("record %s after a lost answer and failing lists, want queued:true", got)
	}
	k.future.mu.Lock()
	k.future.faults = nil
	k.future.mu.Unlock()
}
