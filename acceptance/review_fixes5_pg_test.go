package acceptance

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"strings"
	"testing"
	"time"

	"github.com/CharitonMedia/togavsu/pkg/modulekit/coretest"
)

// Tests for the third review of the texting records change: the firm number copied onto
// each text, the narrower guards on pictures, statuses, carrier records and record files,
// the search for an earlier copy past one try's cap, and a sent text whose provider answer
// was lost.

// serveDecoys answers, while decoys is set, a matter's file list with that many record
// files of origin received at the top (newest first, other bytes), and their version
// reads. Called from injected with f.mu held.
func (f *futureCore) serveDecoys(w http.ResponseWriter, r *http.Request) bool {
	if f.decoys == 0 || r.Method != http.MethodGet {
		return false
	}
	if strings.HasPrefix(r.URL.Path, "/api/v1/files/decoy-") && strings.HasSuffix(r.URL.Path, "/versions") {
		f.decoyReads++
		writeOK(w, map[string]any{"data": []any{map[string]any{"sha256": strings.Repeat("0", 64)}}})
		return true
	}
	q := r.URL.Query()
	if r.URL.Path != "/api/v1/files" || q.Get("matter_id") == "" || q.Get("cursor") != "" {
		return false
	}
	rec := httptest.NewRecorder()
	httputil.NewSingleHostReverseProxy(f.core).ServeHTTP(rec, r)
	var page map[string]json.RawMessage
	var data []json.RawMessage
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &page) != nil || json.Unmarshal(page["data"], &data) != nil {
		w.WriteHeader(http.StatusBadGateway)
		return true
	}
	decoys := []json.RawMessage{}
	for i := 0; i < f.decoys; i++ {
		d, _ := json.Marshal(map[string]any{"id": fmt.Sprintf("decoy-%02d", i), "name": fmt.Sprintf("Decoy %02d.txt", i),
			"created_at": fmt.Sprintf("2999-01-01T00:00:%02dZ", i), "origin": "received", "record": true, "matter_id": q.Get("matter_id")})
		decoys = append(decoys, d)
	}
	page["data"], _ = json.Marshal(append(decoys, data...))
	writeOK(w, page)
	return true
}

// P2: the record names the firm number as it was when the text was written. The number's
// E.164 and label change before the queued text is filed; the record still names the
// original, and the copy can't be changed by hand once the conversation is on a matter.
func TestThirdReviewRecordKeepsFirmNumberAsWritten(t *testing.T) {
	k, w := setup(t)
	k.want(k.consent(coretest.Staff, averyNumber), http.StatusOK)
	var res struct {
		MessageID string `json:"message_id"`
	}
	k.decode(k.want(k.do(coretest.Staff, "POST", "/api/matters/"+w.Matter+"/send", map[string]any{"contact_id": w.Avery, "body": "Number as written."}), http.StatusOK), &res)
	if got := k.str(`SELECT firm_e164||'|'||firm_label FROM messages WHERE id=$1`, res.MessageID); got != firmNumberA+"|Main line" {
		t.Fatalf("copied firm number %q, want %s|Main line", got, firmNumberA)
	}
	if len(k.records(k.Admin, w.Matter, "Text to ")) != 0 {
		t.Fatal("the text was filed before a final status")
	}
	num := k.str(`SELECT id FROM numbers WHERE e164=$1`, firmNumberA)
	k.want(k.do(coretest.Admin, "POST", "/api/numbers/"+num, map[string]any{"shared": "true", "label": "Renamed line"}), http.StatusOK)
	db := k.mdb()
	k.tick() // the processor's first pass adds the database guards
	// The provider's number list now gives another E.164 for the same number id.
	if _, err := db.Exec(`UPDATE numbers SET e164='+15555550177' WHERE id=$1`, num); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`UPDATE messages SET firm_e164='+15555550177' WHERE id=$1`,
		`UPDATE messages SET firm_label='Renamed line' WHERE id=$1`,
		`UPDATE messages SET firm_e164=NULL WHERE id=$1`,
	} {
		if _, err := db.Exec(q, res.MessageID); err == nil || !strings.Contains(err.Error(), "texting: ") {
			t.Fatalf("%s: %v, want the guard to refuse it", q, err)
		}
	}
	pmid := k.str(`SELECT provider_message_id FROM messages WHERE id=$1`, res.MessageID)
	k.status(providerA, pmid, "delivered", nil)
	texts := k.records(k.Admin, w.Matter, "Text to Avery Sample ")
	if len(texts) != 1 {
		t.Fatalf("text records %+v", texts)
	}
	content := k.fileText(k.Admin, texts[0].ID)
	if !strings.Contains(content, "("+firmNumberA+"), firm number labeled \"Main line\"") {
		t.Fatalf("record doesn't name the firm number as written:\n%s", content)
	}
	for _, bad := range []string{"+15555550177", "Renamed line"} {
		if strings.Contains(content, bad) {
			t.Fatalf("record names the changed number (%s):\n%s", bad, content)
		}
	}
}

// P3: on a linked conversation a picture only goes pending to staged, pending to failed
// and staged to filed; a status keeps when it arrived, its source and event id; a carrier
// record keeps its status; their record file is set once; a record file only goes from
// queued to filed.
func TestThirdReviewGuardsStatesAndLinks(t *testing.T) {
	k, w := setup(t)
	db := k.mdb()
	k.tick() // the processor's first pass adds the database guards
	refused := func(q string, args ...any) {
		t.Helper()
		if _, err := db.Exec(q, args...); err == nil || !strings.Contains(err.Error(), "texting: ") {
			t.Fatalf("%s: %v, want the guard to refuse it", q, err)
		}
	}

	// Statuses, carrier records and record files of a filed text.
	msg, _ := k.sendFiled(w.Matter, w.Avery, "Links stay.")
	other, _ := k.sendFiled(w.Matter, w.Avery, "Another filed text.")
	ev := k.str(`SELECT id FROM status_events WHERE message_id=$1 AND source='send'`, msg)
	evEvent := k.str(`SELECT id FROM status_events WHERE message_id=$1 AND source='event' LIMIT 1`, msg)
	cr := k.str(`SELECT id FROM carrier_records WHERE message_id=$1 AND status_event_id IS NOT NULL ORDER BY created_at,id LIMIT 1`, msg)
	rec := k.str(`SELECT id FROM record_files WHERE message_id=$1 AND seq=0`, msg)
	otherRec := k.str(`SELECT id FROM record_files WHERE message_id=$1 AND seq=0`, other)
	refused(`UPDATE status_events SET created_at=created_at + interval '1 day' WHERE id=$1`, ev)
	refused(`UPDATE status_events SET source='event' WHERE id=$1`, ev)
	refused(`UPDATE status_events SET event_id='forged' WHERE id=$1`, evEvent)
	refused(`UPDATE status_events SET record_file_id=NULL WHERE id=$1`, ev)
	refused(`UPDATE status_events SET record_file_id=$2 WHERE id=$1`, ev, otherRec)
	refused(`UPDATE carrier_records SET status_event_id=NULL WHERE id=$1`, cr)
	refused(`UPDATE carrier_records SET status_event_id=$2 WHERE id=$1`, cr, evEvent)
	refused(`UPDATE carrier_records SET record_file_id=NULL WHERE id=$1`, cr)
	refused(`UPDATE carrier_records SET record_file_id=$2 WHERE id=$1`, cr, otherRec)
	refused(`UPDATE record_files SET state='queued' WHERE id=$1`, rec)
	if got := k.str(`SELECT state FROM record_files WHERE id=$1`, rec); got != "filed" {
		t.Fatalf("record file %s, want filed", got)
	}

	// A picture the provider keeps failing to hand over stays pending; pending to failed
	// is allowed, and failed goes nowhere after that.
	k.fakes[providerA].flaky["pending-pic"] = 1000
	k.fakes[providerA].media["pending-pic"] = []byte("\xff\xd8\xff synthetic pending picture")
	k.received(providerA, "a-in-pending-pic", averyNumber, "Picture coming", "pending-pic")
	pending := k.str(`SELECT id FROM messages WHERE provider_message_id='a-in-pending-pic'`)
	if got := k.str(`SELECT state FROM media WHERE message_id=$1`, pending); got != "pending" {
		t.Fatalf("picture %s, want pending while the provider fails", got)
	}
	if _, err := db.Exec(`UPDATE media SET state='failed',detail='gave up' WHERE message_id=$1`, pending); err != nil {
		t.Fatalf("pending to failed: %v, want it allowed", err)
	}
	refused(`UPDATE media SET state='pending' WHERE message_id=$1`, pending)
	refused(`UPDATE media SET state='staged' WHERE message_id=$1`, pending)
	k.fakes[providerA].mu.Lock()
	k.fakes[providerA].flaky["pending-pic"] = 0
	k.fakes[providerA].mu.Unlock()

	// A picture staged while the core refuses files can't be failed, expired or sent back
	// to pending; once filed it can't go back to staged.
	k.future.failNext("POST", "/api/v1/files", 0, 1000, http.StatusServiceUnavailable)
	k.fakes[providerA].media["staged-pic-3"] = []byte("\xff\xd8\xff synthetic staged picture three")
	k.received(providerA, "a-in-staged-3", averyNumber, "Picture waits", "staged-pic-3")
	staged := k.str(`SELECT id FROM messages WHERE provider_message_id='a-in-staged-3'`)
	if got := k.str(`SELECT state FROM media WHERE message_id=$1`, staged); got != "staged" {
		t.Fatalf("picture %s, want staged while the core refuses files", got)
	}
	refused(`UPDATE media SET state='failed' WHERE message_id=$1`, staged)
	refused(`UPDATE media SET state='pending' WHERE message_id=$1`, staged)
	refused(`UPDATE media SET state='expired' WHERE message_id=$1`, staged)
	k.future.mu.Lock()
	k.future.faults = nil
	k.future.mu.Unlock()
	k.page(coretest.Staff, "/conversations/"+k.convFor(averyNumber))
	if got := k.str(`SELECT state FROM media WHERE message_id=$1`, staged); got != "filed" {
		t.Fatalf("picture %s, want filed by the module", got)
	}
	refused(`UPDATE media SET state='staged' WHERE message_id=$1`, staged)
	refused(`UPDATE media SET state='failed' WHERE message_id=$1`, staged)
	if got := k.str(`SELECT state FROM record_files WHERE message_id=$1 AND seq=0`, staged); got != "filed" {
		t.Fatalf("text record %s, want filed", got)
	}
}

// P3: an earlier try's copy further down the matter's files than one try reads is still
// found on a later try, and nothing is filed beside it in the meantime.
func TestThirdReviewEarlierCopyBeyondScanCap(t *testing.T) {
	k, w := setup(t)
	k.future.loseNext("POST", "/api/v1/files", 1, http.StatusBadGateway)
	k.future.failNext("GET", "/api/v1/files", 0, 20, http.StatusServiceUnavailable)
	k.received(providerA, "a-in-capped", averyNumber, "Beyond the cap")
	k.future.mu.Lock()
	k.future.faults = nil
	k.future.mu.Unlock()
	msg := k.str(`SELECT id FROM messages WHERE provider_message_id='a-in-capped'`)
	if got := k.str(`SELECT state||':'||maybe_filed::text FROM record_files WHERE message_id=$1 AND seq=0`, msg); got != "queued:true" {
		t.Fatalf("record %s, want queued:true after the lost answer", got)
	}
	copies := k.records(k.Admin, w.Matter, "Text from Avery Sample ")
	if len(copies) != 1 {
		t.Fatalf("copies %+v", copies)
	}
	// Renamed, the copy no longer sorts first by name, and 30 newer record files come
	// before it: more than one try reads.
	k.want(k.Admin.Do("POST", "/api/v1/files/"+copies[0].ID+"/rename", map[string]any{"name": "Kept text from Avery.txt"}), http.StatusOK)
	k.future.mu.Lock()
	k.future.decoys = 30
	k.future.mu.Unlock()
	defer func() {
		k.future.mu.Lock()
		k.future.decoys = 0
		k.future.mu.Unlock()
	}()
	tries := 0
	for ; tries < 5 && k.str(`SELECT state FROM record_files WHERE message_id=$1 AND seq=0`, msg) != "filed"; tries++ {
		if n := len(k.records(k.Admin, w.Matter, "Text from Avery Sample ")); n != 0 {
			t.Fatalf("%d copies filed beside the earlier one while it was still being looked for", n)
		}
		if tries > 0 {
			if got := k.str(`SELECT maybe_filed::text FROM record_files WHERE message_id=$1 AND seq=0`, msg); got != "true" {
				t.Fatalf("maybe_filed %s while the search hasn't read every candidate, want true", got)
			}
		}
		k.clock.Set(k.clock.Now().Add(2 * time.Minute))
		k.received(providerA, fmt.Sprintf("a-in-capped-next-%d", tries), rileyNumber, "Unrelated")
	}
	if got := k.str(`SELECT state||':'||COALESCE(file_id,'') FROM record_files WHERE message_id=$1 AND seq=0`, msg); got != "filed:"+copies[0].ID {
		t.Fatalf("record %s after %d tries, want filed as the earlier copy %s", got, tries, copies[0].ID)
	}
	if tries < 2 {
		t.Fatalf("filed in %d tries, want more than one: the cap wasn't reached", tries)
	}
	if n := len(k.records(k.Admin, w.Matter, "Text from Avery Sample ")); n != 0 {
		t.Fatalf("%d new copies filed beside the earlier one, want 0", n)
	}
	k.future.mu.Lock()
	reads := k.future.decoyReads
	k.future.mu.Unlock()
	if reads != 30 {
		t.Fatalf("%d reads of the 30 other record files, want each read once", reads)
	}
	if n := k.count(`SELECT jsonb_array_length(scanned_files) FROM record_files WHERE message_id=$1 AND seq=0`, msg); n != 30 {
		t.Fatalf("%d files kept as read, want 30", n)
	}
}

// P3: a text on a matter whose provider answer was lost is never sent again. It is filed
// after the wait with a note that it may have been sent, and a status that could be its
// own is kept past inbox_keep_days; statuses that can't be its own still go.
func TestThirdReviewLostAnswerFiledWithMark(t *testing.T) {
	k, w := setup(t)
	k.settings(map[string]any{"inbox_keep_days": "2", "outbound_file_hours": "6"})
	// Kept for a send answer that never came, from before the text was written, and from
	// another provider: neither can belong to it.
	k.status(providerA, "a-out-unrelated", "delivered", nil)
	k.status(providerB, "b-out-unrelated", "delivered", nil)
	k.clock.Set(k.clock.Now().Add(time.Minute))
	k.want(k.consent(coretest.Staff, averyNumber), http.StatusOK)
	k.fakes[providerA].loseAnswers(1)
	k.do(coretest.Staff, "POST", "/api/matters/"+w.Matter+"/send", map[string]any{"contact_id": w.Avery, "body": "Answer lost on the way back."})
	msg := k.str(`SELECT id FROM messages WHERE body='Answer lost on the way back.'`)
	if got := k.str(`SELECT status||':'||COALESCE(error_code,'')||':'||COALESCE(provider_message_id,'') FROM messages WHERE id=$1`, msg); got != "failed:unavailable:" {
		t.Fatalf("text %s, want failed:unavailable: with no provider message id", got)
	}
	k.fakes[providerA].mu.Lock()
	pmid, _ := k.fakes[providerA].answers[msg]["provider_message_id"].(string)
	k.fakes[providerA].mu.Unlock()
	if pmid == "" {
		t.Fatal("the provider didn't take the text")
	}
	k.status(providerA, pmid, "delivered", map[string]any{"status_at": "2026-12-09T18:00:00Z"})
	if n := k.count(`SELECT COUNT(*) FROM early_statuses`); n != 3 {
		t.Fatalf("%d statuses kept, want 3", n)
	}
	start := k.clock.Now()
	k.clock.Set(start.Add(5 * time.Hour))
	k.tick()
	if len(k.records(k.Admin, w.Matter, "Text to ")) != 0 {
		t.Fatal("filed before the wait was up")
	}
	k.clock.Set(start.Add(72 * time.Hour))
	k.tick()
	if got := k.str(`SELECT COALESCE(string_agg(provider_message_id, ',' ORDER BY provider_message_id), '') FROM early_statuses`); got != pmid {
		t.Fatalf("statuses kept after inbox_keep_days %q, want only %s", got, pmid)
	}
	texts := k.records(k.Admin, w.Matter, "Text to Avery Sample ")
	if len(texts) != 1 || !texts[0].Record {
		t.Fatalf("text records %+v", texts)
	}
	content := k.fileText(k.Admin, texts[0].ID)
	for _, want := range []string{"Direction: sent", "Provider message id: none", "Note: this text may have been sent; the provider's answer was lost.",
		"=== start of message ===\nAnswer lost on the way back.\n=== end of message ==="} {
		if !strings.Contains(content, want) {
			t.Fatalf("record lacks %q:\n%s", want, content)
		}
	}
	if n := len(k.fakes[providerA].Sends()); n != 1 {
		t.Fatalf("%d sends, want 1: the text must never be sent again", n)
	}
	if got := k.str(`SELECT status FROM messages WHERE id=$1`, msg); got != "failed" {
		t.Fatalf("text %s, want still failed", got)
	}
	k.tick()
	if n := k.count(`SELECT COUNT(*) FROM record_files WHERE message_id=$1`, msg); n != 1 {
		t.Fatalf("%d record files, want the one", n)
	}
}
