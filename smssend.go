package texting

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/CharitonMedia/togavsu/pkg/modulekit"
	"golang.org/x/net/publicsuffix"
)

type smsSendInput struct {
	ContactID string  `json:"contact_id"`
	MatterID  string  `json:"matter_id"`
	ToE164    *string `json:"to_e164"`
	Body      string  `json:"body"`
	Kind      string  `json:"kind"`
	LinkKind  *string `json:"link_kind"`
	LinkID    *string `json:"link_id"`
}

func contractErr(code, msg string, extra map[string]any) map[string]any {
	e := map[string]any{"code": code, "message": msg}
	for k, v := range extra {
		e[k] = v
	}
	return map[string]any{"ok": false, "error": e}
}

// smsSend serves sms.send.v1 send. The caller is only ever the verified X-Togavsu-Sender,
// a repeat request_id returns the first answer, and every rule a staff text passes applies.
func (s *Server) smsSend(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, int64(maxBodyBytes)))
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	tol, err := s.skew()
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	sender, err := modulekit.VerifyWebhookSender(s.c.WebhookSecret, r.Header, body, time.Now(), tol)
	if err != nil || sender == "core" || sender != r.Header.Get("X-Togavsu-Contract-Consumer") ||
		r.Header.Get("X-Togavsu-Contract") != contractSend || r.Header.Get("X-Togavsu-Contract-Operation") != "send" {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"code": "unauthorized", "message": "The contract call isn't signed for sms.send.v1 send."})
		return
	}
	var env struct {
		RequestID string          `json:"request_id"`
		Input     json.RawMessage `json:"input"`
	}
	var outer map[string]json.RawMessage
	if json.Unmarshal(body, &outer) != nil || json.Unmarshal(body, &env) != nil || env.RequestID == "" || len(env.Input) == zero || len(outer) != two {
		writeJSON(w, http.StatusOK, contractErr("invalid_input", "The body must be exactly request_id and input.", nil))
		return
	}
	var prior []byte
	err = s.c.DB.QueryRowContext(r.Context(), `SELECT response FROM contract_requests WHERE sender=$1 AND request_id=$2`, sender, env.RequestID).Scan(&prior)
	if err == nil {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(prior)
		return
	}
	if err != sql.ErrNoRows {
		writeJSON(w, http.StatusOK, contractErr("unavailable", "Texting couldn't read its records. Try again.", nil))
		return
	}
	resp := s.smsSendWork(withSettingsCache(r.Context()), sender, env.RequestID, r.Header.Get(ContextHeader), env.Input)
	raw, _ := json.Marshal(resp)
	if code := respCode(resp); code != "unavailable" {
		if _, err := s.c.DB.ExecContext(r.Context(), `INSERT INTO contract_requests(sender,request_id,created_at,response) VALUES($1,$2,$3,$4) ON CONFLICT DO NOTHING`,
			sender, env.RequestID, s.now(), raw); err != nil {
			s.c.Log.Printf("texting: store sms.send.v1 answer: %v", err)
		}
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(raw)
}

func respCode(resp map[string]any) string {
	if e, ok := resp["error"].(map[string]any); ok {
		c, _ := e["code"].(string)
		return c
	}
	return ""
}

func (s *Server) smsSendWork(ctx context.Context, sender, requestID, tok string, raw json.RawMessage) map[string]any {
	var in smsSendInput
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	if err := dec.Decode(&in); err != nil {
		return contractErr("invalid_input", "The input isn't readable.", nil)
	}
	if in.ContactID == "" || in.MatterID == "" || strings.TrimSpace(in.Body) == "" {
		return contractErr("invalid_input", "contact_id, matter_id and body are required.", nil)
	}
	switch in.Kind {
	case kindLinkNotice, kindReminder, kindMessage:
	default:
		return contractErr("invalid_input", "kind must be link_notice, reminder or message.", nil)
	}
	hasKind := in.LinkKind != nil && *in.LinkKind != ""
	hasID := in.LinkID != nil && *in.LinkID != ""
	if hasKind != hasID {
		return contractErr("invalid_input", "link_kind and link_id go together.", nil)
	}
	if hasKind {
		switch *in.LinkKind {
		case "invoice", "plan", "payment_method", "signature":
		default:
			return contractErr("invalid_input", "link_kind must be invoice, plan, payment_method or signature.", nil)
		}
		if !strings.Contains(in.Body, "{link}") {
			return contractErr("invalid_input", "body needs {link} where the portal address goes.", nil)
		}
	}
	if msg := bodyAddressProblem(in.Body, hasKind); msg != "" {
		return contractErr("invalid_input", msg, nil)
	}
	// The forwarded viewer context decides access; without one, the module's own
	// service access applies, which never reaches a walled matter.
	if tok != "" {
		if _, err := s.verifyContext(ctx, tok, ""); err != nil {
			return contractErr("not_allowed", "The viewer context doesn't verify.", nil)
		}
	}
	if _, err := s.getMatter(ctx, tok, in.MatterID); err != nil {
		if isRefused(err) {
			return contractErr("not_allowed", "The matter isn't available to this caller.", nil)
		}
		return contractErr("unavailable", "Togavsu couldn't read the matter. Try again.", nil)
	}
	ps, err := s.parties(ctx, tok, "matter_id="+url.QueryEscape(in.MatterID))
	if err != nil {
		if isRefused(err) {
			return contractErr("not_allowed", "The matter isn't available to this caller.", nil)
		}
		return contractErr("unavailable", "Togavsu couldn't read the matter's parties. Try again.", nil)
	}
	onMatter := false
	for _, p := range ps {
		if p.ContactID == in.ContactID {
			onMatter = true
		}
	}
	if !onMatter {
		return contractErr("invalid_input", "The contact isn't a party on the matter.", nil)
	}
	phones, err := s.contactPhones(ctx, tok, in.ContactID)
	if err != nil {
		if isRefused(err) {
			return contractErr("not_allowed", "The contact isn't available to this caller.", nil)
		}
		return contractErr("unavailable", "Togavsu couldn't read the contact's phones. Try again.", nil)
	}
	to := ""
	if in.ToE164 != nil && *in.ToE164 != "" {
		want := *in.ToE164
		if !validE164(want) {
			return contractErr("not_contact_number", "to_e164 isn't in E.164 form.", nil)
		}
		for _, p := range phones {
			if normalizeE164(p.E164) == want {
				to = want
			}
		}
		if to == "" {
			return contractErr("not_contact_number", "to_e164 isn't one of the contact's saved phone numbers.", nil)
		}
	} else {
		to = mobileNumber(phones)
		if to == "" {
			return contractErr("no_number", "The contact has no mobile number.", nil)
		}
	}
	body := in.Body
	if hasKind {
		// The address always comes from the core (CORE-42). For signature, link_id is the
		// signing request id and the core gives its portal signing page, which needs the
		// portal sign-in; Texting never builds an address or takes one from the caller.
		link, err := s.portalLink(ctx, tok, *in.LinkKind, *in.LinkID)
		if err != nil {
			if isRefused(err) {
				return contractErr("not_found", "The client portal has no address for that record.", nil)
			}
			// The core won't give this link: a core that doesn't serve the kind refuses it as
			// a validation error (400), and a core that serves it answers 409 when the record
			// has no portal page right now, such as a signing link while the signing module
			// (lawpay-docuseal) or the client portal is off, or the firm's web address isn't
			// set. Neither clears up on a retry of this request, so nothing is sent.
			var ae *apiError
			if errors.As(err, &ae) && (ae.Status == http.StatusBadRequest && ae.Code == "validation" || ae.Status == http.StatusConflict) {
				return contractErr("invalid_input", "Togavsu doesn't give a client portal address for that link_kind or link_id, so nothing was sent.", nil)
			}
			return contractErr("unavailable", "Togavsu couldn't give the client portal address. Try again.", nil)
		}
		body = strings.ReplaceAll(body, "{link}", link)
	}
	userID := ""
	if tok != "" {
		v, _ := s.verifyContext(ctx, tok, "")
		userID = v.UserID
	}
	res, err := s.sendText(ctx, outText{To: to, ContactID: in.ContactID, MatterID: in.MatterID, Body: body, Kind: in.Kind,
		SentBy: byModule, Module: sender, UserID: userID, Automated: true, RequestKey: "contract:" + sender + ":" + requestID, Token: tok})
	if err != nil {
		// A text Texting stored keeps its message_id in the answer, so the consumer can
		// match it; a temporary failure is unavailable and a retry with the same
		// request_id sends that same text again, at most once.
		var extra map[string]any
		if res.MessageID != "" {
			extra = map[string]any{"message_id": res.MessageID}
		}
		var ie *inputError
		if errors.As(err, &ie) {
			switch ie.Code {
			case "no_consent", "opted_out", "no_number", "texting_off":
				return contractErr(ie.Code, ie.Msg, extra)
			case "filed_elsewhere":
				return contractErr("not_allowed", ie.Msg, nil)
			}
			if ie.Retry {
				return contractErr("unavailable", ie.Msg+" Try again.", extra)
			}
			if ie.Status < http.StatusInternalServerError || ie.Status == http.StatusBadGateway {
				return contractErr("invalid_input", ie.Msg, extra)
			}
		}
		if res.MessageID != "" {
			return contractErr("unavailable", "The provider didn't take the text. Try again.", extra)
		}
		return contractErr("unavailable", "Texting couldn't send the text. Try again.", nil)
	}
	if res.Status == statusScheduled && res.SendAt != nil {
		return contractErr("quiet_hours", "It's quiet hours. The text is queued and goes when they end.",
			map[string]any{"message_id": res.MessageID, "send_at": res.SendAt.UTC().Format(time.RFC3339)})
	}
	status := statusQueued
	switch res.Status {
	case statusSent, statusDelivered:
		status = statusSent
	case statusQueued:
	case statusFailed, statusUndeliver:
		return contractErr("invalid_input", "The provider couldn't deliver the text.", map[string]any{"message_id": res.MessageID})
	default:
		// Only a text the provider took is a success; anything else is refused above.
		return contractErr("unavailable", "The text hasn't gone to the provider yet. Try again.", map[string]any{"message_id": res.MessageID})
	}
	return map[string]any{"ok": true, "result": map[string]any{"message_id": res.MessageID, "status": status}}
}

// bodyAddressProblem is why a sms.send.v1 body can't go, or "". Every text is kept on the
// matter as a record, so a body may carry a web address only over https, and a body with
// a link_kind carries no address of its own: its one link is the core's portal page,
// which goes where body has {link} (sms.send.v1, Signing links). That covers an address
// written without a scheme, such as docuseal.example/s/abc or www.example.com.
func bodyAddressProblem(body string, linked bool) string {
	lower := strings.ToLower(body)
	if strings.Contains(lower, "http://") {
		return "body has an http:// address. A text may carry a web address only over https."
	}
	if linked && hasWebAddress(body) {
		return "A text with a link_kind carries no web address of its own. Put {link} where the portal page goes and Togavsu gives its address."
	}
	return ""
}

// hostLike is a domain-like token: dot-separated labels ending in a letters-only
// top-level label, which is its group hostTLD.
var hostLike = regexp.MustCompile(`(?i)(?:[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?\.)+([a-z]{2,24})`)

var hostTLD = one

// emailLike is an email address. A whole email address is no web address, so it is taken
// out of the body before the host scan (mary.law@firm.com, billing.info@firm.com), unless
// a path or port follows it (office@docuseal.example/s/abc), which makes it one.
var emailLike = regexp.MustCompile(`(?i)[a-z0-9._%+'-]+@(?:[a-z0-9](?:[a-z0-9-]*[a-z0-9])?\.)+[a-z]{2,24}`)

// reservedTLDs are the names set aside for tests and examples (RFC 2606, RFC 6761), which
// the public suffix list leaves out but texts about test systems use as hosts.
var reservedTLDs = map[string]bool{"example": true, "test": true, "invalid": true, "localhost": true}

// addressTLDs are top-level domains that end a web address even when written in title
// case (Example.Com). Any other real top-level domain written in title case is read as
// prose: a citation (Mo.Ct.App., Ct.App.) or words typed without a space (U.S.Bank,
// St.Louis/KC).
var addressTLDs = map[string]bool{"com": true, "net": true, "org": true, "gov": true, "edu": true, "io": true}

// realTLD is whether tld is a top-level domain on the public suffix list's ICANN section,
// or one of the reserved names.
func realTLD(tld string) bool {
	tld = strings.ToLower(tld)
	if reservedTLDs[tld] {
		return true
	}
	_, icann := publicsuffix.PublicSuffix("x." + tld)
	return icann
}

// titleCase is whether a label is written as a word starts a sentence: one capital letter
// and the rest small letters (App, Bank, Louis).
func titleCase(label string) bool {
	return len(label) >= two && strings.ToUpper(label[:one]) == label[:one] && strings.ToLower(label[one:]) == label[one:] &&
		strings.ToLower(label[:one]) != label[:one]
}

// pathAfter is whether s, the text right after a host-like token, starts with a path, a
// query, a fragment or a port.
func pathAfter(s string) bool {
	switch {
	case s == "":
		return false
	case s[zero] == '/':
		return true
	case s[zero] == '?' || s[zero] == '#' || s[zero] == ':':
		return len(s) > one && !strings.ContainsAny(s[one:two], " \t\r\n") && (s[zero] != ':' || s[one] >= '0' && s[one] <= '9')
	}
	return false
}

// stripEmails blanks out every whole email address in body that no path or port follows.
func stripEmails(body string) string {
	var b strings.Builder
	last := zero
	for _, loc := range emailLike.FindAllStringIndex(body, -one) {
		if pathAfter(body[loc[one]:]) {
			continue
		}
		b.WriteString(body[last:loc[zero]])
		b.WriteString(strings.Repeat(" ", loc[one]-loc[zero]))
		last = loc[one]
	}
	b.WriteString(body[last:])
	return b.String()
}

// wordChar is whether c can continue a host label, so a token that runs on past its
// top-level label (foo.bar123) isn't read as a host ending in it.
func wordChar(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_'
}

// hasWebAddress is whether body holds a web address: a scheme ("://"), an IP address, a
// "www." host, a host ending in a real top-level domain (mysite.ai, rb.gy, example.de), or
// a domain-like token followed by a path, query, fragment or port (sign.example.zz?id=abc,
// sign.example.zz:8443). Whole email addresses are left out first. A token whose last
// label is written in title case is prose, not an address, unless that label is a plain
// address ending such as Com: "Dr.Smith", "St.Louis/KC", "U.S.Bank", "Mo.Ct.App." and
// "Mo.App. E.D." hold none, nor do "9:30 a.m.", "contract.pdf" or "$1,250.00".
func hasWebAddress(body string) bool {
	lower := strings.ToLower(body)
	if strings.Contains(lower, "://") || strings.Contains(lower, "www.") || ipLike.MatchString(body) {
		return true
	}
	scan := stripEmails(body)
	for _, m := range hostLike.FindAllStringSubmatchIndex(scan, -one) {
		end := m[one]
		if end < len(scan) && wordChar(scan[end]) {
			continue
		}
		written := scan[m[hostTLD*two]:m[hostTLD*two+one]]
		if titleCase(written) && !addressTLDs[strings.ToLower(written)] {
			continue
		}
		if pathAfter(scan[end:]) || realTLD(written) {
			return true
		}
	}
	return false
}

// ipLike is a dotted IPv4 address.
var ipLike = regexp.MustCompile(`\b\d{1,3}\.\d{1,3}\.\d{1,3}\.\d{1,3}\b`)
