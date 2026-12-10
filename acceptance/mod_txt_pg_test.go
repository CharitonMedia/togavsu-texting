package acceptance

import (
	"encoding/base64"
	"net/http"
	"strings"
	"testing"
	"time"

	texting "github.com/CharitonMedia/togavsu-texting"
	"github.com/CharitonMedia/togavsu/pkg/modulekit/coretest"
)

// daytime puts the module's clock at noon in the firm's time zone, outside quiet hours.
func (k *kit) daytime() {
	loc, _ := time.LoadLocation("America/Chicago")
	n := time.Now().In(loc)
	k.clock.Set(time.Date(n.Year(), n.Month(), n.Day(), 12, 0, 0, 0, loc))
}

func setup(t *testing.T) (*kit, world) {
	k := installed(t)
	w := k.world()
	k.daytime()
	k.on()
	return k, w
}

type convJSON struct {
	ID          string `json:"id"`
	MatterID    string `json:"matter_id"`
	MatterLabel string `json:"matter_label"`
	ContactID   string `json:"contact_id"`
	ContactName string `json:"contact_name"`
	State       string `json:"state"`
	Unread      int    `json:"unread_count"`
	Provider    string `json:"provider"`
	Consent     string `json:"consent"`
}

func (k *kit) convs(who, filter string) []convJSON {
	k.t.Helper()
	var out struct {
		Data []convJSON `json:"data"`
	}
	k.decode(k.want(k.do(who, "GET", "/api/conversations?filter="+filter, nil), http.StatusOK), &out)
	return out.Data
}

func hasConv(list []convJSON, id string) bool {
	for _, c := range list {
		if c.ID == id {
			return true
		}
	}
	return false
}

// MOD-TXT-01: an inbound text from Avery links to the matter and writes one timeline
// event; the same delivery twice writes one message.
func TestModTxt01InboundLinksAndDedupes(t *testing.T) {
	k, w := setup(t)
	evt := uuid()
	payload := map[string]any{"provider": providerA, "provider_message_id": "a-in-1", "provider_number_id": k.fakes[providerA].numberID(),
		"from_e164": averyNumber, "to_e164": firmNumberA, "body": "Hi, it's Avery. Did the court set a date?", "media_refs": []string{},
		"received_at": time.Now().UTC().Format(time.RFC3339)}
	k.push(providerA, "message.received", evt, payload)
	k.push(providerA, "message.received", evt, payload)
	// A provider retry under a new event id carries the same provider message id.
	k.push(providerA, "message.received", uuid(), payload)
	conv := k.convFor(averyNumber)
	if conv == "" {
		t.Fatal("no conversation")
	}
	if got := k.str(`SELECT COALESCE(matter_id,'') FROM conversations WHERE id=$1`, conv); got != w.Matter {
		t.Fatalf("conversation matter %q, want %q", got, w.Matter)
	}
	if n := k.count(`SELECT COUNT(*) FROM messages WHERE conversation_id=$1`, conv); n != 1 {
		t.Fatalf("%d messages, want 1", n)
	}
	if n := k.timeline(w.Matter, "texting.message_in"); n != 1 {
		t.Fatalf("%d timeline events, want 1", n)
	}
	var ev struct {
		Summary string
		Visible int
	}
	if err := k.mdb().QueryRow(`SELECT 1`).Scan(new(int)); err != nil {
		t.Fatal(err)
	}
	ev.Visible = k.Count(`SELECT COUNT(*) FROM core.events WHERE matter_id=$1 AND action='texting.message_in' AND client_visible=0 AND summary LIKE 'Hi, it''s Avery%'`, w.Matter)
	if ev.Visible != 1 {
		t.Fatal("the timeline event isn't firm-only with the text's start")
	}
	list := k.convs(coretest.Staff, "")
	if !hasConv(list, conv) || list[0].ContactName != "Avery Sample" || list[0].Unread != 1 {
		t.Fatalf("inbox: %+v", list)
	}
}

// MOD-TXT-02: a number two contacts hold, or a contact with two open matters, goes to
// triage with the candidates; linking it sends later texts to that matter.
func TestModTxt02TriageAndLink(t *testing.T) {
	k, w := setup(t)
	// Two contacts share the stranger's number, each on an open matter.
	x := k.contact("Jordan", "Sharedline", strangerNum)
	y := k.contact("Casey", "Sharedline", strangerNum)
	mx := k.openMatter("Sharedline estate", w.County)
	my := k.openMatter("Sharedline lease", w.County)
	k.party(mx, x, "client")
	k.party(my, y, "client")
	k.received(providerA, "a-in-shared-1", strangerNum, "Who is this for?")
	conv := k.convFor(strangerNum)
	var detail struct {
		Conversation convJSON `json:"conversation"`
		Candidates   []struct {
			ContactName string `json:"contact_name"`
			Matters     []struct {
				ID string `json:"id"`
			} `json:"matters"`
		} `json:"candidates"`
	}
	k.decode(k.want(k.do(coretest.Staff, "GET", "/api/conversations/"+conv, nil), http.StatusOK), &detail)
	if detail.Conversation.State != "triage" || detail.Conversation.MatterID != "" || len(detail.Candidates) != 2 {
		t.Fatalf("triage: %+v", detail)
	}
	if !hasConv(k.convs(coretest.Staff, "triage"), conv) {
		t.Fatal("the triage filter doesn't list the conversation")
	}
	k.want(k.do(coretest.Staff, "POST", "/api/conversations/"+conv+"/link", map[string]any{"matter_id": mx, "contact_id": x}), http.StatusOK)
	k.received(providerA, "a-in-shared-2", strangerNum, "Thanks for linking")
	if got := k.str(`SELECT COALESCE(matter_id,'') FROM conversations WHERE id=$1`, conv); got != mx {
		t.Fatalf("matter after link %q", got)
	}
	if n := k.timeline(mx, "texting.message_in"); n != 2 {
		t.Fatalf("%d timeline events on the linked matter, want 2", n)
	}
	if n := k.timeline(my, "texting.message_in"); n != 0 {
		t.Fatalf("%d timeline events on the other matter", n)
	}

	// Avery with a second open matter goes to triage too.
	second := k.openMatter("Sample v. Placeholder II", w.County)
	k.party(second, w.Avery, "client")
	k.received(providerA, "a-in-avery-1", averyNumber, "Question about both cases")
	ac := k.convFor(averyNumber)
	k.decode(k.want(k.do(coretest.Staff, "GET", "/api/conversations/"+ac, nil), http.StatusOK), &detail)
	if detail.Conversation.State != "triage" || len(detail.Candidates) != 1 || len(detail.Candidates[0].Matters) != 2 {
		t.Fatalf("two open matters: %+v", detail)
	}
}

// MOD-TXT-03: a staff text to a number with no consent is held until Record consent; a
// reply to a client who texted first goes at once.
func TestModTxt03ConsentHoldAndInboundConsent(t *testing.T) {
	k, w := setup(t)
	var res struct {
		MessageID      string `json:"message_id"`
		ConversationID string `json:"conversation_id"`
		Status         string `json:"status"`
		HoldReason     string `json:"hold_reason"`
	}
	k.decode(k.want(k.do(coretest.Staff, "POST", "/api/matters/"+w.Matter+"/send", map[string]any{"contact_id": w.Avery, "body": "Your hearing is set.", "send_key": "k3a"}), http.StatusOK), &res)
	if res.Status != "held" || res.HoldReason != "no_consent" || len(k.fakes[providerA].Sends()) != 0 {
		t.Fatalf("held: %+v, sends %v", res, k.fakes[providerA].Sends())
	}
	var rec struct {
		Released int `json:"released"`
	}
	k.decode(k.want(k.do(coretest.Staff, "POST", "/api/consent", map[string]any{"conversation_id": res.ConversationID, "how": "Signed the engagement letter", "source": "staff"}), http.StatusOK), &rec)
	sends := k.fakes[providerA].Sends()
	if rec.Released != 1 || len(sends) != 1 || sends[0].To != averyNumber || sends[0].Body != "Your hearing is set." {
		t.Fatalf("released %d, sends %+v", rec.Released, sends)
	}
	if got := k.str(`SELECT status FROM messages WHERE id=$1`, res.MessageID); got != "queued" {
		t.Fatalf("status %s", got)
	}
	// The same send key repeats nothing.
	k.want(k.do(coretest.Staff, "POST", "/api/matters/"+w.Matter+"/send", map[string]any{"contact_id": w.Avery, "body": "Your hearing is set.", "send_key": "k3a"}), http.StatusOK)
	if len(k.fakes[providerA].Sends()) != 1 {
		t.Fatal("a repeated send key sent twice")
	}

	// Riley texts first, so a reply goes at once.
	k.received(providerA, "a-in-riley-1", rileyNumber, "Can I ask something?")
	rc := k.convFor(rileyNumber)
	if got := k.str(`SELECT state||':'||source FROM consent WHERE e164=$1`, rileyNumber); got != "opted_in:inbound_text" {
		t.Fatalf("consent %s", got)
	}
	k.decode(k.want(k.do(coretest.Staff, "POST", "/api/conversations/"+rc+"/send", map[string]any{"body": "Yes, go ahead."}), http.StatusOK), &res)
	if res.Status != "queued" || len(k.fakes[providerA].Sends()) != 2 {
		t.Fatalf("reply: %+v", res)
	}
}

// MOD-TXT-04: "stop" opts the number out and replies once; staff, reminders and
// sms.send.v1 are refused until "START".
func TestModTxt04StopAndStart(t *testing.T) {
	k, w := setup(t)
	k.want(k.consent(coretest.Staff, averyNumber), http.StatusOK)
	k.received(providerA, "a-in-stop-1", averyNumber, "stop")
	k.received(providerA, "a-in-stop-2", averyNumber, "STOP")
	if got := k.str(`SELECT state FROM consent WHERE e164=$1`, averyNumber); got != "opted_out" {
		t.Fatalf("consent %s", got)
	}
	stops := 0
	for _, s := range k.fakes[providerA].Sends() {
		if strings.Contains(s.Body, "won't get more texts") || strings.Contains(strings.ToLower(s.Body), "start") {
			stops++
		}
	}
	if stops != 1 || len(k.fakes[providerA].Sends()) != 1 {
		t.Fatalf("stop replies %d, sends %+v", stops, k.fakes[providerA].Sends())
	}
	r := k.do(coretest.Staff, "POST", "/api/matters/"+w.Matter+"/send", map[string]any{"contact_id": w.Avery, "body": "Checking in"})
	if r.Code != http.StatusConflict || !strings.Contains(r.Body, "opted_out") {
		t.Fatalf("staff send after STOP: %d %s", r.Code, r.Body)
	}
	if code := errCode(k.smsSend(coretest.Staff, uuid(), map[string]any{"contact_id": w.Avery, "matter_id": w.Matter, "body": "Sign here", "kind": "link_notice"})); code != "opted_out" {
		t.Fatalf("sms.send.v1 after STOP: %s", code)
	}
	// Staff can't record consent over a STOP.
	if r := k.consent(coretest.Staff, averyNumber); r.Code != http.StatusConflict {
		t.Fatalf("consent over STOP: %d", r.Code)
	}
	// A reminder due now is refused too.
	k.settings(map[string]any{"event_reminder_offsets": "2h"})
	ev := k.courtDate(w.Matter, "Hearing on motion", "", time.Now().Add(2*time.Hour+time.Minute))
	k.clock.Set(time.Now().Add(2 * time.Minute))
	k.tick()
	if got := k.str(`SELECT state FROM reminder_schedule WHERE record_id=$1`, ev); got == "sent" {
		t.Fatal("a reminder went to an opted-out number")
	}
	if len(k.fakes[providerA].Sends()) != 1 {
		t.Fatal("something was sent to an opted-out number")
	}
	k.daytime()
	k.received(providerA, "a-in-start", averyNumber, "START")
	if got := k.str(`SELECT state FROM consent WHERE e164=$1`, averyNumber); got != "opted_in" {
		t.Fatalf("consent after START %s", got)
	}
	if len(k.fakes[providerA].Sends()) != 2 {
		t.Fatal("no start reply")
	}
	k.want(k.do(coretest.Staff, "POST", "/api/matters/"+w.Matter+"/send", map[string]any{"contact_id": w.Avery, "body": "Welcome back"}), http.StatusOK)
}

// courtDate adds a court date on matter and delivers its event to Texting.
func (k *kit) courtDate(matter, title, notes string, start time.Time) string {
	k.t.Helper()
	r := k.Admin.Do("POST", "/api/v1/calendar-events", map[string]any{
		"title": title, "kind": "court_date", "matter_id": matter, "notes": notes, "location": "Testcounty Courthouse",
		"starts_at": start.UTC().Format(time.RFC3339), "ends_at": start.Add(time.Hour).UTC().Format(time.RFC3339),
		"attendee_user_ids": []string{k.Attorney.ID},
	}, "Idempotency-Key", uuid())
	k.want(r, http.StatusCreated)
	id := k.id(r)
	k.tick()
	return id
}

// MOD-TXT-05 and MOD-TXT-06: a court date reminder due at 9:00 PM waits until 8:00 AM,
// uses the client-facing title and never the notes; moving the event moves it and
// deleting the event cancels it.
func TestModTxt05And06ReminderQuietHoursMoveDelete(t *testing.T) {
	k, w := setup(t)
	k.want(k.consent(coretest.Staff, averyNumber), http.StatusOK)
	k.settings(map[string]any{"event_reminder_offsets": "2h"})
	loc, _ := time.LoadLocation("America/Chicago")
	n := time.Now().In(loc)
	day := time.Date(n.Year(), n.Month(), n.Day()+3, 0, 0, 0, 0, loc)
	start := day.Add(23 * time.Hour)
	ev := k.courtDate(w.Matter, "Hearing on motion", "Internal: settlement floor is confidential", start)
	due := k.str(`SELECT to_char(due_at AT TIME ZONE 'America/Chicago','YYYY-MM-DD HH24:MI') FROM reminder_schedule WHERE record_id=$1 AND state='scheduled'`, ev)
	if due != day.Format("2006-01-02")+" 21:00" {
		t.Fatalf("due %s", due)
	}
	k.clock.Set(day.Add(21*time.Hour + 30*time.Second))
	k.tick()
	if len(k.fakes[providerA].Sends()) != 0 {
		t.Fatal("a reminder went out in quiet hours")
	}
	sendAt := k.str(`SELECT to_char(send_at AT TIME ZONE 'America/Chicago','YYYY-MM-DD HH24:MI') FROM messages WHERE status='scheduled' AND hold_reason='quiet_hours'`)
	if sendAt != day.AddDate(0, 0, 1).Format("2006-01-02")+" 08:00" {
		t.Fatalf("send_at %s", sendAt)
	}
	k.clock.Set(day.AddDate(0, 0, 1).Add(8*time.Hour + 30*time.Second))
	k.tick()
	sends := k.fakes[providerA].Sends()
	if len(sends) != 1 || !strings.Contains(sends[0].Body, "Hearing on motion") || !strings.Contains(sends[0].Body, "Example Law LLC") ||
		strings.Contains(sends[0].Body, "settlement") || strings.Contains(sends[0].Body, "Internal") {
		t.Fatalf("MOD-TXT-06 reminder text: %+v", sends)
	}

	// Moving the event moves its reminder.
	moved := day.AddDate(0, 0, 4).Add(23 * time.Hour)
	k.want(k.Admin.Do("PATCH", "/api/v1/calendar-events/"+ev, map[string]any{
		"starts_at": moved.UTC().Format(time.RFC3339), "ends_at": moved.Add(time.Hour).UTC().Format(time.RFC3339)}), http.StatusOK)
	k.tick()
	due = k.str(`SELECT to_char(due_at AT TIME ZONE 'America/Chicago','YYYY-MM-DD HH24:MI') FROM reminder_schedule WHERE record_id=$1 AND state='scheduled'`, ev)
	if due != moved.Format("2006-01-02")+" 21:00" {
		t.Fatalf("moved due %s", due)
	}
	// It fires into quiet hours again and waits; deleting the event cancels it.
	k.clock.Set(moved.Add(-2*time.Hour + 30*time.Second))
	k.tick()
	waiting := k.str(`SELECT id FROM messages WHERE status='scheduled'`)
	r := k.Admin.Do("DELETE", "/api/v1/calendar-events/"+ev, nil)
	if r.Code != http.StatusNoContent && r.Code != http.StatusOK {
		t.Fatalf("delete event: %d %s", r.Code, r.Body)
	}
	k.tick()
	if got := k.str(`SELECT status FROM messages WHERE id=$1`, waiting); got != "cancelled" {
		t.Fatalf("waiting reminder %s after delete", got)
	}
	k.clock.Set(moved.AddDate(0, 0, 1).Add(8*time.Hour + time.Minute))
	k.tick()
	if len(k.fakes[providerA].Sends()) != 1 {
		t.Fatal("a cancelled reminder was sent")
	}
}

// MOD-TXT-08: a picture on a linked conversation becomes a core file on the matter; on an
// unmatched one it's staged and filed when the conversation is linked.
func TestModTxt08Pictures(t *testing.T) {
	k, w := setup(t)
	jpeg := []byte("\xff\xd8\xff synthetic picture bytes")
	f := k.fakes[providerA]
	f.mu.Lock()
	f.media["pic-1"], f.media["pic-2"] = jpeg, jpeg
	f.mu.Unlock()
	k.received(providerA, "a-in-pic-1", averyNumber, "", "pic-1")
	fileID := k.str(`SELECT COALESCE(file_id,'') FROM media WHERE provider_media_ref='pic-1'`)
	if fileID == "" || k.Count(`SELECT COUNT(*) FROM core.files WHERE id=$1 AND matter_id=$2`, fileID, w.Matter) != 1 {
		t.Fatalf("picture not filed on the matter: %q", fileID)
	}
	k.received(providerA, "a-in-pic-2", strangerNum, "Here's the photo", "pic-2")
	if got := k.str(`SELECT state FROM media WHERE provider_media_ref='pic-2'`); got != "staged" {
		t.Fatalf("unmatched picture %s", got)
	}
	conv := k.convFor(strangerNum)
	k.want(k.do(coretest.Staff, "POST", "/api/conversations/"+conv+"/link", map[string]any{"matter_id": w.Matter}), http.StatusOK)
	fileID = k.str(`SELECT COALESCE(file_id,'') FROM media WHERE provider_media_ref='pic-2'`)
	if fileID == "" || k.Count(`SELECT COUNT(*) FROM core.files WHERE id=$1 AND matter_id=$2`, fileID, w.Matter) != 1 {
		t.Fatal("staged picture not filed after linking")
	}
	if k.count(`SELECT COUNT(*) FROM media WHERE staged IS NOT NULL`) != 0 {
		t.Fatal("filed pictures keep their staged bytes")
	}
}

// file publishes a file on matter as the admin.
func (k *kit) file(matter, name string, shared bool) string {
	k.t.Helper()
	data := []byte("synthetic " + name)
	up := k.Admin.Must(http.StatusCreated, "POST", "/api/v1/file-uploads", map[string]any{
		"file_name": name, "size_bytes": len(data), "sha256": sha(data), "media_type": "application/pdf", "matter_id": matter})
	id := k.id(up)
	r := k.Admin.Raw("PUT", "/api/v1/file-uploads/"+id, data, "Content-Type", "application/octet-stream",
		"Content-Range", "bytes 0-"+itoa(len(data)-1)+"/"+itoa(len(data)), "X-CSRF-Token", k.Admin.CSRF)
	k.want(r, http.StatusOK)
	k.Admin.Must(http.StatusOK, "POST", "/api/v1/file-uploads/"+id+"/complete", nil)
	return k.id(k.Admin.Must(http.StatusCreated, "POST", "/api/v1/files", map[string]any{
		"upload_id": id, "matter_id": matter, "name": name, "shared_with_client": shared}))
}

// MOD-TXT-09: with attach_only_shared_files on, an unshared file is refused.
func TestModTxt09OnlySharedFiles(t *testing.T) {
	k, w := setup(t)
	k.want(k.consent(coretest.Staff, averyNumber), http.StatusOK)
	unshared := k.file(w.Matter, "Draft settlement memo.pdf", false)
	r := k.do(coretest.Staff, "POST", "/api/matters/"+w.Matter+"/send", map[string]any{"contact_id": w.Avery, "body": "See attached", "file_ids": []string{unshared}})
	if r.Code != http.StatusUnprocessableEntity || !strings.Contains(r.Body, "not_shared") {
		t.Fatalf("unshared attachment: %d %s", r.Code, r.Body)
	}
	if len(k.fakes[providerA].Sends()) != 0 {
		t.Fatal("a refused attachment was sent")
	}
	// The thread's attach picker lists only shared files.
	k.received(providerA, "a-in-9", averyNumber, "ok")
	page := k.want(k.do(coretest.Staff, "GET", "/conversations/"+k.convFor(averyNumber), nil), http.StatusOK)
	if strings.Contains(page.Body, "Draft settlement memo.pdf") {
		t.Fatal("the attach picker offers an unshared file")
	}
}

// MOD-TXT-10: a walled matter's conversation, messages, unread count and files are
// invisible outside the wall, and sms.send.v1 for that user answers not_allowed.
func TestModTxt10WalledMatter(t *testing.T) {
	k, w := setup(t)
	k.received(providerA, "a-in-10", averyNumber, "Private question about the case")
	conv := k.convFor(averyNumber)
	k.Wall(w.Matter, k.Attorney)
	k.received(providerA, "a-in-10b", averyNumber, "Another private question")
	// Unassigned conversations on a shared number show for everyone with access.
	if hasConv(k.convs(coretest.Staff, ""), conv) || hasConv(k.convs(coretest.Staff, "shared"), conv) {
		t.Fatal("the inbox lists a walled conversation to staff outside the wall")
	}
	if !hasConv(k.convs(coretest.Attorney, ""), conv) {
		t.Fatal("the attorney inside the wall can't see the conversation")
	}
	for _, p := range []string{"/api/conversations/" + conv, "/conversations/" + conv, "/api/matters/" + w.Matter + "/conversations"} {
		if r := k.do(coretest.Staff, "GET", p, nil); r.Code != http.StatusNotFound {
			t.Fatalf("%s: %d %s", p, r.Code, r.Body)
		}
	}
	for _, p := range []string{"/api/contacts/" + w.Avery + "/conversations", "/api/unread", "/widget/unread", "/", "/?filter=triage"} {
		r := k.do(coretest.Staff, "GET", p, nil)
		if strings.Contains(r.Body, conv) || strings.Contains(r.Body, "private question") || strings.Contains(r.Body, "Private question") {
			t.Fatalf("%s shows the walled conversation: %s", p, r.Body)
		}
	}
	var unread struct {
		Unread int `json:"unread"`
	}
	k.decode(k.want(k.do(coretest.Staff, "GET", "/api/unread", nil), http.StatusOK), &unread)
	if unread.Unread != 0 {
		t.Fatalf("unread outside the wall %d", unread.Unread)
	}
	for _, p := range []string{"/api/conversations/" + conv + "/send", "/api/conversations/" + conv + "/link", "/api/conversations/" + conv + "/done"} {
		if r := k.do(coretest.Staff, "POST", p, map[string]any{"body": "x", "matter_id": w.Matter}); r.Code != http.StatusNotFound {
			t.Fatalf("POST %s outside the wall: %d", p, r.Code)
		}
	}
	if r := k.do(coretest.Staff, "GET", "/matter?matter_id="+w.Matter, nil); r.Code != http.StatusNotFound {
		t.Fatalf("matter tab outside the wall: %d", r.Code)
	}
	if code := errCode(k.smsSend(coretest.Staff, uuid(), map[string]any{"contact_id": w.Avery, "matter_id": w.Matter, "body": "x", "kind": "message"})); code != "not_allowed" {
		t.Fatalf("sms.send.v1 outside the wall: %s", code)
	}
	// Inside the wall the timeline catches up when the attorney opens the thread.
	k.want(k.do(coretest.Attorney, "GET", "/conversations/"+conv, nil), http.StatusOK)
	if n := k.timeline(w.Matter, "texting.message_in"); n != 2 {
		t.Fatalf("%d timeline events after the attorney opened the thread, want 2", n)
	}
}

// MOD-TXT-11: the provider setting picks which provider sends; inbound from both
// providers lands in one inbox.
func TestModTxt11TwoProviders(t *testing.T) {
	k, w := setup(t)
	k.received(providerA, "a-in-11", averyNumber, "From A")
	k.received(providerB, "b-in-11", rileyNumber, "From B")
	list := k.convs(coretest.Staff, "")
	if !hasConv(list, k.convFor(averyNumber)) || !hasConv(list, k.convFor(rileyNumber)) {
		t.Fatalf("one inbox: %+v", list)
	}
	k.settings(map[string]any{"provider": providerB, "require_consent": false})
	k.want(k.do(coretest.Admin, "POST", "/api/numbers/refresh", map[string]any{}), http.StatusOK)
	third := k.contact("Morgan", "Example", "+15555550177")
	k.party(w.Matter, third, "witness")
	k.want(k.do(coretest.Staff, "POST", "/api/matters/"+w.Matter+"/send", map[string]any{"contact_id": third, "body": "Through B"}), http.StatusOK)
	if len(k.fakes[providerB].Sends()) != 1 || len(k.fakes[providerA].Sends()) != 0 {
		t.Fatalf("A %v, B %v", k.fakes[providerA].Sends(), k.fakes[providerB].Sends())
	}
	if k.fakes[providerB].Sends()[0].NumberID != k.fakes[providerB].numberID() {
		t.Fatal("B sent from another provider's number")
	}
	// A provider that isn't linked can't be picked.
	if r := k.do(coretest.Admin, "POST", "/api/settings", map[string]any{"provider": "sms-fake-c"}); r.Code != http.StatusUnprocessableEntity {
		t.Fatalf("unlinked provider: %d", r.Code)
	}
}

// MOD-TXT-12: the monthly count and cost on the admin page equal the fixture's
// message.status costs.
func TestModTxt12MonthlyCost(t *testing.T) {
	k, w := setup(t)
	k.settings(map[string]any{"require_consent": false})
	for _, body := range []string{"One", "Two"} {
		k.want(k.do(coretest.Staff, "POST", "/api/matters/"+w.Matter+"/send", map[string]any{"contact_id": w.Avery, "body": body}), http.StatusOK)
	}
	for i, cost := range []string{"0.0079", "0.0083"} {
		k.push(providerA, "message.status", uuid(), map[string]any{"provider_message_id": providerA + "-out-" + itoa(i+1), "status": "delivered",
			"error_code": nil, "error_text": nil, "cost": cost, "currency": "USD"})
	}
	var usage struct {
		Data []struct {
			Month       string `json:"month"`
			Provider    string `json:"provider"`
			MessagesOut int    `json:"messages_out"`
			Cost        string `json:"cost"`
		} `json:"data"`
	}
	k.decode(k.want(k.do(coretest.Admin, "GET", "/api/usage", nil), http.StatusOK), &usage)
	if len(usage.Data) != 1 || usage.Data[0].MessagesOut != 2 || usage.Data[0].Cost != "0.0162" {
		t.Fatalf("usage %+v", usage)
	}
	page := k.want(k.do(coretest.Admin, "GET", "/admin", nil), http.StatusOK)
	if !strings.Contains(page.Body, "0.0162 USD") {
		t.Fatal("the admin page doesn't show the month's cost")
	}
	if r := k.do(coretest.Staff, "GET", "/api/usage", nil); r.Code != http.StatusForbidden {
		t.Fatalf("staff read usage: %d", r.Code)
	}
}

// MOD-TXT-13: no module table, log, page or response holds a credential. CORE-44 share
// links are covered by TestModTxt13ShareLinkNeverKept in the module package.
func TestModTxt13NoCredentials(t *testing.T) {
	k, w := setup(t)
	k.received(providerA, "a-in-13", averyNumber, "hello")
	k.want(k.do(coretest.Staff, "POST", "/api/conversations/"+k.convFor(averyNumber)+"/send", map[string]any{"body": "hi"}), http.StatusOK)
	secrets := []string{}
	for _, m := range []string{texting.ID, providerA, providerB, caller} {
		for _, key := range []string{"togavsu_api_token", "togavsu_webhook_secret", "togavsu_db_password"} {
			if v := k.Last(m).Secrets[key]; len(v) > 8 {
				secrets = append(secrets, v)
			}
		}
	}
	db := k.mdb()
	rows, err := db.Query(`SELECT table_name, column_name FROM information_schema.columns WHERE table_schema = current_schema() AND data_type IN ('text','jsonb','bytea','character varying')`)
	if err != nil {
		t.Fatal(err)
	}
	type col struct{ table, column string }
	cols := []col{}
	for rows.Next() {
		var c col
		if err := rows.Scan(&c.table, &c.column); err != nil {
			t.Fatal(err)
		}
		cols = append(cols, c)
	}
	rows.Close()
	if len(cols) == 0 {
		t.Fatal("no module columns to scan")
	}
	for _, c := range cols {
		for _, s := range secrets {
			n := k.count(`SELECT COUNT(*) FROM "`+c.table+`" WHERE strpos(encode(convert_to("`+c.column+`"::text,'UTF8'),'escape'), $1) > 0`, s)
			if n != 0 {
				t.Fatalf("%s.%s holds a credential", c.table, c.column)
			}
		}
	}
	bodies := []string{k.logs.String()}
	for _, p := range []string{"/", "/admin", "/api/conversations", "/api/settings", "/api/numbers", "/conversations/" + k.convFor(averyNumber), "/matter?matter_id=" + w.Matter} {
		bodies = append(bodies, k.do(coretest.Admin, "GET", p, nil).Body)
	}
	for _, b := range bodies {
		for _, s := range secrets {
			if strings.Contains(b, s) || strings.Contains(b, base64.StdEncoding.EncodeToString([]byte(s))) {
				t.Fatal("a page, response or log holds a credential")
			}
		}
	}
}

// sms.send.v1: to_e164 must be one of the contact's saved numbers.
func TestSmsSendToNumber(t *testing.T) {
	k, w := setup(t)
	k.phone(w.Avery, "home", averyHomeNum, false)
	k.settings(map[string]any{"require_consent": false})
	resp := k.smsSend(coretest.Staff, uuid(), map[string]any{"contact_id": w.Avery, "matter_id": w.Matter, "to_e164": "+15555550888", "body": "x", "kind": "message"})
	if errCode(resp) != "not_contact_number" || len(k.fakes[providerA].Sends()) != 0 {
		t.Fatalf("not a saved number: %v", resp)
	}
	req := uuid()
	resp = k.smsSend(coretest.Staff, req, map[string]any{"contact_id": w.Avery, "matter_id": w.Matter, "to_e164": averyHomeNum, "body": "To your home line", "kind": "message"})
	if ok, _ := resp["ok"].(bool); !ok {
		t.Fatalf("saved number: %v", resp)
	}
	again := k.smsSend(coretest.Staff, req, map[string]any{"contact_id": w.Avery, "matter_id": w.Matter, "to_e164": averyHomeNum, "body": "To your home line", "kind": "message"})
	sends := k.fakes[providerA].Sends()
	if len(sends) != 1 || sends[0].To != averyHomeNum {
		t.Fatalf("sends %+v", sends)
	}
	if again["result"].(map[string]any)["message_id"] != resp["result"].(map[string]any)["message_id"] {
		t.Fatal("a repeated request_id answered differently")
	}
	resp = k.smsSend(coretest.Staff, uuid(), map[string]any{"contact_id": w.Avery, "matter_id": w.Matter, "body": "To the mobile", "kind": "message"})
	if ok, _ := resp["ok"].(bool); !ok || k.fakes[providerA].Sends()[1].To != averyNumber {
		t.Fatalf("mobile default: %v", resp)
	}
	// A contact that isn't on the matter is invalid_input.
	other := k.contact("Pat", "Elsewhere", "+15555550133")
	if code := errCode(k.smsSend(coretest.Staff, uuid(), map[string]any{"contact_id": other, "matter_id": w.Matter, "body": "x", "kind": "message"})); code != "invalid_input" {
		t.Fatalf("contact off the matter: %s", code)
	}
}

// Quiet hours: a staff text warns and sends on confirm; an sms.send.v1 text waits.
func TestQuietHoursStaffConfirm(t *testing.T) {
	k, w := setup(t)
	k.settings(map[string]any{"require_consent": false})
	loc, _ := time.LoadLocation("America/Chicago")
	n := time.Now().In(loc)
	k.clock.Set(time.Date(n.Year(), n.Month(), n.Day(), 21, 30, 0, 0, loc))
	r := k.do(coretest.Staff, "POST", "/api/matters/"+w.Matter+"/send", map[string]any{"contact_id": w.Avery, "body": "Late note"})
	if r.Code != http.StatusConflict || !strings.Contains(r.Body, "quiet_hours") {
		t.Fatalf("quiet staff send: %d %s", r.Code, r.Body)
	}
	k.want(k.do(coretest.Staff, "POST", "/api/matters/"+w.Matter+"/send", map[string]any{"contact_id": w.Avery, "body": "Late note", "confirm_quiet": "true"}), http.StatusOK)
	if len(k.fakes[providerA].Sends()) != 1 {
		t.Fatal("a confirmed staff text didn't go")
	}
	resp := k.smsSend(coretest.Staff, uuid(), map[string]any{"contact_id": w.Avery, "matter_id": w.Matter, "body": "Please sign", "kind": "link_notice"})
	e, _ := resp["error"].(map[string]any)
	if errCode(resp) != "quiet_hours" || e["message_id"] == nil || e["send_at"] == nil {
		t.Fatalf("sms.send.v1 in quiet hours: %v", resp)
	}
	k.clock.Set(time.Date(n.Year(), n.Month(), n.Day()+1, 8, 1, 0, 0, loc))
	k.tick()
	if len(k.fakes[providerA].Sends()) != 2 {
		t.Fatal("the waiting sms.send.v1 text didn't go at 8:00 AM")
	}
}

// Texting off refuses every send with a plain reason.
func TestTextingOff(t *testing.T) {
	k, w := setup(t)
	k.settings(map[string]any{"texting_on": false})
	r := k.do(coretest.Staff, "POST", "/api/matters/"+w.Matter+"/send", map[string]any{"contact_id": w.Avery, "body": "x"})
	if r.Code != http.StatusConflict || !strings.Contains(r.Body, "texting_off") {
		t.Fatalf("texting off: %d %s", r.Code, r.Body)
	}
	if code := errCode(k.smsSend(coretest.Staff, uuid(), map[string]any{"contact_id": w.Avery, "matter_id": w.Matter, "body": "x", "kind": "message"})); code != "texting_off" {
		t.Fatalf("sms.send.v1 texting off: %s", code)
	}
}

// PRD 8.11 and item 1 of Patrick's December 9, 2026 direction: a matter's texts are never
// released, whether the matter is live or the core no longer finds it. Updated from the
// old release-by-matter test: that path is gone, so every release by matter is refused.
func TestReleaseMatter(t *testing.T) {
	k, w := setup(t)
	k.received(providerA, "a-in-rel", averyNumber, "hello")
	if r := k.do(coretest.Staff, "POST", "/api/release", map[string]any{"matter_id": w.Matter}); r.Code != http.StatusForbidden {
		t.Fatalf("staff release: %d", r.Code)
	}
	if r := k.do(coretest.Admin, "POST", "/api/release", map[string]any{"matter_id": w.Matter}); r.Code != http.StatusConflict || !strings.Contains(r.Body, "kept_as_record") {
		t.Fatalf("live matter release: %d %s", r.Code, r.Body)
	}
	k.future.goneMatter(w.Matter)
	if r := k.do(coretest.Admin, "POST", "/api/release", map[string]any{"matter_id": w.Matter}); r.Code != http.StatusConflict || !strings.Contains(r.Body, "kept_as_record") {
		t.Fatalf("release of a matter the core doesn't find: %d %s", r.Code, r.Body)
	}
	if k.count(`SELECT COUNT(*) FROM conversations WHERE matter_id=$1`, w.Matter) != 1 || k.count(`SELECT COUNT(*) FROM messages`) != 1 {
		t.Fatal("the matter's texts were released")
	}
}

// The OpenAPI document lists every action endpoint.
func TestOpenAPIListsEveryAction(t *testing.T) {
	k, _ := setup(t)
	var doc struct {
		Paths map[string]map[string]any `json:"paths"`
	}
	k.decode(k.want(k.do(coretest.Staff, "GET", "/api/openapi.json", nil), http.StatusOK), &doc)
	for _, p := range []string{"/api/conversations", "/api/conversations/{id}/send", "/api/conversations/{id}/link", "/api/consent", "/api/settings", "/api/numbers/refresh", "/api/release", "/api/usage",
		"/api/conversations/{id}/matter-choices", "/api/conversations/{id}/assign-matter", "/api/conversations/{id}/delete"} {
		if _, ok := doc.Paths[p]; !ok {
			t.Errorf("openapi lacks %s", p)
		}
	}
}
