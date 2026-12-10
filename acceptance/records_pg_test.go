package acceptance

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	texting "github.com/CharitonMedia/togavsu-texting"
	"github.com/CharitonMedia/togavsu/pkg/modulekit/coretest"
)

// Tests for Patrick's direction of December 9, 2026 (PRD 8.11 as updated): texts on a
// matter are never deleted (item 1), spam on no matter can be deleted by hand and after
// unlinked_text_days (item 2), a conversation on no matter has Assign to matter (item 3),
// and every text on a matter is filed in full as a core record file (item 4).

type coreFileJSON struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Origin   string `json:"origin"`
	Record   bool   `json:"record"`
	MatterID string `json:"matter_id"`
}

// matterFiles lists the core files on a matter as who sees them.
func (k *kit) matterFiles(who *coretest.User, matter string) []coreFileJSON {
	k.t.Helper()
	var out struct {
		Data []coreFileJSON `json:"data"`
	}
	k.decode(k.want(who.Do("GET", "/api/v1/files?limit=100&matter_id="+url.QueryEscape(matter), nil), http.StatusOK), &out)
	return out.Data
}

// records are the matter's files whose names start with prefix.
func (k *kit) records(who *coretest.User, matter, prefix string) []coreFileJSON {
	k.t.Helper()
	out := []coreFileJSON{}
	for _, f := range k.matterFiles(who, matter) {
		if strings.HasPrefix(f.Name, prefix) {
			out = append(out, f)
		}
	}
	return out
}

// fileText downloads a core file's current version as who.
func (k *kit) fileText(who *coretest.User, id string) string {
	k.t.Helper()
	var vs struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	k.decode(k.want(who.Do("GET", "/api/v1/files/"+id+"/versions", nil), http.StatusOK), &vs)
	if len(vs.Data) != 1 {
		k.t.Fatalf("file %s has %d versions, want 1", id, len(vs.Data))
	}
	return k.want(who.Do("GET", "/api/v1/files/"+id+"/versions/"+vs.Data[0].ID+"/download", nil), http.StatusOK).Body
}

// follow opens a GET form, or a link, on a Texting page as who.
func (k *kit) follow(who string, href string) (coretest.Resp, []htmlForm) {
	k.t.Helper()
	r := k.want(k.As(who).Do(http.MethodGet, strings.ReplaceAll(href, "&amp;", "&"), nil), http.StatusOK)
	return r, forms(k.t, r.Body)
}

func getForm(t *testing.T, fs []htmlForm, path string, field string) htmlForm {
	t.Helper()
	for _, f := range fs {
		if strings.ToLower(f.Method) == "get" && strings.HasSuffix(f.Action, path) {
			if _, ok := f.Fields[field]; ok {
				return f
			}
		}
	}
	t.Fatalf("no get form to %s with %s", path, field)
	return htmlForm{}
}

func (k *kit) openGet(who string, f htmlForm) (coretest.Resp, []htmlForm) {
	k.t.Helper()
	if f.Fields.Get("context") == "" {
		k.t.Fatalf("get form %s lacks its context field", f.Action)
	}
	return k.follow(who, f.Action+"?"+f.Fields.Encode())
}

// hrefWith finds the link on a page whose address holds part.
func hrefWith(t *testing.T, page, part string) string {
	t.Helper()
	for _, chunk := range strings.Split(page, `href="`)[1:] {
		h := chunk[:strings.Index(chunk, `"`)]
		if strings.Contains(h, part) {
			return h
		}
	}
	t.Fatalf("no link with %s", part)
	return ""
}

func countName(fs []coreFileJSON, name string) int {
	n := 0
	for _, f := range fs {
		if f.Name == name {
			n++
		}
	}
	return n
}

// Item 4, MOD-TXT-01 and MOD-TXT-08: a received text on a matter is filed at once as one
// record file holding the header, the full body, its picture by core name, and the
// carrier's transmission record with its signature header and payload. The conversation
// shows Filed on the matter with a link.
func TestItem4ReceivedTextFiledAsRecord(t *testing.T) {
	k, w := setup(t)
	k.fakes[providerA].media["rec-pic"] = []byte("\xff\xd8\xff synthetic picture")
	body := "Here's the photo of the dent.\nSecond line, kept exactly."
	k.received(providerA, "a-in-rec-1", averyNumber, body, "rec-pic")
	texts := k.records(k.Admin, w.Matter, "Text from Avery Sample ")
	if len(texts) != 1 || !texts[0].Record || texts[0].Origin != "received" || !strings.HasSuffix(texts[0].Name, ".txt") {
		t.Fatalf("text records %+v", texts)
	}
	content := k.fileText(k.Admin, texts[0].ID)
	pics := []coreFileJSON{}
	for _, f := range k.matterFiles(k.Admin, w.Matter) {
		if !strings.HasSuffix(f.Name, ".txt") {
			pics = append(pics, f)
		}
	}
	if len(pics) != 1 || !pics[0].Record {
		t.Fatalf("picture files %+v", pics)
	}
	for _, want := range []string{
		"Direction: received", "Matter: " + w.MatterNumber, "Contact: Avery Sample", "(" + averyNumber + ")", "(" + firmNumberA + "), firm number labeled \"Main line\"",
		"America/Chicago", "UTC", "Provider module: " + providerA, "Provider message id: a-in-rec-1",
		"=== start of message ===\n" + body + "\n=== end of message ===",
		"Picture filed on the matter as \"" + pics[0].Name + "\"", "Togavsu file id " + pics[0].ID,
		"Transmission record", "Source: webhook", "Carrier signature verified by the provider on the original bytes: yes",
		"telnyx-signature-ed25519: " + carrierSig, "telnyx-timestamp: ", `"event_type":"message.received"`, `"text":"Here's the photo`,
		"SHA-256 of the original bytes (payload_sha256): ", "Values the provider removed (redacted): none",
		"it matches payload_sha256, so these are the carrier's bytes exactly", "=== start of carrier record ===\n{", "=== end of carrier record ===",
	} {
		if !strings.Contains(content, want) {
			t.Fatalf("record lacks %q:\n%s", want, content)
		}
	}
	page, _ := k.page(coretest.Staff, "/conversations/"+k.convFor(averyNumber))
	if !strings.Contains(page.Body, "Filed on the matter") || !strings.Contains(page.Body, `href="/files/`+texts[0].ID+`"`) || strings.Contains(page.Body, "Delete as spam") {
		t.Fatalf("conversation page: %s", page.Body)
	}
	// The same delivery again files nothing more.
	k.tick()
	if n := len(k.records(k.Admin, w.Matter, "Text from Avery Sample ")); n != 1 {
		t.Fatalf("%d text records after another pass, want 1", n)
	}
	// Item 5: the timeline line stays the first 140 characters.
	if k.timeline(w.Matter, "texting.message_in") != 1 {
		t.Fatal("no timeline event for the received text")
	}
}

// Item 1: a text on a matter can't be deleted by any route: no delete link on the page,
// the delete page and endpoint refuse, the spam sweep passes it by, a later provider event
// only adds a status, and a matter delete, close or archive event, a file trash event or
// a release keeps it.
func TestItem1LinkedTextNeverDeleted(t *testing.T) {
	k, w := setup(t)
	k.received(providerA, "a-in-keep", averyNumber, "This is a threat I will unsend later")
	conv := k.convFor(averyNumber)
	msg := k.str(`SELECT id FROM messages WHERE conversation_id=$1`, conv)
	kept := func(why string) {
		t.Helper()
		if k.count(`SELECT COUNT(*) FROM messages WHERE id=$1 AND body='This is a threat I will unsend later'`, msg) != 1 ||
			k.count(`SELECT COUNT(*) FROM carrier_records WHERE message_id=$1`, msg) != 1 {
			t.Fatalf("the text on the matter is gone or changed after %s", why)
		}
	}
	if r := k.do(coretest.Admin, "GET", "/conversations/"+conv+"/delete?message_id="+msg, nil); r.Code != http.StatusConflict || !strings.Contains(r.Body, "kept as records") {
		t.Fatalf("delete page on a matter: %d %s", r.Code, r.Body)
	}
	for _, in := range []map[string]any{{"message_id": msg, "confirm": true}, {"confirm": true}} {
		if r := k.do(coretest.Admin, "POST", "/api/conversations/"+conv+"/delete", in); r.Code != http.StatusConflict || !strings.Contains(r.Body, "kept_as_record") {
			t.Fatalf("delete on a matter: %d %s", r.Code, r.Body)
		}
	}
	// A form post as a browser would make it, aimed at the linked conversation, is refused too.
	staff := k.As(coretest.Staff)
	tok := k.ctx(coretest.Staff, "")
	fake := htmlForm{Action: at("/api/conversations/"+conv+"/delete", tok), Method: "post", Fields: url.Values{
		"csrf": {k.csrfFor(staff, tok)}, "context": {tok}, "message_id": {msg}, "confirm": {"true"}, "request_key": {"k1"}}}
	if r := k.submit(staff, fake); r.Code != http.StatusConflict || strings.HasPrefix(strings.TrimSpace(r.Body), "{") {
		t.Fatalf("form delete on a matter: %d %s", r.Code, r.Body)
	}
	kept("the delete routes")
	// Moving it to another matter is refused: its texts are records where they are.
	other := k.openMatter("Sample v. Placeholder (appeal)", w.County)
	if r := k.do(coretest.Admin, "POST", "/api/conversations/"+conv+"/assign-matter", map[string]any{"matter_id": other}); r.Code != http.StatusConflict {
		t.Fatalf("moving a linked conversation: %d %s", r.Code, r.Body)
	}
	if r := k.do(coretest.Staff, "POST", "/api/conversations/"+conv+"/not-client", map[string]any{}); r.Code != http.StatusConflict {
		t.Fatalf("not-client on a linked conversation: %d %s", r.Code, r.Body)
	}
	k.coreEvent("matter.deleted", "matter", w.Matter, w.Matter)
	k.coreEvent("matter.closed", "matter", w.Matter, w.Matter)
	k.coreEvent("matter.archived", "matter", w.Matter, w.Matter)
	rec := k.str(`SELECT file_id FROM record_files WHERE message_id=$1 AND seq=0`, msg)
	k.coreEvent("file.trashed", "file", rec, w.Matter)
	kept("matter and file events")
	k.future.goneMatter(w.Matter)
	k.want(k.do(coretest.Admin, "POST", "/api/release", map[string]any{"matter_id": w.Matter}), http.StatusConflict)
	if r := k.do(coretest.Admin, "POST", "/api/release", map[string]any{"file_id": rec}); r.Code == http.StatusOK {
		t.Fatalf("release of the record file: %s", r.Body)
	}
	kept("a release")
	k.clock.Set(time.Now().AddDate(0, 0, 400))
	k.tick()
	kept("the spam sweep a year on")
	if k.count(`SELECT COUNT(*) FROM conversations WHERE id=$1 AND matter_id=$2`, conv, w.Matter) != 1 {
		t.Fatal("the conversation left its matter")
	}
}

// Item 1: a provider event for a sent text on a matter adds to its status history and
// never removes or rewrites the text.
func TestItem1ProviderEventOnlyAddsStatus(t *testing.T) {
	k, w := setup(t)
	k.want(k.consent(coretest.Staff, averyNumber), http.StatusOK)
	var res struct {
		MessageID string `json:"message_id"`
	}
	k.decode(k.want(k.do(coretest.Staff, "POST", "/api/matters/"+w.Matter+"/send", map[string]any{"contact_id": w.Avery, "body": "Your hearing is Monday."}), http.StatusOK), &res)
	pmid := k.str(`SELECT provider_message_id FROM messages WHERE id=$1`, res.MessageID)
	k.status(providerA, pmid, "failed", map[string]any{"error_code": "40008", "error_text": "Undeliverable"})
	k.status(providerA, pmid, "delivered", nil)
	if k.count(`SELECT COUNT(*) FROM messages WHERE id=$1 AND body='Your hearing is Monday.'`, res.MessageID) != 1 {
		t.Fatal("a provider event removed or changed the sent text")
	}
	if n := k.count(`SELECT COUNT(*) FROM status_events WHERE message_id=$1`, res.MessageID); n != 3 {
		t.Fatalf("%d statuses kept, want the send answer and both events", n)
	}
}

// Item 2: on a conversation on no matter staff delete one text, then the whole
// conversation, from the plain confirmation pages, posting exactly the forms' fields.
// Consent stays.
func TestItem2SpamDeleteOnNoMatterAsBrowser(t *testing.T) {
	k, _ := setup(t)
	f := k.fakes[providerA]
	f.media["spam-pic"] = []byte("\xff\xd8\xff synthetic spam picture")
	k.received(providerA, "a-in-spam-1", strangerNum, "WIN A PRIZE", "spam-pic")
	k.received(providerA, "a-in-spam-2", strangerNum, "Claim it now")
	conv := k.convFor(strangerNum)
	first := k.str(`SELECT id FROM messages WHERE provider_message_id='a-in-spam-1'`)
	if k.count(`SELECT COUNT(*) FROM media WHERE message_id=$1 AND state='staged'`, first) != 1 {
		t.Fatal("the spam picture isn't staged")
	}
	k.want(k.consent(coretest.Staff, strangerNum), http.StatusOK)
	page, _ := k.page(coretest.Staff, "/conversations/"+conv)
	if !strings.Contains(page.Body, "Assign to matter") || !strings.Contains(page.Body, "Delete the whole conversation as spam") {
		t.Fatalf("thread page on no matter: %s", page.Body)
	}
	confirm, fs := k.follow(coretest.Staff, hrefWith(t, page.Body, "/delete?message_id="+first))
	if !strings.Contains(confirm.Body, "WIN A PRIZE") || !strings.Contains(confirm.Body, "be undone") {
		t.Fatalf("confirm page: %s", confirm.Body)
	}
	df := findForm(t, fs, "/api/conversations/"+conv+"/delete")
	if df.Fields.Get("message_id") != first || df.Fields.Get("confirm") != "true" || df.Fields.Get("request_key") == "" {
		t.Fatalf("delete form fields %v", df.Fields)
	}
	staff := k.As(coretest.Staff)
	plainResult(t, k.submit(staff, df), "The text and its pictures are deleted")
	// The back button and a second press answer as done.
	plainResult(t, k.submit(staff, df), "already deleted")
	if k.count(`SELECT COUNT(*) FROM messages WHERE id=$1`, first) != 0 || k.count(`SELECT COUNT(*) FROM media WHERE message_id=$1`, first) != 0 ||
		k.count(`SELECT COUNT(*) FROM messages WHERE conversation_id=$1`, conv) != 1 {
		t.Fatal("the one spam text wasn't deleted alone")
	}
	if r := k.do(coretest.Staff, "POST", "/api/conversations/"+conv+"/delete", map[string]any{}); r.Code != http.StatusUnprocessableEntity {
		t.Fatalf("delete with no confirm: %d %s", r.Code, r.Body)
	}
	page, _ = k.page(coretest.Staff, "/conversations/"+conv)
	_, fs = k.follow(coretest.Staff, hrefWith(t, page.Body, "/conversations/"+conv+"/delete?context="))
	cf := findForm(t, fs, "/api/conversations/"+conv+"/delete")
	if cf.Fields.Has("message_id") {
		t.Fatal("the whole-conversation form names a message")
	}
	plainResult(t, k.submit(staff, cf), "The conversation is deleted with 1 text")
	plainResult(t, k.submit(staff, cf), "already deleted")
	if k.count(`SELECT COUNT(*) FROM conversations WHERE id=$1`, conv) != 0 || k.count(`SELECT COUNT(*) FROM messages WHERE conversation_id=$1`, conv) != 0 {
		t.Fatal("the spam conversation wasn't deleted")
	}
	if k.count(`SELECT COUNT(*) FROM consent WHERE e164=$1`, strangerNum) != 1 {
		t.Fatal("consent went with the spam")
	}
}

// Item 2: spam delete is refused once the conversation is linked, even from a delete page
// opened before the link (a stale form).
func TestItem2SpamDeleteRefusedOnceLinked(t *testing.T) {
	k, w := setup(t)
	k.received(providerA, "a-in-late-link", strangerNum, "It's Riley, new number")
	conv := k.convFor(strangerNum)
	page, _ := k.page(coretest.Staff, "/conversations/"+conv)
	_, fs := k.follow(coretest.Staff, hrefWith(t, page.Body, "/conversations/"+conv+"/delete?context="))
	stale := findForm(t, fs, "/api/conversations/"+conv+"/delete")
	k.want(k.do(coretest.Staff, "POST", "/api/conversations/"+conv+"/assign-matter", map[string]any{"matter_id": w.Matter, "contact_id": w.Riley}), http.StatusOK)
	if r := k.submit(k.As(coretest.Staff), stale); r.Code != http.StatusConflict || !strings.Contains(r.Body, "kept as records") {
		t.Fatalf("stale delete form after the link: %d %s", r.Code, r.Body)
	}
	if k.count(`SELECT COUNT(*) FROM messages WHERE conversation_id=$1`, conv) != 1 {
		t.Fatal("the linked text was deleted")
	}
	if len(k.records(k.Admin, w.Matter, "Text from Riley Placeholder ")) != 1 {
		t.Fatal("the assigned text wasn't filed")
	}
}

// spamNum is a second synthetic number with no contact.
const spamNum = "+15555550188"

// Item 2: the spam sweep deletes only texts on no matter older than unlinked_text_days,
// with their staged pictures, and never a text on a matter, however old.
func TestItem2SweepDeletesOldUnlinkedOnly(t *testing.T) {
	k, w := setup(t)
	f := k.fakes[providerA]
	f.media["old-pic"] = []byte("\xff\xd8\xff synthetic old picture")
	k.received(providerA, "a-in-old-spam", strangerNum, "Old spam", "old-pic")
	k.received(providerA, "a-in-old-linked", averyNumber, "Old client text")
	spamConv := k.convFor(strangerNum)
	k.settings(map[string]any{"unlinked_text_days": "45", "unmatched_media_days": "90"})
	start := k.clock.Now()
	k.clock.Set(start.AddDate(0, 0, 31))
	k.tick()
	if k.count(`SELECT COUNT(*) FROM messages WHERE conversation_id=$1`, spamConv) != 1 {
		t.Fatal("a 31-day-old text went with the setting at 45 days")
	}
	k.received(providerA, "a-in-new-spam", spamNum, "New spam")
	newConv := k.convFor(spamNum)
	k.settings(map[string]any{"unlinked_text_days": "30"})
	k.clock.Set(start.AddDate(0, 0, 32))
	k.tick()
	if k.count(`SELECT COUNT(*) FROM conversations WHERE id=$1`, spamConv) != 0 || k.count(`SELECT COUNT(*) FROM media m JOIN messages x ON x.id=m.message_id WHERE x.provider_message_id='a-in-old-spam'`) != 0 {
		t.Fatal("the old spam and its staged picture weren't deleted")
	}
	if k.count(`SELECT COUNT(*) FROM messages WHERE conversation_id=$1`, newConv) != 1 {
		t.Fatal("a new text on no matter was deleted")
	}
	if k.count(`SELECT COUNT(*) FROM messages WHERE provider_message_id='a-in-old-linked'`) != 1 {
		t.Fatal("an old text on a matter was deleted")
	}
	// A year on, the text on the matter and its record are still there.
	k.clock.Set(start.AddDate(1, 0, 0))
	k.tick()
	if k.count(`SELECT COUNT(*) FROM messages WHERE provider_message_id='a-in-old-linked'`) != 1 || len(k.records(k.Admin, w.Matter, "Text from Avery Sample ")) != 1 {
		t.Fatal("the text on the matter, or its record, is gone")
	}
}

// Item 3, MOD-TXT-02 and MOD-TXT-08: Assign to matter from the thread page: find the
// contact, pick their matter, and every text and picture on the conversation is filed on
// that matter as a record. Every form is posted exactly as the page renders it.
func TestItem3AssignToMatterAsBrowser(t *testing.T) {
	k, w := setup(t)
	f := k.fakes[providerA]
	f.media["assign-pic"] = []byte("\xff\xd8\xff synthetic accident photo")
	k.received(providerA, "a-in-assign-1", strangerNum, "Avery here, my work phone. Photo attached.", "assign-pic")
	k.received(providerA, "a-in-assign-2", strangerNum, "And the police report number is 4471.")
	conv := k.convFor(strangerNum)
	page, _ := k.page(coretest.Staff, "/conversations/"+conv)
	assign, fs := k.follow(coretest.Staff, hrefWith(t, page.Body, "/conversations/"+conv+"/assign-matter"))
	if !strings.Contains(assign.Body, "Assign to a matter") || !strings.Contains(assign.Body, "No contact has this number") {
		t.Fatalf("assign page: %s", assign.Body)
	}
	cq := getForm(t, fs, "/conversations/"+conv+"/assign-matter", "contact_q")
	cq.Fields.Set("contact_q", "Avery")
	found, fs := k.openGet(coretest.Staff, cq)
	if !strings.Contains(found.Body, "Avery Sample") {
		t.Fatalf("contact search: %s", found.Body)
	}
	pick := getForm(t, fs, "/conversations/"+conv+"/assign-matter", "contact_id")
	pick.Fields.Set("contact_id", w.Avery)
	matters, fs := k.openGet(coretest.Staff, pick)
	if !strings.Contains(matters.Body, "Matters for Avery Sample") {
		t.Fatalf("matters page: %s", matters.Body)
	}
	af := findForm(t, fs, "/api/conversations/"+conv+"/assign-matter")
	if af.Fields.Get("matter_id") != w.Matter || af.Fields.Get("contact_id") != w.Avery || af.Fields.Has("request_key") {
		t.Fatalf("assign form %v", af.Fields)
	}
	staff := k.As(coretest.Staff)
	plainResult(t, k.submit(staff, af), "Its texts and pictures are filed on the matter as records")
	// The back button and a second press are fine: the conversation is already there.
	plainResult(t, k.submit(staff, af), "linked to")
	if got := k.str(`SELECT COALESCE(matter_id,'')||':'||COALESCE(contact_id,'') FROM conversations WHERE id=$1`, conv); got != w.Matter+":"+w.Avery {
		t.Fatalf("conversation after assign: %s", got)
	}
	texts := k.records(k.Admin, w.Matter, "Text from Avery Sample ")
	if len(texts) != 2 {
		t.Fatalf("text records %+v", texts)
	}
	all := ""
	for _, r := range texts {
		if !r.Record {
			t.Fatalf("%s isn't a record file", r.Name)
		}
		all += k.fileText(k.Admin, r.ID)
	}
	pic := ""
	for _, fl := range k.matterFiles(k.Admin, w.Matter) {
		if !strings.HasSuffix(fl.Name, ".txt") {
			if !fl.Record {
				t.Fatalf("picture %s isn't a record file", fl.Name)
			}
			pic = fl.Name
		}
	}
	for _, want := range []string{"Avery here, my work phone. Photo attached.", "And the police report number is 4471.", "Picture filed on the matter as \"" + pic + "\"",
		"telnyx-signature-ed25519: " + carrierSig, `"text":"And the police report number is 4471."`, "From: "} {
		if !strings.Contains(all, want) {
			t.Fatalf("records lack %q:\n%s", want, all)
		}
	}
	if k.count(`SELECT COUNT(*) FROM record_files WHERE state='filed'`) != 2 {
		t.Fatal("not every text is marked filed")
	}
}

// Item 3: matter search on the assign page, and the JSON endpoints an agent uses.
func TestItem3AssignByMatterSearchAndAPI(t *testing.T) {
	k, w := setup(t)
	k.received(providerA, "a-in-search", strangerNum, "Question about the case")
	conv := k.convFor(strangerNum)
	_, fs := k.page(coretest.Staff, "/conversations/"+conv+"/assign-matter")
	q := getForm(t, fs, "/conversations/"+conv+"/assign-matter", "q")
	q.Fields.Set("q", "Sample v. Placeholder")
	res, fs := k.openGet(coretest.Staff, q)
	if !strings.Contains(res.Body, "Assign to "+w.MatterNumber) {
		t.Fatalf("matter search: %s", res.Body)
	}
	var ch struct {
		Contacts []struct{ ID, Name string }  `json:"contacts"`
		Matters  []struct{ ID, Label string } `json:"matters"`
	}
	k.decode(k.want(k.do(coretest.Staff, "GET", "/api/conversations/"+conv+"/matter-choices?contact_id="+w.Avery, nil), http.StatusOK), &ch)
	if len(ch.Matters) != 1 || ch.Matters[0].ID != w.Matter {
		t.Fatalf("matter choices %+v", ch)
	}
	var out struct {
		MatterID      string `json:"matter_id"`
		TextsFiled    int    `json:"texts_filed"`
		TextsNotFiled int    `json:"texts_not_filed"`
	}
	k.decode(k.want(k.do(coretest.Staff, "POST", "/api/conversations/"+conv+"/assign-matter", map[string]any{"matter_id": w.Matter, "request_key": "agent-1"}), http.StatusOK), &out)
	if out.MatterID != w.Matter || out.TextsFiled != 1 || out.TextsNotFiled != 0 {
		t.Fatalf("assign answer %+v", out)
	}
	if r := k.do(coretest.Staff, "GET", "/conversations/"+conv+"/assign-matter", nil); r.Code != http.StatusConflict {
		t.Fatalf("assign page on a linked conversation: %d", r.Code)
	}
	_ = fs
}

// Item 3, MOD-TXT-10: someone outside a walled matter can't find it, assign into it, or
// see its texts afterwards; someone inside the wall assigns and the records are filed
// with their context, since the core refuses the module's own token there.
func TestItem3WallsOnAssign(t *testing.T) {
	k, w := setup(t)
	sealed := k.openMatter("Sample v. Placeholder (sealed)", w.County)
	k.party(sealed, w.Avery, "client")
	k.Wall(sealed, k.Attorney)
	k.received(providerA, "a-in-walled", strangerNum, "About the sealed case")
	conv := k.convFor(strangerNum)
	res, _ := k.page(coretest.Staff, "/conversations/"+conv+"/assign-matter?q="+url.QueryEscape("sealed"))
	if strings.Contains(res.Body, "(sealed)") || !strings.Contains(res.Body, "No matter you can see matches that") {
		t.Fatalf("staff outside the wall found the sealed matter: %s", res.Body)
	}
	var ch struct {
		Matters []struct{ ID string } `json:"matters"`
		Found   []struct{ ID string } `json:"found"`
	}
	k.decode(k.want(k.do(coretest.Staff, "GET", "/api/conversations/"+conv+"/matter-choices?contact_id="+w.Avery+"&q=sealed", nil), http.StatusOK), &ch)
	for _, m := range append(ch.Matters, ch.Found...) {
		if m.ID == sealed {
			t.Fatal("matter choices offer the sealed matter to staff outside the wall")
		}
	}
	if r := k.do(coretest.Staff, "POST", "/api/conversations/"+conv+"/assign-matter", map[string]any{"matter_id": sealed}); r.Code == http.StatusOK {
		t.Fatalf("staff assign into the walled matter: %d %s", r.Code, r.Body)
	}
	if k.count(`SELECT COUNT(*) FROM conversations WHERE id=$1 AND matter_id IS NULL`, conv) != 1 {
		t.Fatal("the conversation moved")
	}
	k.want(k.do(coretest.Attorney, "POST", "/api/conversations/"+conv+"/assign-matter", map[string]any{"matter_id": sealed, "contact_id": w.Avery}), http.StatusOK)
	if r := k.do(coretest.Staff, "GET", "/api/conversations/"+conv, nil); r.Code != http.StatusNotFound {
		t.Fatalf("staff outside the wall open the conversation: %d", r.Code)
	}
	if hasConv(k.convs(coretest.Staff, ""), conv) {
		t.Fatal("staff outside the wall see the conversation")
	}
	recs := k.records(k.As(coretest.Attorney), sealed, "Text from Avery Sample ")
	if len(recs) != 1 || !strings.Contains(k.fileText(k.As(coretest.Attorney), recs[0].ID), "About the sealed case") {
		t.Fatalf("records on the sealed matter %+v", recs)
	}
	if r := k.As(coretest.Staff).Do("GET", "/api/v1/files/"+recs[0].ID, nil); r.Code == http.StatusOK {
		t.Fatal("staff outside the wall read the record file")
	}
}

// Item 4: a sent text is filed at its final status with the send answer's carrier record
// and the whole status history; a later status is filed as a separate update that names
// the first file.
func TestItem4OutboundFiledAtFinalStatus(t *testing.T) {
	k, w := setup(t)
	k.want(k.consent(coretest.Staff, averyNumber), http.StatusOK)
	var res struct {
		MessageID string `json:"message_id"`
	}
	k.decode(k.want(k.do(coretest.Staff, "POST", "/api/matters/"+w.Matter+"/send", map[string]any{"contact_id": w.Avery, "body": "Bring your lease Monday."}), http.StatusOK), &res)
	conv := k.convFor(averyNumber)
	if len(k.records(k.Admin, w.Matter, "Text to ")) != 0 {
		t.Fatal("the sent text was filed before a final status")
	}
	page, _ := k.page(coretest.Staff, "/conversations/"+conv)
	if !strings.Contains(page.Body, "Not filed yet: It") || !strings.Contains(page.Body, "reports it delivered or failed, or 24 hours after it was sent.") {
		t.Fatalf("conversation page before filing: %s", page.Body)
	}
	pmid := k.str(`SELECT provider_message_id FROM messages WHERE id=$1`, res.MessageID)
	k.status(providerA, pmid, "sent", nil)
	if len(k.records(k.Admin, w.Matter, "Text to ")) != 0 {
		t.Fatal("filed at sent, which isn't final")
	}
	k.status(providerA, pmid, "delivered", map[string]any{"cost": "0.0079", "currency": "USD", "status_at": "2026-12-09T18:04:05Z"})
	texts := k.records(k.Admin, w.Matter, "Text to Avery Sample ")
	if len(texts) != 1 || texts[0].Origin != "firm" || !texts[0].Record {
		t.Fatalf("sent text records %+v", texts)
	}
	content := k.fileText(k.Admin, texts[0].ID)
	for _, want := range []string{"Direction: sent", "Sent by: ", "(user)", "=== start of message ===\nBring your lease Monday.\n=== end of message ===",
		"1. queued", "2. sent", "3. delivered, status_at 2026-12-09T18:04:05Z", "Cost: 0.0079 USD", "Source: api_response", "x-request-id: req-" + pmid,
		`"text":"Bring your lease Monday."`, "Carrier record: carrier record 1 below.", "Carrier record: carrier record 3 below.",
		"Carrier signature verified by the provider on the original bytes: no"} {
		if !strings.Contains(content, want) {
			t.Fatalf("sent record lacks %q:\n%s", want, content)
		}
	}
	k.status(providerA, pmid, "failed", map[string]any{"error_code": "30007", "error_text": "Carrier filtered"})
	updates := k.records(k.Admin, w.Matter, "Text status update ")
	if len(updates) != 1 || !updates[0].Record {
		t.Fatalf("update records %+v", updates)
	}
	up := k.fileText(k.Admin, updates[0].ID)
	for _, want := range []string{"This adds to \"" + texts[0].Name + "\"", "Togavsu file id " + texts[0].ID + ")", "1. failed", "Error code: 30007", "Error text: Carrier filtered"} {
		if !strings.Contains(up, want) {
			t.Fatalf("update lacks %q:\n%s", want, up)
		}
	}
	page, _ = k.page(coretest.Staff, "/conversations/"+conv)
	if !strings.Contains(page.Body, `href="/files/`+texts[0].ID+`"`) || !strings.Contains(page.Body, `href="/files/`+updates[0].ID+`"`) {
		t.Fatalf("conversation page after filing: %s", page.Body)
	}
}

// Item 4: with no final status, a sent text is filed outbound_file_hours after the send.
func TestItem4OutboundFiledAfterHours(t *testing.T) {
	k, w := setup(t)
	k.settings(map[string]any{"outbound_file_hours": "6"})
	k.want(k.consent(coretest.Staff, averyNumber), http.StatusOK)
	k.want(k.do(coretest.Staff, "POST", "/api/matters/"+w.Matter+"/send", map[string]any{"contact_id": w.Avery, "body": "Call me back."}), http.StatusOK)
	start := k.clock.Now()
	k.clock.Set(start.Add(5 * time.Hour))
	k.tick()
	if len(k.records(k.Admin, w.Matter, "Text to ")) != 0 {
		t.Fatal("filed before the wait was up")
	}
	k.clock.Set(start.Add(6*time.Hour + time.Minute))
	k.tick()
	texts := k.records(k.Admin, w.Matter, "Text to Avery Sample ")
	if len(texts) != 1 || !strings.Contains(k.fileText(k.Admin, texts[0].ID), "1. queued") {
		t.Fatalf("records after the wait %+v", texts)
	}
	pmid := k.str(`SELECT provider_message_id FROM messages`)
	k.status(providerA, pmid, "delivered", nil)
	if len(k.records(k.Admin, w.Matter, "Text status update ")) != 1 {
		t.Fatal("the late delivered status wasn't filed as an update")
	}
}

// Item 4: when the core refuses or doesn't answer, the record stays queued with the
// reason shown, and is filed on the next event or the daily pass, once.
func TestItem4RefusedFilingQueuedAndRetried(t *testing.T) {
	k, w := setup(t)
	k.future.failNext("POST", "/api/v1/files", 0, 4, http.StatusServiceUnavailable)
	k.received(providerA, "a-in-refused", averyNumber, "Did you get my papers?")
	msg := k.str(`SELECT id FROM messages WHERE provider_message_id='a-in-refused'`)
	if got := k.str(`SELECT state FROM record_files WHERE message_id=$1 AND seq=0`, msg); got != "queued" {
		t.Fatalf("record state %s, want queued", got)
	}
	page, _ := k.page(coretest.Staff, "/conversations/"+k.convFor(averyNumber))
	if !strings.Contains(page.Body, "Not filed yet: Togavsu didn") {
		t.Fatalf("page doesn't say why it isn't filed: %s", page.Body)
	}
	// Opening the page tried again and the core still refused; the next provider event tries again.
	k.clock.Set(k.clock.Now().Add(2 * time.Minute))
	k.received(providerA, "a-in-refused-2", rileyNumber, "Unrelated")
	if got := k.str(`SELECT state FROM record_files WHERE message_id=$1 AND seq=0`, msg); got != "filed" {
		t.Fatalf("record state %s after the next event, want filed", got)
	}
	if n := len(k.records(k.Admin, w.Matter, "Text from Avery Sample ")); n != 1 {
		t.Fatalf("%d copies filed, want 1", n)
	}

	// The core files it but the answer is lost: the next try finds the copy and takes it.
	k.clock.Set(k.clock.Now().Add(2 * time.Minute))
	k.future.loseNext("POST", "/api/v1/files", 1, http.StatusBadGateway)
	k.received(providerA, "a-in-lost", averyNumber, "Second note")
	lost := k.str(`SELECT id FROM messages WHERE provider_message_id='a-in-lost'`)
	if got := k.str(`SELECT state||':'||attempts FROM record_files WHERE message_id=$1 AND seq=0`, lost); got != "filed:2" {
		t.Fatalf("record after a lost answer: %s, want filed on the second try", got)
	}
	name := k.str(`SELECT name FROM record_files WHERE message_id=$1 AND seq=0`, lost)
	if n := countName(k.matterFiles(k.Admin, w.Matter), name); n != 1 {
		t.Fatalf("%d files named %s, want 1", n, name)
	}

	// With no new event and nobody opening the page, the daily pass files it.
	k.clock.Set(k.clock.Now().Add(2 * time.Minute))
	k.future.failNext("POST", "/api/v1/files", 0, 2, http.StatusServiceUnavailable)
	k.received(providerA, "a-in-daily", averyNumber, "Third note")
	daily := k.str(`SELECT id FROM messages WHERE provider_message_id='a-in-daily'`)
	k.tick()
	if got := k.str(`SELECT state FROM record_files WHERE message_id=$1 AND seq=0`, daily); got != "queued" {
		t.Fatalf("record state %s before the daily pass, want queued", got)
	}
	k.clock.Set(k.clock.Now().AddDate(0, 0, 1).Add(time.Minute))
	k.tick()
	if got := k.str(`SELECT state FROM record_files WHERE message_id=$1 AND seq=0`, daily); got != "filed" {
		t.Fatalf("record state %s after the daily pass, want filed", got)
	}
	name = k.str(`SELECT name FROM record_files WHERE message_id=$1 AND seq=0`, daily)
	if n := countName(k.matterFiles(k.Admin, w.Matter), name); n != 1 {
		t.Fatalf("%d files named %s, want 1", n, name)
	}
}

// Item 4, item 5 and MOD-TXT-13: carrier records are kept and filed unchanged, with the
// provider's payload_sha256 and redacted list, and no CORE-44 share link, context token or
// module secret reaches a filed file, a table, a page or the log. The carrier's signature
// header is in the file as evidence, and no log line holds a carrier record's bytes.
// Updated for the new sms.provider.v1: the provider removes share links before it makes a
// record, so the fixture does that and Texting files what it gets unchanged.
func TestItem4NoSecretsInRecords(t *testing.T) {
	k, w := setup(t)
	k.future.enable()
	k.want(k.consent(coretest.Staff, averyNumber), http.StatusOK)
	shared := k.file(w.Matter, "Signed engagement letter.pdf", true)
	tok := k.ctx(coretest.Staff, "")
	r := k.doTok(k.As(coretest.Staff), tok, "POST", "/api/matters/"+w.Matter+"/send", map[string]any{"contact_id": w.Avery, "body": "Your copy", "file_ids": []string{shared}})
	k.want(r, http.StatusOK)
	links := k.future.shareLinks()
	if len(links) != 1 {
		t.Fatalf("share links %v", links)
	}
	link := links[0]
	linkToken := link[strings.LastIndex(link, "/")+1:]
	pmid := k.str(`SELECT provider_message_id FROM messages WHERE direction='out'`)
	// A status webhook whose carrier body named the link: the provider took it out.
	original, _ := json.Marshal(map[string]any{"event_type": "message.finalized", "id": pmid, "media": []map[string]string{{"url": link}}})
	kept, _ := json.Marshal(map[string]any{"event_type": "message.finalized", "id": pmid, "media": []map[string]string{{"url": "[removed]"}}})
	rec := carrierRecordOf("webhook", true, map[string]string{"content-type": "application/json", "telnyx-signature-ed25519": carrierSig}, original, kept, []string{"data.media[0].url"})
	k.status(providerA, pmid, "delivered", map[string]any{"carrier_record": rec})
	texts := k.records(k.Admin, w.Matter, "Text to Avery Sample ")
	if len(texts) != 1 {
		t.Fatalf("records %+v", texts)
	}
	content := k.fileText(k.Admin, texts[0].ID)
	for _, want := range []string{"Signed engagement letter.pdf", "data.media_urls[0]", "data.media[0].url", `"url":"[removed]"`, `"media_urls":["[removed]"]`,
		"SHA-256 of the original bytes (payload_sha256): " + sha(original), "it differs from payload_sha256 because of the values the provider removed",
		"telnyx-signature-ed25519: " + carrierSig} {
		if !strings.Contains(content, want) {
			t.Fatalf("record lacks %q:\n%s", want, content)
		}
	}
	// The stored carrier records are the provider's values, unchanged.
	var stored []string
	rows, err := k.mdb().Query(`SELECT record FROM carrier_records ORDER BY created_at,id`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var v string
		if err := rows.Scan(&v); err != nil {
			t.Fatal(err)
		}
		stored = append(stored, v)
	}
	rows.Close()
	if len(stored) != 2 {
		t.Fatalf("%d carrier records stored, want the send answer and the status", len(stored))
	}
	var got map[string]any
	if err := json.Unmarshal([]byte(stored[1]), &got); err != nil {
		t.Fatal(err)
	}
	want, _ := json.Marshal(rec)
	gotJSON, _ := json.Marshal(got)
	if string(gotJSON) != string(want) {
		t.Fatalf("stored carrier record changed:\n%s\nwant\n%s", gotJSON, want)
	}
	if !strings.Contains(content, stored[1]) {
		t.Fatal("the filed record doesn't hold the carrier record as stored")
	}
	if logs := k.logs.String(); strings.Contains(logs, carrierSig) || strings.Contains(logs, rec["payload_base64"].(string)) || strings.Contains(logs, "message.finalized") {
		t.Fatal("a carrier record's bytes reached the log")
	}
	secrets := []string{"files.example.test", linkToken, tok}
	for _, m := range []string{texting.ID, providerA} {
		for _, key := range []string{"togavsu_api_token", "togavsu_webhook_secret", "togavsu_db_password"} {
			if v := k.Last(m).Secrets[key]; len(v) > 8 {
				secrets = append(secrets, v)
			}
		}
	}
	conv := k.convFor(averyNumber)
	bodies := map[string]string{"record file": content, "log": k.logs.String(), "send answer": r.Body}
	for _, p := range []string{"/conversations/" + conv, "/api/conversations/" + conv, "/matter?matter_id=" + w.Matter} {
		bodies[p] = k.do(coretest.Staff, "GET", p, nil).Body
	}
	for where, b := range bodies {
		for i, s := range secrets {
			if i == 2 && where != "record file" && where != "log" {
				continue // a page's own forms carry the viewer's context token by design
			}
			if strings.Contains(b, s) {
				t.Fatalf("%s holds secret %d", where, i)
			}
		}
	}
	rows, err = k.mdb().Query(`SELECT table_name, column_name, data_type FROM information_schema.columns WHERE table_schema = current_schema() AND data_type IN ('text','jsonb','bytea','character varying')`)
	if err != nil {
		t.Fatal(err)
	}
	type col struct{ table, column, typ string }
	cols := []col{}
	for rows.Next() {
		var c col
		if err := rows.Scan(&c.table, &c.column, &c.typ); err != nil {
			t.Fatal(err)
		}
		cols = append(cols, c)
	}
	rows.Close()
	for _, c := range cols {
		expr := `"` + c.column + `"::text`
		if c.typ == "bytea" {
			expr = `encode("` + c.column + `",'escape')`
		}
		for i, s := range secrets {
			if n := k.count(`SELECT COUNT(*) FROM "`+c.table+`" WHERE strpos(`+expr+`, $1) > 0`, s); n != 0 {
				t.Fatalf("%s.%s holds secret %d", c.table, c.column, i)
			}
			b64 := base64.StdEncoding.EncodeToString([]byte(s))
			if n := k.count(`SELECT COUNT(*) FROM "`+c.table+`" WHERE strpos(`+expr+`, $1) > 0`, b64[:len(b64)-4]); n != 0 && len(s) > 12 {
				t.Fatalf("%s.%s holds secret %d in base64", c.table, c.column, i)
			}
		}
	}
}

// Item 2 and settings.CheckModule: the two new settings are saved only when sensible.
func TestItem2SettingsChecked(t *testing.T) {
	k, _ := setup(t)
	for _, bad := range []map[string]any{{"unlinked_text_days": "0"}, {"unlinked_text_days": "soon"}, {"outbound_file_hours": "0"}} {
		if r := k.do(coretest.Admin, "POST", "/api/settings", bad); r.Code != http.StatusUnprocessableEntity {
			t.Fatalf("setting %v: %d %s", bad, r.Code, r.Body)
		}
	}
	var out struct {
		Data []struct {
			Key, Value, Help string
		} `json:"data"`
	}
	k.decode(k.want(k.do(coretest.Admin, "GET", "/api/settings", nil), http.StatusOK), &out)
	got := map[string]string{}
	for _, s := range out.Data {
		got[s.Key] = s.Value + "|" + s.Help
	}
	if !strings.HasPrefix(got["unlinked_text_days"], "30|Texts and pictures still on no matter") || !strings.HasPrefix(got["outbound_file_hours"], "24|A sent text is filed") {
		t.Fatalf("new settings %v", got)
	}
}

// Item 1: closing and archiving the matter in the core keeps its texts, and the core
// refuses to trash a text's record file.
func TestItem1MatterClosedAndArchivedKeepsTexts(t *testing.T) {
	k, w := setup(t)
	k.received(providerA, "a-in-archive", averyNumber, "Keep this one")
	conv := k.convFor(averyNumber)
	texts := k.records(k.Admin, w.Matter, "Text from Avery Sample ")
	if len(texts) != 1 {
		t.Fatalf("records %+v", texts)
	}
	k.want(k.Admin.Do("POST", "/api/v1/matters/"+w.Matter+"/close", map[string]any{"reason": "Done", "acknowledge": true}), http.StatusOK)
	k.want(k.Admin.Do("POST", "/api/v1/matters/"+w.Matter+"/archive", map[string]any{}), http.StatusOK)
	k.coreEvent("matter.closed", "matter", w.Matter, w.Matter)
	k.coreEvent("matter.archived", "matter", w.Matter, w.Matter)
	k.clock.Set(k.clock.Now().AddDate(0, 0, 60))
	k.tick()
	if k.count(`SELECT COUNT(*) FROM messages WHERE conversation_id=$1 AND body='Keep this one'`, conv) != 1 ||
		k.count(`SELECT COUNT(*) FROM conversations WHERE id=$1 AND matter_id=$2`, conv, w.Matter) != 1 {
		t.Fatal("the archived matter's text is gone")
	}
	if r := k.Admin.Do("POST", "/api/v1/files/"+texts[0].ID+"/trash", map[string]any{}); r.Code != http.StatusConflict || !strings.Contains(r.Body, "kept as a record") {
		t.Fatalf("trash of a text's record file: %d %s", r.Code, r.Body)
	}
	if r := k.do(coretest.Admin, "POST", "/api/conversations/"+conv+"/delete", map[string]any{"confirm": true}); r.Code != http.StatusConflict {
		t.Fatalf("delete on the archived matter's conversation: %d %s", r.Code, r.Body)
	}
	if !strings.Contains(k.fileText(k.Admin, texts[0].ID), "Keep this one") {
		t.Fatal("the record file lost the text")
	}
}

// Item 5: a provider built before carrier_record and status_at leaves them out. The
// record says null for the carrier record, and the status takes the time the event
// reached Texting.
func TestItem5MissingCarrierRecordAndStatusAt(t *testing.T) {
	k, w := setup(t)
	f := k.fakes[providerA]
	k.push(providerA, "message.received", uuid(), map[string]any{
		"provider": providerA, "provider_message_id": "a-in-old-provider", "provider_number_id": f.numberID(),
		"from_e164": averyNumber, "to_e164": f.number, "body": "From an older provider", "media_refs": []string{},
		"received_at": time.Now().UTC().Format(time.RFC3339),
	})
	texts := k.records(k.Admin, w.Matter, "Text from Avery Sample ")
	if len(texts) != 1 {
		t.Fatalf("records %+v", texts)
	}
	if c := k.fileText(k.Admin, texts[0].ID); !strings.Contains(c, "Carrier record with the received text: null (the provider passed on none).") {
		t.Fatalf("received record without a carrier record:\n%s", c)
	}
	k.want(k.consent(coretest.Staff, averyNumber), http.StatusOK)
	var res struct {
		MessageID string `json:"message_id"`
	}
	k.decode(k.want(k.do(coretest.Staff, "POST", "/api/matters/"+w.Matter+"/send", map[string]any{"contact_id": w.Avery, "body": "Got it."}), http.StatusOK), &res)
	pmid := k.str(`SELECT provider_message_id FROM messages WHERE id=$1`, res.MessageID)
	// An hour after the send by the module's clock, so the status arrives after the send
	// answer whatever day the test runs on.
	at := k.clock.Now().Add(time.Hour).UTC().Truncate(time.Second)
	k.clock.Set(at)
	k.push(providerA, "message.status", uuid(), map[string]any{"provider_message_id": pmid, "status": "delivered",
		"error_code": nil, "error_text": nil, "cost": nil, "currency": nil})
	got := k.str(`SELECT status_at FROM status_events WHERE message_id=$1 AND source='event'`, res.MessageID)
	if arrived, err := time.Parse(time.RFC3339Nano, got); err != nil || arrived.Before(at) || arrived.After(at.Add(time.Minute)) {
		t.Fatalf("status_at %s, want the time the event reached Texting, just after %s", got, at.Format(time.RFC3339))
	}
	sent := k.records(k.Admin, w.Matter, "Text to Avery Sample ")
	if len(sent) != 1 {
		t.Fatalf("sent records %+v", sent)
	}
	c := k.fileText(k.Admin, sent[0].ID)
	if !strings.Contains(c, "2. delivered, status_at "+got+" ") || !strings.Contains(c, "Carrier record: null (the provider passed on none).") ||
		!strings.Contains(c, "Carrier record: carrier record 1 below.") {
		t.Fatalf("sent record:\n%s", c)
	}
}
