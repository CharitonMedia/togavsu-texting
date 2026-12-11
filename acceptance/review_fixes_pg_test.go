package acceptance

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/CharitonMedia/togavsu/pkg/modulekit/coretest"
)

// Regression tests for the review findings on the Texting module. Each names the PRD
// acceptance criterion it guards.

const (
	settingsPath = "/api/v1/modules/texting/settings"
	firmPath     = "/api/v1/firm-profile"
)

func (k *kit) pendingInbox() int {
	k.t.Helper()
	return k.count(`SELECT COUNT(*) FROM inbox WHERE state='pending'`)
}

func stopReplies(f *fakeProvider) int {
	n := 0
	for _, s := range f.Sends() {
		if strings.Contains(s.Body, "won't get more texts") || strings.Contains(strings.ToLower(s.Body), "start") {
			n++
		}
	}
	return n
}

// MOD-TXT-04: when the settings read fails the first time, the retried delivery still
// opts the number out and sends stop_reply once. MOD-TXT-03: the same retry still counts
// a first text as consent under inbound_counts_as_consent.
func TestModTxt04StopAppliedOnRetry(t *testing.T) {
	k, _ := setup(t)
	k.want(k.consent(coretest.Staff, averyNumber), http.StatusOK)
	k.future.failNext(http.MethodGet, settingsPath, 0, 1, http.StatusServiceUnavailable)
	k.received(providerA, "a-in-retry-stop", averyNumber, "STOP")
	if k.pendingInbox() != 1 {
		t.Fatal("the failed delivery isn't waiting for a retry")
	}
	k.tick()
	k.tick()
	if got := k.str(`SELECT state FROM consent WHERE e164=$1`, averyNumber); got != "opted_out" {
		t.Fatalf("consent after the retry %s, want opted_out", got)
	}
	if n := stopReplies(k.fakes[providerA]); n != 1 || len(k.fakes[providerA].Sends()) != 1 {
		t.Fatalf("stop replies %d, sends %+v", n, k.fakes[providerA].Sends())
	}
	if k.pendingInbox() != 0 || k.count(`SELECT COUNT(*) FROM messages WHERE direction='in'`) != 1 {
		t.Fatal("the retry didn't finish, or filed the text twice")
	}

	// MOD-TXT-03: Riley texts first while the settings read fails once.
	k.future.failNext(http.MethodGet, settingsPath, 0, 1, http.StatusServiceUnavailable)
	k.received(providerA, "a-in-retry-riley", rileyNumber, "Can I ask something?")
	k.tick()
	if got := k.str(`SELECT state||':'||source FROM consent WHERE e164=$1`, rileyNumber); got != "opted_in:inbound_text" {
		t.Fatalf("consent after the retry %s", got)
	}
}

// MOD-TXT-04: when the firm profile read fails while the stop reply is being written,
// the consent change stands and the retry sends stop_reply exactly once.
func TestModTxt04StopReplySentOnceAfterLaterFailure(t *testing.T) {
	k, _ := setup(t)
	k.want(k.consent(coretest.Staff, averyNumber), http.StatusOK)
	// The first firm read is the month's recount; the second is the reply's firm name.
	k.future.failNext(http.MethodGet, firmPath, 1, 1, http.StatusServiceUnavailable)
	k.received(providerA, "a-in-retry-reply", averyNumber, "stop")
	if got := k.str(`SELECT state FROM consent WHERE e164=$1`, averyNumber); got != "opted_out" {
		t.Fatalf("consent %s, want opted_out", got)
	}
	if len(k.fakes[providerA].Sends()) != 0 || k.pendingInbox() != 1 {
		t.Fatalf("before the retry: sends %+v, pending %d", k.fakes[providerA].Sends(), k.pendingInbox())
	}
	k.tick()
	k.tick()
	if n := stopReplies(k.fakes[providerA]); n != 1 || len(k.fakes[providerA].Sends()) != 1 {
		t.Fatalf("stop replies %d, sends %+v", n, k.fakes[providerA].Sends())
	}
	if k.count(`SELECT COUNT(*) FROM messages WHERE kind='auto_reply'`) != 1 || k.count(`SELECT COUNT(*) FROM consent_history WHERE e164=$1 AND state='opted_out'`, averyNumber) != 1 {
		t.Fatal("the retry wrote the reply or the opt-out twice")
	}
	if k.pendingInbox() != 0 {
		t.Fatal("the delivery is still pending")
	}
}

// MOD-TXT-01: when the contact lookup fails the first time, the retry still runs the
// matcher and links the conversation to 2026-0001 with one timeline event.
func TestModTxt01MatcherRunsOnRetry(t *testing.T) {
	k, w := setup(t)
	k.future.failNext(http.MethodGet, "/api/v1/contacts", 0, 1, http.StatusServiceUnavailable)
	k.received(providerA, "a-in-retry-match", averyNumber, "Did the court set a date?")
	k.tick()
	conv := k.convFor(averyNumber)
	if got := k.str(`SELECT COALESCE(matter_id,'') FROM conversations WHERE id=$1`, conv); got != w.Matter {
		t.Fatalf("conversation matter %q, want %q", got, w.Matter)
	}
	if n := k.timeline(w.Matter, "texting.message_in"); n != 1 {
		t.Fatalf("%d timeline events, want 1", n)
	}
	if k.pendingInbox() != 0 {
		t.Fatal("the delivery is still pending")
	}
}

// MOD-TXT-10 and PRD 8.11: nobody can release a matter's texts, inside or outside its
// wall, live or gone (item 1 of Patrick's December 9, 2026 direction). Updated: release by
// matter used to wait on a core deletion signal; it is now always refused, and a walled
// admin gets the same refusal, which names no matter.
func TestModTxt10ReleaseNeedsWallAndDeletion(t *testing.T) {
	k, w := setup(t)
	k.received(providerA, "a-in-rel-wall", averyNumber, "hello")
	held := func(matter string) int {
		return k.count(`SELECT COUNT(*) FROM messages m JOIN conversations c ON c.id=m.conversation_id WHERE c.matter_id=$1`, matter)
	}
	k.Wall(w.Matter, k.Attorney)
	if r := k.do(coretest.Admin, "POST", "/api/release", map[string]any{"matter_id": w.Matter}); r.Code != http.StatusConflict || strings.Contains(r.Body, "Sample v. Placeholder") {
		t.Fatalf("walled admin release: %d %s", r.Code, r.Body)
	}
	if held(w.Matter) != 1 {
		t.Fatal("a walled admin released the matter's texts")
	}

	other := k.openMatter("Sample v. Placeholder (appeal)", w.County)
	k.received(providerA, "a-in-rel-live", strangerNum, "hello")
	conv := k.convFor(strangerNum)
	k.want(k.do(coretest.Admin, "POST", "/api/conversations/"+conv+"/link", map[string]any{"matter_id": other}), http.StatusOK)
	r := k.do(coretest.Admin, "POST", "/api/release", map[string]any{"matter_id": other})
	if r.Code != http.StatusConflict || !strings.Contains(r.Body, "kept_as_record") {
		t.Fatalf("live matter release: %d %s", r.Code, r.Body)
	}
	if held(other) != 1 {
		t.Fatal("a live matter's texts were released")
	}
	k.future.goneMatter(other)
	if r := k.do(coretest.Admin, "POST", "/api/release", map[string]any{"matter_id": other}); r.Code != http.StatusConflict {
		t.Fatalf("release of a deleted matter: %d %s", r.Code, r.Body)
	}
	if held(other) != 1 || held(w.Matter) != 1 {
		t.Fatal("texts were released")
	}
}

// MOD-TXT-02 and MOD-TXT-10: a triage conversation whose contact has a matter the core
// refused to show the matcher is listed only to people who can read that matter.
func TestModTxt10TriageHidesRefusedMatter(t *testing.T) {
	k, w := setup(t)
	walled := k.openMatter("Sample v. Placeholder (sealed)", w.County)
	k.party(walled, w.Avery, "client")
	k.future.hideFromModule(walled)
	k.received(providerA, "a-in-hidden", averyNumber, "About the other case")
	conv := k.convFor(averyNumber)
	if got := k.str(`SELECT state||':'||COALESCE(matter_id,'')||':'||array_to_string(hidden_matter_ids,',') FROM conversations WHERE id=$1`, conv); got != "triage::"+walled {
		t.Fatalf("conversation %s, want triage with the refused matter kept", got)
	}
	k.Wall(walled, k.Attorney)
	if hasConv(k.convs(coretest.Staff, "triage"), conv) || hasConv(k.convs(coretest.Staff, ""), conv) {
		t.Fatal("staff outside the wall see the triage conversation")
	}
	if r := k.do(coretest.Staff, "GET", "/api/conversations/"+conv, nil); r.Code != http.StatusNotFound {
		t.Fatalf("staff outside the wall open the conversation: %d", r.Code)
	}
	if !hasConv(k.convs(coretest.Attorney, "triage"), conv) {
		t.Fatal("the attorney inside the wall can't see the triage conversation")
	}
}

// MOD-TXT-08: a picture the provider can't send for a moment is fetched on the retry and
// filed on the matter; a picture the provider doesn't have fails and doesn't hold the
// delivery.
func TestModTxt08PictureRetriedAfterProviderFailure(t *testing.T) {
	k, w := setup(t)
	f := k.fakes[providerA]
	f.mu.Lock()
	f.media["pic-flaky"] = []byte("\xff\xd8\xff synthetic picture bytes")
	f.flaky["pic-flaky"] = 1
	f.mu.Unlock()
	k.received(providerA, "a-in-pic-flaky", averyNumber, "", "pic-flaky", "pic-missing")
	if got := k.str(`SELECT state FROM media WHERE provider_media_ref='pic-flaky'`); got != "pending" || k.pendingInbox() != 1 {
		t.Fatalf("after a provider failure the picture is %s and %d deliveries wait", got, k.pendingInbox())
	}
	k.tick()
	fileID := k.str(`SELECT COALESCE(file_id,'') FROM media WHERE provider_media_ref='pic-flaky'`)
	if fileID == "" || k.Count(`SELECT COUNT(*) FROM core.files WHERE id=$1 AND matter_id=$2`, fileID, w.Matter) != 1 {
		t.Fatal("the picture wasn't filed on the retry")
	}
	if got := k.str(`SELECT state FROM media WHERE provider_media_ref='pic-missing'`); got != "failed" || k.pendingInbox() != 0 {
		t.Fatalf("unknown picture %s, pending %d", got, k.pendingInbox())
	}
	if k.count(`SELECT COUNT(*) FROM messages WHERE direction='in'`) != 1 || k.timeline(w.Matter, "texting.message_in") != 1 {
		t.Fatal("the retry filed the text or its timeline event twice")
	}
}

// MOD-TXT-12: the month is the firm's calendar month, and costs in different currencies
// are kept on separate rows, never added together.
func TestModTxt12MonthInFirmTimeAndCurrencies(t *testing.T) {
	k, w := setup(t)
	k.settings(map[string]any{"require_consent": false})
	loc, _ := time.LoadLocation("America/Chicago")
	send := func(at time.Time, body, cost, currency string, n int) {
		k.clock.Set(at)
		k.want(k.do(coretest.Staff, "POST", "/api/matters/"+w.Matter+"/send", map[string]any{"contact_id": w.Avery, "body": body}), http.StatusOK)
		k.push(providerA, "message.status", uuid(), map[string]any{"provider_message_id": providerA + "-out-" + itoa(n), "status": "delivered",
			"error_code": nil, "error_text": nil, "cost": cost, "currency": currency})
	}
	// 7:00 PM on November 30 in Chicago is already December 1 in UTC.
	send(time.Date(2026, 11, 30, 19, 0, 0, 0, loc), "One", "0.0079", "USD", 1)
	send(time.Date(2026, 12, 1, 12, 0, 0, 0, loc), "Two", "0.0083", "USD", 2)
	send(time.Date(2026, 12, 2, 12, 0, 0, 0, loc), "Three", "0.0100", "CAD", 3)
	var usage struct {
		Data []struct {
			Month       string `json:"month"`
			Provider    string `json:"provider"`
			MessagesOut int    `json:"messages_out"`
			Cost        string `json:"cost"`
			Currency    string `json:"currency"`
		} `json:"data"`
	}
	k.decode(k.want(k.do(coretest.Admin, "GET", "/api/usage", nil), http.StatusOK), &usage)
	got := []string{}
	for _, u := range usage.Data {
		got = append(got, u.Month+" "+u.Provider+" "+itoa(u.MessagesOut)+" "+u.Cost+" "+u.Currency)
	}
	want := []string{"2026-12 " + providerA + " 1 0.01 CAD", "2026-12 " + providerA + " 1 0.0083 USD", "2026-11 " + providerA + " 1 0.0079 USD"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("usage %v, want %v", got, want)
	}
}

// MOD-TXT-10 and MOD-TXT-03: consent for a bare number is read and recorded only by
// someone who can see a contact or conversation with it, and Record consent releases only
// the held texts in conversations the recorder can see.
func TestModTxt10ConsentByNumberRespectsWalls(t *testing.T) {
	k, w := setup(t)
	// Avery is also the client on an open matter staff can see; Riley is only on the
	// walled matter.
	other := k.openMatter("Sample v. Placeholder (appeal)", w.County)
	k.party(other, w.Avery, "client")
	k.Wall(w.Matter, k.Attorney)
	if r := k.do(coretest.Staff, "GET", "/api/consent?e164="+rileyNumber, nil); r.Code != http.StatusNotFound {
		t.Fatalf("staff read consent for a walled number: %d %s", r.Code, r.Body)
	}
	if r := k.consent(coretest.Staff, rileyNumber); r.Code != http.StatusNotFound {
		t.Fatalf("staff recorded consent for a walled number: %d %s", r.Code, r.Body)
	}
	k.want(k.do(coretest.Attorney, "GET", "/api/consent?e164="+rileyNumber, nil), http.StatusOK)

	// The held text is in the walled matter's conversation.
	var res struct {
		Status string `json:"status"`
	}
	k.decode(k.want(k.do(coretest.Attorney, "POST", "/api/matters/"+w.Matter+"/send", map[string]any{"contact_id": w.Avery, "body": "Sealed filing update"}), http.StatusOK), &res)
	if res.Status != "held" {
		t.Fatalf("attorney send %s, want held", res.Status)
	}
	var rec struct {
		Released int `json:"released"`
	}
	k.decode(k.want(k.consent(coretest.Staff, averyNumber), http.StatusOK), &rec)
	if rec.Released != 0 || len(k.fakes[providerA].Sends()) != 0 {
		t.Fatalf("staff outside the wall released %d held texts: %+v", rec.Released, k.fakes[providerA].Sends())
	}
	k.decode(k.want(k.consent(coretest.Attorney, averyNumber), http.StatusOK), &rec)
	if rec.Released != 1 || len(k.fakes[providerA].Sends()) != 1 {
		t.Fatalf("the attorney released %d", rec.Released)
	}
}

// MOD-TXT-10 and MOD-TXT-02: a text from another matter to a number whose conversation is
// filed on a walled matter is refused for someone outside the wall and goes, saying where
// it went, for someone inside it.
func TestModTxt10SendToNumberFiledElsewhere(t *testing.T) {
	k, w := setup(t)
	k.received(providerA, "a-in-filed", averyNumber, "hello")
	other := k.openMatter("Sample v. Placeholder (appeal)", w.County)
	k.party(other, w.Avery, "client")
	k.want(k.consent(coretest.Staff, averyNumber), http.StatusOK)
	k.Wall(w.Matter, k.Attorney)
	r := k.do(coretest.Staff, "POST", "/api/matters/"+other+"/send", map[string]any{"contact_id": w.Avery, "body": "About the appeal"})
	if r.Code != http.StatusConflict || !strings.Contains(r.Body, "filed_elsewhere") {
		t.Fatalf("staff send into a walled conversation: %d %s", r.Code, r.Body)
	}
	if code := errCode(k.smsSend(coretest.Staff, uuid(), map[string]any{"contact_id": w.Avery, "matter_id": other, "body": "About the appeal", "kind": "message"})); code != "not_allowed" {
		t.Fatalf("sms.send.v1 into a walled conversation: %s", code)
	}
	if len(k.fakes[providerA].Sends()) != 0 {
		t.Fatal("a refused text was sent")
	}
	var res struct {
		Status          string `json:"status"`
		FiledOnMatterID string `json:"filed_on_matter_id"`
	}
	k.decode(k.want(k.do(coretest.Attorney, "POST", "/api/matters/"+other+"/send", map[string]any{"contact_id": w.Avery, "body": "About the appeal"}), http.StatusOK), &res)
	if res.FiledOnMatterID != w.Matter || len(k.fakes[providerA].Sends()) != 1 {
		t.Fatalf("attorney send: %+v", res)
	}
	page := k.do(coretest.Attorney, "POST", "/api/matters/"+other+"/send", url.Values{"contact_id": {w.Avery}, "body": {"One more thing"}})
	if !strings.Contains(page.Body, "filed on "+w.MatterNumber) {
		t.Fatalf("the answer doesn't say where the text went: %s", page.Body)
	}
}

// MOD-TXT-10: a plan notice for a matter Texting can't read is recorded as skipped
// instead of waiting forever, and so is a notice whose portal link the core refuses.
func TestModTxt10PlanNoticeForUnreadableMatter(t *testing.T) {
	k, w := setup(t)
	k.future.enable()
	k.want(k.consent(coretest.Staff, averyNumber), http.StatusOK)
	walled := k.openMatter("Sample v. Placeholder (sealed)", w.County)
	k.party(walled, w.Avery, "client")
	k.Wall(walled, k.Attorney)
	const walledPlan = "0b6f0c55-5b47-4f43-8a51-5a8f3c0e0b02"
	const missingPlan = "0b6f0c55-5b47-4f43-8a51-5a8f3c0e0b03"
	k.coreEvent("payments.plan_offered", "payment_plan", walledPlan, walled)
	k.coreEvent("payments.plan_offered", "payment_plan", missingPlan, "0b6f0c55-5b47-4f43-8a51-5a8f3c0e0bff")
	k.tick()
	for _, plan := range []string{walledPlan, missingPlan} {
		if got := k.str(`SELECT state||':'||COALESCE(matter_id,'') FROM reminder_schedule WHERE record_id=$1`, plan); got != "skipped:" {
			t.Fatalf("plan %s notice %s, want skipped with no matter", plan, got)
		}
	}
	if k.pendingInbox() != 0 || len(k.fakes[providerA].Sends()) != 0 {
		t.Fatal("a notice for an unreadable matter waits or went out")
	}

	// A real plan on a readable matter, read with Texting's own token, whose portal link
	// the core refuses.
	k.EnablePaymentPlans()
	k.Admin.Must(http.StatusCreated, "POST", "/api/v1/contact-emails", map[string]any{
		"contact_id": w.Avery, "label": "home", "email": "avery.sample@example.test", "primary": true})
	k.future.failNext(http.MethodGet, "/api/v1/portal/links", 0, 1, http.StatusNotFound)
	plan := k.OfferPaymentPlan(w.Matter, w.Avery, 60000, 0, 2, "month", planFirstOn()).ID
	k.tick()
	k.tick()
	if got := k.str(`SELECT state FROM reminder_schedule WHERE record_id=$1`, plan); got != "skipped" {
		t.Fatalf("notice with a refused portal link %s, want skipped", got)
	}
	if len(k.fakes[providerA].Sends()) != 0 {
		t.Fatal("a notice went out after its portal link was refused")
	}
}

// MOD-TXT-10 and MOD-TXT-11: walled conversations newer than everything else don't push
// a staff user's own conversations off the list, and the list pages with a cursor.
func TestModTxt10ListPagesPastWalledConversations(t *testing.T) {
	k, w := setup(t)
	k.Wall(w.Matter, k.Attorney)
	number := k.str(`SELECT id FROM numbers WHERE provider=$1 ORDER BY created_at LIMIT 1`, providerA)
	now := time.Now().UTC()
	add := func(prefix string, n int, matter any, newest time.Time) {
		for i := 0; i < n; i++ {
			e := prefix + itoa(1000+i)
			if _, err := k.mdb().Exec(`INSERT INTO conversations(id,created_at,updated_at,number_id,outside_e164,matter_id,state,last_message_at)
				VALUES($1,$2,$2,$3,$4,$5,CASE WHEN $5::text IS NULL THEN 'triage' ELSE 'open' END,$6)`,
				uuid(), now, number, e, matter, newest.Add(-time.Duration(i)*time.Second)); err != nil {
				t.Fatal(err)
			}
		}
	}
	add("+1555556", 205, w.Matter, now)
	add("+1555557", 250, nil, now.Add(-time.Hour))
	seen := map[string]bool{}
	cursor := ""
	pages := 0
	for {
		var out struct {
			Data []convJSON `json:"data"`
			Next string     `json:"next"`
		}
		k.decode(k.want(k.do(coretest.Staff, "GET", "/api/conversations?cursor="+cursor, nil), http.StatusOK), &out)
		pages++
		for _, c := range out.Data {
			if c.MatterID == w.Matter {
				t.Fatal("a walled conversation is listed")
			}
			if seen[c.ID] {
				t.Fatalf("conversation %s listed twice", c.ID)
			}
			seen[c.ID] = true
		}
		if pages == 1 && len(out.Data) != 200 {
			t.Fatalf("first page has %d conversations, want 200", len(out.Data))
		}
		if out.Next == "" {
			break
		}
		cursor = out.Next
	}
	if len(seen) != 250 || pages != 2 {
		t.Fatalf("%d conversations on %d pages, want 250 on 2", len(seen), pages)
	}
	page := k.want(k.do(coretest.Staff, "GET", "/", nil), http.StatusOK)
	if !strings.Contains(page.Body, "Older conversations") {
		t.Fatal("the inbox page has no link to older conversations")
	}
}

// PRD 8.10: the matter's Texts tab links to the client portal's secure messages for that
// matter, through the core's address for the client-portal module's Messages matter tab.
func TestPRD810MatterTabLinksPortalMessages(t *testing.T) {
	k, w := setup(t)
	page := k.want(k.do(coretest.Staff, "GET", "/matter?matter_id="+w.Matter, nil), http.StatusOK)
	want := `href="/modules/client-portal/tabs/messages?matter_id=` + w.Matter + `" target="_top"`
	if !strings.Contains(page.Body, want) {
		t.Fatalf("the Texts tab has no link to the portal's secure messages: %s", page.Body)
	}
}
