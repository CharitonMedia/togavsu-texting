package acceptance

import (
	"net/http"
	"strings"
	"testing"

	texting "github.com/CharitonMedia/togavsu-texting"
	"github.com/CharitonMedia/togavsu/pkg/modulekit/coretest"
)

// unlinkProvider removes the core's link from Texting to one sms.provider.v1 provider,
// as an admin does on the Modules tab.
func (k *kit) unlinkProvider(provider string) {
	k.t.Helper()
	var out struct {
		Data []struct {
			ID         string `json:"id"`
			Contract   string `json:"contract"`
			ProviderID string `json:"provider_id"`
		} `json:"data"`
	}
	k.decode(k.Admin.Must(http.StatusOK, "GET", "/api/v1/modules/contract-links", nil), &out)
	for _, l := range out.Data {
		if l.Contract == contractProvider && l.ProviderID == provider {
			k.Admin.Must(http.StatusNoContent, "DELETE", "/api/v1/modules/contract-links/"+l.ID, nil)
			return
		}
	}
	k.t.Fatalf("no %s link to %s", contractProvider, provider)
}

type sendAnswer struct {
	MessageID      string `json:"message_id"`
	ConversationID string `json:"conversation_id"`
	Status         string `json:"status"`
	MovedFrom      string `json:"moved_from_conversation_id"`
	FromNumber     string `json:"from_number"`
}

type noteJSON struct {
	ConversationID string `json:"conversation_id"`
	FirmNumber     string `json:"firm_number"`
	Note           string `json:"note"`
}

func (k *kit) notes(who, conv string) []noteJSON {
	k.t.Helper()
	var out struct {
		Notes []noteJSON `json:"notes"`
	}
	k.decode(k.want(k.do(who, "GET", "/api/conversations/"+conv, nil), http.StatusOK), &out)
	return out.Notes
}

// sms.provider.v1 Setup: a reply goes through the provider that owns the conversation's
// firm number while it is linked. Once it isn't, the reply goes through the provider the
// provider setting picks, from that provider's number, in the conversation between the
// new firm number and the same outside number, on the same contact and matter, and the
// earlier thread notes that texts to this client now go from the new firm number.
func TestReplyGoesFromNewNumberWhenProviderUnlinked(t *testing.T) {
	k, w := setup(t)
	k.settings(map[string]any{"require_consent": false})
	a, b := k.fakes[providerA], k.fakes[providerB]
	k.received(providerB, "b-in-fallback", averyNumber, "Hello from the B number")
	old := k.convFor(averyNumber)
	if got := k.str(`SELECT COALESCE(matter_id,'') FROM conversations WHERE id=$1`, old); got != w.Matter {
		t.Fatalf("the inbound text to B landed on matter %q, want %q", got, w.Matter)
	}

	// While B is linked, the reply goes back from B's number, though the setting picks A.
	var first sendAnswer
	k.decode(k.want(k.do(coretest.Staff, "POST", "/api/conversations/"+old+"/send", map[string]any{"body": "We got it."}), http.StatusOK), &first)
	if first.ConversationID != old || first.MovedFrom != "" || len(b.Sends()) != 1 || len(a.Sends()) != 0 {
		t.Fatalf("reply while B is linked: %+v, A %v, B %v", first, a.Sends(), b.Sends())
	}
	if s := b.Sends()[0]; s.NumberID != b.numberID() || s.To != averyNumber {
		t.Fatalf("B sent %+v", s)
	}

	k.unlinkProvider(providerB)
	var moved sendAnswer
	k.decode(k.want(k.do(coretest.Staff, "POST", "/api/conversations/"+old+"/send", map[string]any{"body": "Your hearing is on Friday."}), http.StatusOK), &moved)
	if moved.ConversationID == "" || moved.ConversationID == old || moved.MovedFrom != old || moved.FromNumber != firmNumberA {
		t.Fatalf("reply after B was unlinked: %+v", moved)
	}
	if len(b.Sends()) != 1 || len(a.Sends()) != 1 {
		t.Fatalf("after the unlink: A %v, B %v", a.Sends(), b.Sends())
	}
	if s := a.Sends()[0]; s.NumberID != a.numberID() || s.To != averyNumber || s.Body != "Your hearing is on Friday." {
		t.Fatalf("A sent %+v", s)
	}
	// The new conversation is between A's number and the same client, on the same contact
	// and matter.
	var matter, contact, number, outside, state string
	if err := k.mdb().QueryRow(`SELECT COALESCE(c.matter_id,''),COALESCE(c.contact_id,''),n.e164,c.outside_e164,c.state FROM conversations c JOIN numbers n ON n.id=c.number_id WHERE c.id=$1`,
		moved.ConversationID).Scan(&matter, &contact, &number, &outside, &state); err != nil {
		t.Fatal(err)
	}
	if matter != w.Matter || contact != w.Avery || number != firmNumberA || outside != averyNumber || state != "open" {
		t.Fatalf("new conversation: matter %q contact %q number %q outside %q state %q", matter, contact, number, outside, state)
	}
	if got := k.str(`SELECT firm_e164 FROM messages WHERE id=$1`, moved.MessageID); got != firmNumberA {
		t.Fatalf("the moved reply's firm number copy is %q", got)
	}
	// The earlier conversation keeps its texts, and its thread says where texts go now.
	if n := k.count(`SELECT COUNT(*) FROM messages WHERE conversation_id=$1`, old); n != 2 {
		t.Fatalf("%d texts on the earlier conversation, want 2", n)
	}
	notes := k.notes(coretest.Staff, old)
	if len(notes) != 1 || notes[0].ConversationID != moved.ConversationID || notes[0].FirmNumber != firmNumberA ||
		!strings.Contains(notes[0].Note, "Texts to this client now go from") {
		t.Fatalf("notes on the earlier thread: %+v", notes)
	}
	page := k.want(k.do(coretest.Staff, "GET", "/conversations/"+old, nil), http.StatusOK)
	if !strings.Contains(page.Body, "Texts to this client now go from") || !strings.Contains(page.Body, "/conversations/"+moved.ConversationID) {
		t.Fatalf("the earlier thread page has no note:\n%s", page.Body)
	}
	if got := k.notes(coretest.Staff, moved.ConversationID); len(got) != 0 {
		t.Fatalf("notes on the new thread: %+v", got)
	}

	// Another reply from the earlier thread continues the same new conversation, with no
	// second note.
	var again sendAnswer
	k.decode(k.want(k.do(coretest.Staff, "POST", "/api/conversations/"+old+"/send", map[string]any{"body": "Bring the papers."}), http.StatusOK), &again)
	if again.ConversationID != moved.ConversationID || len(a.Sends()) != 2 || len(b.Sends()) != 1 {
		t.Fatalf("second reply: %+v, A %v, B %v", again, a.Sends(), b.Sends())
	}
	if n := k.count(`SELECT COUNT(*) FROM conversation_moves WHERE conversation_id=$1`, old); n != 1 {
		t.Fatalf("%d notes, want 1", n)
	}

	// The reply is filed on the same matter as a record once it is delivered.
	providerMsg := k.str(`SELECT provider_message_id FROM messages WHERE id=$1`, moved.MessageID)
	k.status(providerA, providerMsg, "delivered", nil)
	if n := k.count(`SELECT COUNT(*) FROM record_files WHERE message_id=$1 AND seq=0 AND state='filed' AND matter_id=$2`, moved.MessageID, w.Matter); n != 1 {
		t.Fatalf("the moved reply isn't filed on the matter (%d)", n)
	}

	// With B linked again, a reply in the earlier conversation goes from B's number again.
	k.Admin.Must(http.StatusCreated, "POST", "/api/v1/modules/contract-links", map[string]any{
		"contract": contractProvider, "consumer_id": texting.ID, "provider_id": providerB,
	})
	var back sendAnswer
	k.decode(k.want(k.do(coretest.Staff, "POST", "/api/conversations/"+old+"/send", map[string]any{"body": "Back on this number."}), http.StatusOK), &back)
	if back.ConversationID != old || back.MovedFrom != "" || len(b.Sends()) != 2 || len(a.Sends()) != 2 {
		t.Fatalf("reply after B was linked again: %+v, A %v, B %v", back, a.Sends(), b.Sends())
	}
}

// With no provider linked at all, a reply is refused plainly: nothing is sent, and no
// conversation or note is made.
func TestReplyRefusedWhenNoProviderLinked(t *testing.T) {
	k, _ := setup(t)
	k.settings(map[string]any{"require_consent": false})
	k.received(providerA, "a-in-none", averyNumber, "Hello")
	old := k.convFor(averyNumber)
	k.unlinkProvider(providerA)
	k.unlinkProvider(providerB)
	r := k.do(coretest.Staff, "POST", "/api/conversations/"+old+"/send", map[string]any{"body": "Anyone there?"})
	if r.Code != http.StatusConflict || !strings.Contains(r.Body, "texting_off") || !strings.Contains(r.Body, "no texting provider is linked") {
		t.Fatalf("reply with no provider linked: %d %s", r.Code, r.Body)
	}
	if len(k.fakes[providerA].Sends()) != 0 || len(k.fakes[providerB].Sends()) != 0 {
		t.Fatal("a text went with no provider linked")
	}
	if n := k.count(`SELECT COUNT(*) FROM conversations`); n != 1 {
		t.Fatalf("%d conversations, want 1", n)
	}
	if n := k.count(`SELECT COUNT(*) FROM conversation_moves`) + k.count(`SELECT COUNT(*) FROM messages WHERE direction='out'`); n != 0 {
		t.Fatalf("%d notes or sent texts, want none", n)
	}
}

// A repeat of a send whose first try failed for a temporary reason, after the
// conversation's provider was unlinked: the text goes from the new firm number in the
// client's conversation there, the earlier text is marked failed with a note, and a
// further repeat answers with the same text without sending it again.
func TestRepeatAfterProviderUnlinkedGoesFromNewNumber(t *testing.T) {
	k, w := setup(t)
	k.settings(map[string]any{"require_consent": false})
	a, b := k.fakes[providerA], k.fakes[providerB]
	k.received(providerB, "b-in-repeat", averyNumber, "Hello from the B number")
	old := k.convFor(averyNumber)
	b.failSends(1)
	body := map[string]any{"body": "Call me back.", "send_key": "repeat-key-1"}
	if r := k.do(coretest.Staff, "POST", "/api/conversations/"+old+"/send", body); r.Code != http.StatusBadGateway {
		t.Fatalf("first try: %d %s", r.Code, r.Body)
	}
	first := k.str(`SELECT id FROM messages WHERE request_key LIKE '%:repeat-key-1'`)
	k.unlinkProvider(providerB)

	var res sendAnswer
	k.decode(k.want(k.do(coretest.Staff, "POST", "/api/conversations/"+old+"/send", body), http.StatusOK), &res)
	if res.MessageID == first || res.ConversationID == old || res.MovedFrom != old || res.FromNumber != firmNumberA {
		t.Fatalf("repeat after the unlink: %+v", res)
	}
	if len(a.Sends()) != 1 || a.Sends()[0].Body != "Call me back." || len(b.Sends()) != 0 {
		t.Fatalf("A %v, B %v", a.Sends(), b.Sends())
	}
	var status, text, key string
	if err := k.mdb().QueryRow(`SELECT status,COALESCE(error_text,''),COALESCE(request_key,'') FROM messages WHERE id=$1`, first).Scan(&status, &text, &key); err != nil {
		t.Fatal(err)
	}
	if status != "failed" || key != "" || !strings.Contains(text, "no longer linked") {
		t.Fatalf("earlier text: status %q key %q text %q", status, key, text)
	}
	if got := k.str(`SELECT COALESCE(matter_id,'') FROM conversations WHERE id=$1`, res.ConversationID); got != w.Matter {
		t.Fatalf("new conversation on matter %q", got)
	}
	var repeat sendAnswer
	k.decode(k.want(k.do(coretest.Staff, "POST", "/api/conversations/"+old+"/send", body), http.StatusOK), &repeat)
	if repeat.MessageID != res.MessageID || len(a.Sends()) != 1 {
		t.Fatalf("further repeat: %+v, A %v", repeat, a.Sends())
	}
}
