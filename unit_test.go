package texting

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestQuietHoursCrossMidnight(t *testing.T) {
	loc, err := time.LoadLocation("America/Chicago")
	if err != nil {
		t.Fatal(err)
	}
	values := map[string]string{"quiet_hours_start": "20:00", "quiet_hours_end": "08:00"}
	for _, tc := range []struct {
		at    time.Time
		quiet bool
		until time.Time
	}{
		{time.Date(2026, 5, 4, 21, 0, 0, 0, loc), true, time.Date(2026, 5, 5, 8, 0, 0, 0, loc)},
		{time.Date(2026, 5, 5, 6, 59, 0, 0, loc), true, time.Date(2026, 5, 5, 8, 0, 0, 0, loc)},
		{time.Date(2026, 5, 5, 8, 0, 0, 0, loc), false, time.Time{}},
		{time.Date(2026, 5, 5, 19, 59, 0, 0, loc), false, time.Time{}},
		// The night clocks go back still ends at 8:00 AM local time.
		{time.Date(2026, 10, 31, 23, 0, 0, 0, loc), true, time.Date(2026, 11, 1, 8, 0, 0, 0, loc)},
	} {
		until, quiet, err := quietUntil(values, tc.at.UTC(), loc)
		if err != nil || quiet != tc.quiet || !until.Equal(tc.until) {
			t.Errorf("%v: quiet %v until %v (%v), want %v %v", tc.at, quiet, until, err, tc.quiet, tc.until)
		}
	}
	same := map[string]string{"quiet_hours_start": "08:00", "quiet_hours_end": "08:00"}
	if _, quiet, _ := quietUntil(same, time.Now(), loc); quiet {
		t.Error("equal start and end means no quiet hours")
	}
	day := map[string]string{"quiet_hours_start": "12:00", "quiet_hours_end": "13:00"}
	if _, quiet, _ := quietUntil(day, time.Date(2026, 5, 5, 12, 30, 0, 0, loc), loc); !quiet {
		t.Error("a daytime window isn't quiet inside it")
	}
	if _, _, err := quietUntil(map[string]string{"quiet_hours_start": "8pm", "quiet_hours_end": "08:00"}, time.Now(), loc); err == nil {
		t.Error("a bad time isn't refused")
	}
}

func TestParseOffsets(t *testing.T) {
	got, err := parseOffsets("1d, 2h")
	if err != nil || len(got) != 2 || got[0].D != 24*time.Hour || got[1].D != 2*time.Hour {
		t.Fatalf("1d,2h: %+v %v", got, err)
	}
	got, err = parseOffsets("-3d,0d,7d")
	if err != nil || len(got) != 3 || got[0].D != -72*time.Hour || got[0].Key != "-3d" || got[1].D != 0 || got[2].D != 168*time.Hour {
		t.Fatalf("-3d,0d,7d: %+v %v", got, err)
	}
	for _, bad := range []string{"3x", "d", "1.5h", "abc"} {
		if _, err := parseOffsets(bad); err == nil {
			t.Errorf("%q isn't refused", bad)
		}
	}
}

// MOD-TXT-04: the opt-out words count only alone in the message, in any case,
// with trailing punctuation allowed.
func TestKeywords(t *testing.T) {
	kind := func(w string) string {
		switch {
		case w == "":
			return ""
		case contains(stopWords, w):
			return "stop"
		case contains(startWords, w):
			return "start"
		case contains(helpWords, w):
			return "help"
		}
		return "other"
	}
	for in, want := range map[string]string{
		"stop": "stop", " STOP ": "stop", "StopAll": "stop", "unsubscribe": "stop", "cancel": "stop", "END": "stop", "quit": "stop", "stop.": "stop",
		"START": "start", "unstop": "start", "Yes": "start", "help": "help",
		"please stop texting": "", "can I cancel my appointment": "", "": "",
	} {
		if got := kind(keyword(in)); got != want {
			t.Errorf("keyword(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestPhoneNumbers(t *testing.T) {
	for in, want := range map[string]string{"(555) 555-0100": "+15555550100", "+1 555 555 0100": "+15555550100", "+44 20 7946 0000": "+442079460000", "": ""} {
		if got := normalizeE164(in); got != want {
			t.Errorf("normalizeE164(%q) = %q", in, got)
		}
	}
	if !validE164("+15555550100") || validE164("5555550100") || validE164("+1") || validE164("+1555555010x") {
		t.Error("validE164")
	}
	if displayPhone("+15555550100") != "(555) 555-0100" || displayPhone("+442079460000") != "+442079460000" {
		t.Error("displayPhone")
	}
}

func TestMoney(t *testing.T) {
	for cents, want := range map[int64]string{12500: "$125.00", 5: "$0.05", 123456789: "$1,234,567.89", -250: "-$2.50"} {
		if got := money(cents); got != want {
			t.Errorf("money(%d) = %q, want %q", cents, got, want)
		}
	}
}

func TestCheckSettings(t *testing.T) {
	if err := checkSettings(map[string]string{"quiet_hours_start": "20:00", "event_reminder_offsets": "1d,2h", "unmatched_media_days": "30"}); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []map[string]string{
		{"quiet_hours_end": "25:00"},
		{"event_reminder_offsets": "tomorrow"},
		{"unmatched_media_days": "0"},
		{"invoice_reminder_text": "Pay invoice {number}"},
	} {
		if err := checkSettings(bad); err == nil {
			t.Errorf("%v isn't refused", bad)
		}
	}
}

func TestFillLeavesUnknownPlaceholders(t *testing.T) {
	got := fill("Reminder from {firm_name}: {event_label}{location_part}.", map[string]string{"firm_name": "Example Law LLC", "event_label": "Hearing", "location_part": ""})
	if got != "Reminder from Example Law LLC: Hearing." {
		t.Fatal(got)
	}
}

func TestParseDeliveryEnvelopes(t *testing.T) {
	it, err := parseDelivery([]byte(`{"contract":"sms.provider.v1","event":"message.received","event_id":"e1","occurred_at":"2026-05-05T10:00:00Z","data":{"body":"hi"}}`))
	if err != nil || it.Contract != contractProvider || it.Action != "message.received" || !strings.Contains(string(it.Payload), "hi") {
		t.Fatalf("binding: %+v %v", it, err)
	}
	it, err = parseDelivery([]byte(`{"id":"e2","action":"payments.plan_offered","record_type":"payment_plan","record_id":"p1","matter_id":"m1"}`))
	if err != nil || it.RecordID != "p1" || !strings.Contains(string(it.Payload), `"matter_id":"m1"`) {
		t.Fatalf("core: %+v %v", it, err)
	}
	if _, err := parseDelivery([]byte(`{"contract":"sms.provider.v1","id":"e3","consumer_id":"someone-else","action":"x","payload":{}}`)); err == nil {
		t.Fatal("a targeted event for another module isn't refused")
	}
}

// PRD 13.2: Cursor isn't used to build this module, so no workflow runs the Cursor CLI or
// asks for its key.
func TestPRD132NoCursorWorkflow(t *testing.T) {
	files, err := filepath.Glob(filepath.Join(".forgejo", "workflows", "*"))
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		text := strings.ToLower(string(b))
		if strings.Contains(text, "cursor-agent") || strings.Contains(text, "cursor_api_key") {
			t.Errorf("%s still runs the Cursor lane", f)
		}
	}
	if _, err := os.Stat(filepath.Join(".forgejo", "workflows", "lane.yml")); !os.IsNotExist(err) {
		t.Error("the Cursor lane workflow is still here")
	}
}

// A send that failed for a temporary reason is no_answer only when it may have reached
// the provider: no answer came back, or a 5xx after the call was sent. The provider's own
// refusal in its envelope and a 429 sent nothing.
func TestMaybeSent(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{"no answer at all", errors.New("connection reset"), true},
		{"the core didn't answer", &apiError{Code: "core_unavailable", Status: http.StatusServiceUnavailable}, true},
		{"a 502 after the call", &apiError{Code: "unavailable", Status: http.StatusBadGateway}, true},
		{"an answer Texting can't read", &apiError{Code: "invalid_response", Status: http.StatusBadGateway}, true},
		{"the provider refused as unavailable", &apiError{Code: "unavailable", Status: http.StatusServiceUnavailable, Answered: true}, false},
		{"slow down", &apiError{Code: "unavailable", Status: http.StatusTooManyRequests}, false},
	} {
		if got := maybeSent(tc.err); got != tc.want {
			t.Errorf("%s: maybeSent %v, want %v", tc.name, got, tc.want)
		}
	}
	if !retryableFailure(statusFailed, codeNoAnswer, "", true) || neverReached(statusFailed, codeNoAnswer, "") || !mayHaveGone(statusFailed, codeNoAnswer, "") {
		t.Error("a no_answer text goes again only through its own provider")
	}
	if retryableFailure(statusFailed, codeNoAnswer, "", false) {
		t.Error("a no_answer text goes again after its provider may have forgotten the request")
	}
	if !retryableFailure(statusFailed, codeUnavailable, "", false) || !retryableFailure(statusFailed, codeShareLinkUnavailable, "", false) {
		t.Error("a text that sent nothing can't go again after 7 days")
	}
	old := priorMsg{res: sendResult{Status: statusSending}}
	if old.resend() || !old.stale() {
		t.Error("a text stopped while being handed over more than 7 days ago is sent again")
	}
	old.fresh = true
	if !old.resend() || old.stale() {
		t.Error("a text stopped while being handed over isn't sent again within 7 days")
	}
	if !neverReached(statusFailed, codeUnavailable, "") || mayHaveGone(statusFailed, codeUnavailable, "") || !neverReached(statusFailed, codeShareLinkUnavailable, "") {
		t.Error("an unavailable text never reached the provider")
	}
	if !mayHaveGone(statusSending, "", "") || neverReached(statusSending, "", "") {
		t.Error("a text stopped while being handed over may have gone")
	}
	if answerLost(textFacts{Direction: "out", Status: statusFailed, ErrorCode: codeUnavailable}) || !answerLost(textFacts{Direction: "out", Status: statusFailed, ErrorCode: codeNoAnswer}) {
		t.Error("only a no_answer text is filed as possibly sent")
	}
}

// The core forwards a provider's answer whatever its status, and answers 409 conflict
// itself, outside any envelope, when the provider didn't answer the forwarded call
// (togavsu internal/modules/contracts.go, "provider did not answer"), as
// application/problem+json. That is a send that may have gone: temporary and no_answer.
// A provider's own refusal forwarded in its envelope still sent nothing.
func TestProviderNoAnswerFromCore(t *testing.T) {
	answer := func(status int, ctype, body string) error {
		core := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", ctype)
			w.WriteHeader(status)
			_, _ = w.Write([]byte(body))
		}))
		defer core.Close()
		s := New(Config{Core: core.URL, Token: "synthetic-token-" + t.Name()})
		return s.providerCall(context.Background(), "sms-fake-a", "send", "req-1", map[string]any{}, nil)
	}
	err := answer(http.StatusConflict, "application/problem+json", `{"code":"conflict","message":"provider did not answer"}`+"\n")
	var ae *apiError
	if !errors.As(err, &ae) || !ae.NoAnswer || !temporary(err) || !maybeSent(err) {
		t.Fatalf("the core's 409 for a provider that didn't answer: %#v", err)
	}
	if strings.Contains(ae.Message, "provider did not answer") || ae.Status < http.StatusInternalServerError {
		t.Fatalf("the core's own words or status reached the answer: %#v", ae)
	}
	// The only other 409 the core gives there, before anything is sent, is over-reported
	// the same way.
	if err := answer(http.StatusConflict, "application/problem+json", `{"code":"conflict","message":"module runtime is not available"}`); !maybeSent(err) {
		t.Fatalf("module runtime not available: %#v", err)
	}
	err = answer(http.StatusOK, "application/json", `{"ok":false,"error":{"code":"unavailable","message":"busy"}}`)
	if !temporary(err) || maybeSent(err) {
		t.Fatalf("a provider's own unavailable refusal: %#v", err)
	}
	// Another 409 code (an Idempotency-Key reused with another body) isn't this one.
	if err := answer(http.StatusConflict, "application/problem+json", `{"code":"idempotency_conflict","message":"key reused"}`); errors.As(err, &ae) && ae.NoAnswer {
		t.Fatalf("idempotency_conflict read as no answer: %#v", err)
	}
}

// Review fix: a sms.send.v1 body with a link_kind carries no web address of its own, with
// or without a scheme, and ordinary sentences still pass.
func TestBodyAddressProblem(t *testing.T) {
	for _, body := range []string{
		"Sign at {link} or docuseal.example/s/abc",
		"Sign at {link} or sign.example.test/s/abc",
		"Pay at {link} or example.com",
		"Pay at {link} or Pay.Example.COM",
		"Sign at {link} or www.example.net",
		"Sign at {link} or https://sign.example.test/s/abc",
		"Sign at {link} or HTTPS://sign.example.test/s/abc",
		"Sign at {link} or 203.0.113.9/s/abc",
		"Sign at {link} or office@docuseal.example/s/abc",
		"Pay at {link} or http://example.test/pay",
		"Pay at {link} or mysite.ai",
		"Pay at {link} or pay.me",
		"Pay at {link} or example.de",
		"Pay at {link} or shop.store",
		"Pay at {link} or rb.gy",
		"Pay at {link} or Example.Com",
		"Sign at {link} or sign.example.zz?id=abc",
		"Sign at {link} or sign.example.zz:8443",
		"Sign at {link} or sign.example.zz#top",
		"Sign at {link} or mary.law@firm.com/s/abc",
	} {
		if bodyAddressProblem(body, true) == "" {
			t.Errorf("%q with a link_kind passed, want refused", body)
		}
	}
	for _, body := range []string{
		"Pay at {link}",
		"Dr. Smith will see you at 9 a.m. on Monday.",
		"Your hearing is at 1:30 p.m. Bring your I.D., e.g. a license.",
		"We met with Dr.Smith in St.Louis about the U.S.Bank account.",
		"Invoice No. 4.5 is attached as invoice.pdf; questions to office@example.com.",
		"The balance is $1,250.00. Thanks.Please call us.",
		"Pay at {link}. Questions to mary.law@firm.com or billing.info@firm.com.",
		"The ruling (Mo.Ct.App.) follows Smith v. Jones, 600 S.W.3d 1 (Mo. App. W.D. 2020).",
		"See the Mo.App. E.D. opinion and the Ct.App. order.",
		"We have offices in St.Louis/KC.",
		"Case 2:24-cv-123: the balance is $1,250.00, due at 9:30 a.m.",
		"Sign contract.pdf at {link} under RSMo. § 474.395.",
		"Did you get contract.pdf? Sign at {link}.",
	} {
		if msg := bodyAddressProblem(body, true); msg != "" {
			t.Errorf("%q refused: %s", body, msg)
		}
	}
	// Without a link_kind only http:// is refused.
	if bodyAddressProblem("Directions: https://example.test/map or example.com", false) != "" {
		t.Error("an https address in a text with no link_kind was refused")
	}
	if bodyAddressProblem("See http://example.test/letter", false) == "" {
		t.Error("an http address in a text with no link_kind passed")
	}
}
