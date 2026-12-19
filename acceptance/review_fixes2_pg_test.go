package acceptance

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/CharitonMedia/togavsu/pkg/modulekit/coretest"
)

// Regression tests for the second review of the Texting module. Each names the PRD
// acceptance criterion or section it guards.

func okResult(resp map[string]any) (map[string]any, bool) {
	ok, _ := resp["ok"].(bool)
	res, _ := resp["result"].(map[string]any)
	return res, ok
}

func errField(resp map[string]any, key string) string {
	e, _ := resp["error"].(map[string]any)
	v, _ := e[key].(string)
	return v
}

func bodiesWith(f *fakeProvider, text string) int {
	n := 0
	for _, s := range f.Sends() {
		if strings.Contains(s.Body, text) {
			n++
		}
	}
	return n
}

// PRD 8.3 sms.send.v1 and the contracts' request_id rule (MOD-TXT-04 covers the
// refusals): a send the provider doesn't take answers unavailable, never success; the
// retry with the same request_id sends that same text, and the provider gets at most one
// text per success, even when its first answer was lost after it took the text.
func TestPRD83SmsSendRetryAfterProviderFailure(t *testing.T) {
	k, w := setup(t)
	k.settings(map[string]any{"require_consent": false})
	f := k.fakes[providerA]
	in := map[string]any{"contact_id": w.Avery, "matter_id": w.Matter, "body": "Please sign the engagement letter", "kind": "link_notice"}

	f.failSends(1)
	req := uuid()
	first := k.smsSend(coretest.Staff, req, in)
	if errCode(first) != "unavailable" || errField(first, "message_id") == "" {
		t.Fatalf("first answer with the provider down: %v", first)
	}
	if len(f.Sends()) != 0 {
		t.Fatalf("sends while the provider was down: %+v", f.Sends())
	}
	again := k.smsSend(coretest.Staff, req, in)
	res, ok := okResult(again)
	if !ok || res["status"] != "queued" || res["message_id"] != errField(first, "message_id") {
		t.Fatalf("retry answer: %v", again)
	}
	if n := bodiesWith(f, "Please sign"); n != 1 {
		t.Fatalf("%d texts reached the provider, want 1", n)
	}
	third := k.smsSend(coretest.Staff, req, in)
	if res3, ok := okResult(third); !ok || res3["message_id"] != res["message_id"] || bodiesWith(f, "Please sign") != 1 {
		t.Fatalf("a third call with the same request_id: %v, sends %+v", third, f.Sends())
	}
	if k.count(`SELECT COUNT(*) FROM messages WHERE request_key LIKE 'contract:%'`) != 1 {
		t.Fatal("the retry stored a second message")
	}

	// The provider took the text but its answer was lost: the retry gets the provider's
	// first answer and nothing goes twice.
	f.loseAnswers(1)
	req2 := uuid()
	in2 := map[string]any{"contact_id": w.Avery, "matter_id": w.Matter, "body": "Your plan is ready", "kind": "link_notice"}
	if code := errCode(k.smsSend(coretest.Staff, req2, in2)); code != "unavailable" {
		t.Fatalf("lost answer: %s", code)
	}
	if res, ok := okResult(k.smsSend(coretest.Staff, req2, in2)); !ok || res["status"] != "queued" {
		t.Fatalf("retry after a lost answer: %v", res)
	}
	if n := bodiesWith(f, "Your plan is ready"); n != 1 {
		t.Fatalf("%d texts reached the provider after a lost answer, want 1", n)
	}
}

// MOD-TXT-04 with PRD 8.3: a send that failed and whose number then texted STOP answers
// opted_out on every retry with the same request_id, never success, and never goes.
func TestModTxt04SmsSendRetryAfterOptOutIsRefused(t *testing.T) {
	k, w := setup(t)
	k.settings(map[string]any{"require_consent": false})
	f := k.fakes[providerA]
	in := map[string]any{"contact_id": w.Avery, "matter_id": w.Matter, "body": "Please sign the engagement letter", "kind": "link_notice"}
	f.failSends(1)
	req := uuid()
	if code := errCode(k.smsSend(coretest.Staff, req, in)); code != "unavailable" {
		t.Fatalf("first answer: %s", code)
	}
	k.received(providerA, "a-in-stop-after-fail", averyNumber, "STOP")
	for i := 0; i < 2; i++ {
		resp := k.smsSend(coretest.Staff, req, in)
		if _, ok := okResult(resp); ok || errCode(resp) != "opted_out" {
			t.Fatalf("retry %d after STOP: %v", i+1, resp)
		}
	}
	if bodiesWith(f, "Please sign") != 0 {
		t.Fatal("the failed text went after the number opted out")
	}
	if got := k.str(`SELECT status||':'||COALESCE(error_code,'') FROM messages WHERE request_key LIKE 'contract:%'`); got != "cancelled:opted_out" {
		t.Fatalf("message %s, want cancelled:opted_out", got)
	}
}

// MOD-TXT-04 and PRD 8.6: a provider outage while stop_reply goes keeps the reply owed;
// the opt-out stands at once and the retried delivery sends stop_reply exactly once.
func TestModTxt04StopReplyOwedThroughProviderOutage(t *testing.T) {
	k, _ := setup(t)
	k.want(k.consent(coretest.Staff, averyNumber), http.StatusOK)
	f := k.fakes[providerA]
	f.failSends(1)
	k.received(providerA, "a-in-outage-stop", averyNumber, "STOP")
	if got := k.str(`SELECT state FROM consent WHERE e164=$1`, averyNumber); got != "opted_out" {
		t.Fatalf("consent %s, want opted_out", got)
	}
	if len(f.Sends()) != 0 || k.pendingInbox() != 1 {
		t.Fatalf("during the outage: sends %+v, pending %d", f.Sends(), k.pendingInbox())
	}
	if owed := k.str(`SELECT reply_owed FROM messages WHERE direction='in'`); owed != "stop" {
		t.Fatalf("reply_owed %q during the outage, want stop", owed)
	}
	k.tick()
	k.tick()
	if n := stopReplies(f); n != 1 || len(f.Sends()) != 1 {
		t.Fatalf("stop replies %d, sends %+v", n, f.Sends())
	}
	if k.count(`SELECT COUNT(*) FROM messages WHERE kind='auto_reply'`) != 1 || k.pendingInbox() != 0 {
		t.Fatal("the reply was written twice or the delivery is still pending")
	}
	if owed := k.str(`SELECT reply_owed FROM messages WHERE direction='in'`); owed != "" {
		t.Fatalf("reply_owed %q after the reply went", owed)
	}
}

// MOD-TXT-10: release by file_id reads the file and its matter with the admin's own
// context first. An admin is never walled off from a matter (the core's owner decision of
// Dec 11, 2026), so a walled matter's file reads, and a file a text on a matter holds is
// still kept as a record.
func TestModTxt10FileReleaseNeedsFileAccess(t *testing.T) {
	k, w := setup(t)
	k.received(providerA, "a-in-file-release", averyNumber, "Here's the lease")
	msg := k.str(`SELECT id FROM messages WHERE direction='in'`)
	walledFile := k.file(w.Matter, "Lease photo.jpg", true)
	if _, err := k.mdb().Exec(`INSERT INTO media(id,created_at,updated_at,message_id,direction,file_id,state) VALUES('media-walled',now(),now(),$1,'in',$2,'filed')`, msg, walledFile); err != nil {
		t.Fatal(err)
	}
	k.Wall(w.Matter, k.Attorney)
	if r := k.do(coretest.Admin, "POST", "/api/release", map[string]any{"file_id": walledFile}); r.Code != http.StatusConflict || !strings.Contains(r.Body, "kept_as_record") {
		t.Fatalf("walled matter file release: %d %s", r.Code, r.Body)
	}
	if got := k.str(`SELECT COALESCE(file_id,'')||':'||state FROM media WHERE id='media-walled'`); got != walledFile+":filed" {
		t.Fatalf("media after a refused release: %s", got)
	}
	if r := k.do(coretest.Admin, "POST", "/api/release", map[string]any{"file_id": "00000000-0000-4000-8000-000000000000"}); r.Code != http.StatusNotFound {
		t.Fatalf("unknown file release: %d %s", r.Code, r.Body)
	}

	// Updated for item 1 of the December 9, 2026 direction: a file held by a text on a
	// matter is kept as part of the record, so even an admin who can read it can't release
	// it. Release still works for a file on a conversation on no matter.
	other := k.openMatter("Sample v. Placeholder (appeal)", w.County)
	openFile := k.file(other, "Appeal notice.pdf", true)
	if _, err := k.mdb().Exec(`INSERT INTO media(id,created_at,updated_at,message_id,direction,file_id,state) VALUES('media-open',now(),now(),$1,'in',$2,'filed')`, msg, openFile); err != nil {
		t.Fatal(err)
	}
	if r := k.do(coretest.Admin, "POST", "/api/release", map[string]any{"file_id": openFile}); r.Code != http.StatusConflict || !strings.Contains(r.Body, "kept_as_record") {
		t.Fatalf("release of a file on a matter's text: %d %s", r.Code, r.Body)
	}
	if got := k.str(`SELECT COALESCE(file_id,'')||':'||state FROM media WHERE id='media-open'`); got != openFile+":filed" {
		t.Fatalf("media after a refused release: %s", got)
	}
	k.received(providerA, "a-in-file-release-2", strangerNum, "Who is this")
	spam := k.str(`SELECT m.id FROM messages m JOIN conversations c ON c.id=m.conversation_id WHERE c.outside_e164=$1`, strangerNum)
	looseFile := k.file(other, "Unclaimed photo.jpg", true)
	if _, err := k.mdb().Exec(`INSERT INTO media(id,created_at,updated_at,message_id,direction,file_id,state) VALUES('media-loose',now(),now(),$1,'in',$2,'filed')`, spam, looseFile); err != nil {
		t.Fatal(err)
	}
	k.want(k.do(coretest.Admin, "POST", "/api/release", map[string]any{"file_id": looseFile}), http.StatusOK)
	if got := k.str(`SELECT COALESCE(file_id,'')||':'||state FROM media WHERE id='media-loose'`); got != ":released" {
		t.Fatalf("media on no matter after release: %s", got)
	}
}

// MOD-TXT-02 and PRD 8.4: a conversation marked not client business, with no matter,
// opens again on the matter when a text is filed there, so it isn't hidden. Updated for
// item 1 of the December 9, 2026 direction: the number now belongs to a contact with no
// matter, because a conversation already on a matter can't be marked not client business
// (its texts are records there), which the test also checks.
func TestModTxt02NotClientConversationOpensOnMatterSend(t *testing.T) {
	k, w := setup(t)
	k.received(providerA, "a-in-linked", averyNumber, "About my case")
	if r := k.do(coretest.Staff, "POST", "/api/conversations/"+k.convFor(averyNumber)+"/not-client", map[string]any{}); r.Code != http.StatusConflict || !strings.Contains(r.Body, "kept_as_record") {
		t.Fatalf("not-client on a conversation on a matter: %d %s", r.Code, r.Body)
	}
	if got := k.str(`SELECT state||':'||COALESCE(matter_id,'') FROM conversations WHERE id=$1`, k.convFor(averyNumber)); got != "open:"+w.Matter {
		t.Fatalf("linked conversation after a refused not-client: %s", got)
	}
	riley2 := k.contact("Riley", "Placeholder", strangerNum)
	k.received(providerA, "a-in-not-client", strangerNum, "Wrong number?")
	conv := k.convFor(strangerNum)
	k.want(k.do(coretest.Staff, "POST", "/api/conversations/"+conv+"/not-client", map[string]any{}), http.StatusOK)
	if got := k.str(`SELECT state||':'||COALESCE(matter_id,'') FROM conversations WHERE id=$1`, conv); got != "not_client:" {
		t.Fatalf("after not-client: %s", got)
	}
	k.party(w.Matter, riley2, "opposing party")
	k.want(k.consent(coretest.Staff, strangerNum), http.StatusOK)
	k.want(k.do(coretest.Staff, "POST", "/api/matters/"+w.Matter+"/send", map[string]any{"contact_id": riley2, "body": "Following up on your case"}), http.StatusOK)
	if got := k.str(`SELECT state||':'||COALESCE(matter_id,'') FROM conversations WHERE id=$1`, conv); got != "open:"+w.Matter {
		t.Fatalf("after a matter send: %s, want open on the matter", got)
	}
	if !hasConv(k.convs(coretest.Staff, ""), conv) {
		t.Fatal("the conversation isn't listed after the text was filed on the matter")
	}
}

// MOD-TXT-03: Record consent leaves held staff texts held while texting is off, and
// sends them once texting is on and consent is recorded again.
func TestModTxt03HeldTextsStayHeldWhileTextingOff(t *testing.T) {
	k, w := setup(t)
	var res struct {
		MessageID string `json:"message_id"`
		Status    string `json:"status"`
	}
	k.decode(k.want(k.do(coretest.Staff, "POST", "/api/matters/"+w.Matter+"/send", map[string]any{"contact_id": w.Avery, "body": "Your hearing is set."}), http.StatusOK), &res)
	if res.Status != "held" {
		t.Fatalf("status %s, want held", res.Status)
	}
	k.settings(map[string]any{"texting_on": false})
	var rec struct {
		Released int `json:"released"`
	}
	k.decode(k.want(k.consent(coretest.Staff, averyNumber), http.StatusOK), &rec)
	if rec.Released != 0 || len(k.fakes[providerA].Sends()) != 0 {
		t.Fatalf("texting off: released %d, sends %+v", rec.Released, k.fakes[providerA].Sends())
	}
	if got := k.str(`SELECT status FROM messages WHERE id=$1`, res.MessageID); got != "held" {
		t.Fatalf("status %s while texting is off, want held", got)
	}
	k.settings(map[string]any{"texting_on": true})
	k.decode(k.want(k.consent(coretest.Staff, averyNumber), http.StatusOK), &rec)
	if rec.Released != 1 || len(k.fakes[providerA].Sends()) != 1 {
		t.Fatalf("texting on: released %d, sends %+v", rec.Released, k.fakes[providerA].Sends())
	}
}

// PRD 8.11, item 1: the docs say texts on a matter are kept as records and never
// deleted, and nothing lists release by matter as pending any more. Replaces the test
// that documented release by matter as waiting on a core signal.
func TestPRD811TextsKeptAsRecordsDocumented(t *testing.T) {
	read := func(p string) string {
		b, err := os.ReadFile(filepath.Join("..", p))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	if p := read("package/pending.yaml"); strings.Contains(p, "matter_release") || strings.Contains(p, "scope: files:share") {
		t.Fatal("package/pending.yaml still lists matter release or the files:share scope")
	}
	spec := read("docs/SPEC.md")
	for _, want := range []string{"**Texts on a matter are never deleted.**", "**Spam on no matter.**", "**Assign to matter.**", "**Every text is filed as a record file.**", "**When a text is filed.**", "**Filing never loses a text.**", "**No duplicates.**"} {
		if !strings.Contains(spec, want) {
			t.Fatalf("SPEC.md 8.11 lacks %s", want)
		}
	}
	if strings.Contains(spec, "Release by matter.") || !strings.Contains(read("README.md"), "Texts on a matter are never deleted") {
		t.Fatal("SPEC.md or README still describes release by matter")
	}
	routes := read("routes.go")
	if !strings.Contains(routes, "release by matter_id, or of a file a text on a matter holds, is always refused") {
		t.Fatal("the release route doesn't say release by matter is refused")
	}
}

// MOD-TXT-06: the reminder_event_kinds help tells the admin to list only kinds the client
// can see in the portal, since each reminder texts the event to the client.
func TestModTxt06ReminderKindsHelpSaysClientVisible(t *testing.T) {
	k, _ := setup(t)
	var out struct {
		Data []struct {
			Key  string `json:"key"`
			Help string `json:"help"`
		} `json:"data"`
	}
	k.decode(k.want(k.do(coretest.Admin, "GET", "/api/settings", nil), http.StatusOK), &out)
	for _, row := range out.Data {
		if row.Key == "reminder_event_kinds" {
			if !strings.Contains(row.Help, "only kinds the client can see in the client portal") {
				t.Fatalf("reminder_event_kinds help: %q", row.Help)
			}
			return
		}
	}
	t.Fatal("no reminder_event_kinds setting")
}
