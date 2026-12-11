package texting

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/CharitonMedia/togavsu-texting/internal/ids"
)

// ContextHeader carries a viewer's context token on calls back to the core.
const ContextHeader = "X-Togavsu-Context-Token"

type apiError struct {
	Code    string
	Message string
	Status  int
	// Answered is true when a provider answered the call itself with an error in the
	// contract's response envelope, so the request reached it and was refused there.
	Answered bool
	// NoAnswer is true when the core said the provider didn't answer a forwarded contract
	// call (providerCall), so the request may have reached it.
	NoAnswer bool
}

func (e *apiError) Error() string { return e.Message }

func isNotFound(err error) bool {
	var e *apiError
	return errors.As(err, &e) && (e.Status == http.StatusNotFound || e.Code == "not_found")
}

func isRefused(err error) bool {
	var e *apiError
	return errors.As(err, &e) && (e.Status == http.StatusNotFound || e.Status == http.StatusForbidden)
}

type requestIDKey struct{}

func withRequestID(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, requestIDKey{}, id)
}

func stableID(key string) string {
	sum := sha256.Sum256([]byte(key))
	sum[uuidSecond] = (sum[uuidSecond] & uuidVersionMask) | uuidVersion
	sum[uuidThird] = (sum[uuidThird] & uuidVariantMask) | uuidVariant
	return fmt.Sprintf("%x-%x-%x-%x-%x", sum[:uuidFirst], sum[uuidFirst:uuidSecond], sum[uuidSecond:uuidThird], sum[uuidThird:uuidFourth], sum[uuidFourth:uuidEnd])
}

func (s *Server) request(ctx context.Context, method, path, tok string, hdr map[string]string, body io.Reader) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(s.c.Core, "/")+path, body)
	if err != nil {
		return nil, err
	}
	if tok != "" {
		req.Header.Set(ContextHeader, tok)
	}
	req.Header.Set("Authorization", "Bearer "+s.c.Token)
	if key, _ := ctx.Value(requestIDKey{}).(string); key != "" && method != http.MethodGet {
		req.Header.Set("Idempotency-Key", stableID(key+method+path+hdr["Content-Range"]))
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := s.c.HTTP.Do(req)
	if err != nil {
		s.c.Log.Printf("texting: core %s %s: unreachable", method, redactPath(path))
		return nil, &apiError{Code: "core_unavailable", Message: "Togavsu didn't answer. Try again in a minute.", Status: http.StatusServiceUnavailable}
	}
	return resp, nil
}

// redactPath keeps query strings, which may hold a phone number, out of logs.
func redactPath(p string) string {
	if i := strings.IndexByte(p, '?'); i >= zero {
		return p[:i]
	}
	return p
}

func (s *Server) call(ctx context.Context, method, path, tok string, in, out any) error {
	var body io.Reader
	hdr := map[string]string{}
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
		hdr["Content-Type"] = "application/json"
	}
	resp, err := s.request(ctx, method, path, tok, hdr, body)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, int64(maxBodyBytes)))
	if err != nil {
		return err
	}
	if resp.StatusCode >= httpClientFloor {
		var e struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		}
		_ = json.Unmarshal(raw, &e)
		if e.Message == "" {
			e.Message = http.StatusText(resp.StatusCode)
		}
		return &apiError{Code: e.Code, Message: e.Message, Status: resp.StatusCode}
	}
	if out == nil || len(raw) == zero || resp.StatusCode == http.StatusNoContent {
		return nil
	}
	return json.Unmarshal(raw, out)
}

// coreList follows the core cursor rather than assuming its first page is complete.
func (s *Server) coreList(ctx context.Context, path, tok string) ([]json.RawMessage, error) {
	all := []json.RawMessage{}
	cursor := ""
	seen := map[string]bool{}
	for {
		q := path
		if cursor != "" {
			sep := "?"
			if strings.Contains(path, "?") {
				sep = "&"
			}
			q += sep + "cursor=" + url.QueryEscape(cursor)
		}
		var page struct {
			Data []json.RawMessage `json:"data"`
			Page struct {
				Next string `json:"next_cursor"`
			} `json:"page"`
			Next string `json:"next_cursor"`
		}
		if err := s.call(ctx, http.MethodGet, q, tok, nil, &page); err != nil {
			return nil, err
		}
		all = append(all, page.Data...)
		cursor = page.Page.Next
		if cursor == "" {
			cursor = page.Next
		}
		if cursor == "" {
			return all, nil
		}
		if seen[cursor] {
			return nil, errors.New("core repeated a page cursor")
		}
		seen[cursor] = true
	}
}

// contractStatus maps a contract error code to the HTTP status of a module endpoint.
func contractStatus(code string) int {
	switch code {
	case "not_found":
		return http.StatusNotFound
	case "not_allowed":
		return http.StatusForbidden
	case "invalid_input", "too_large":
		return http.StatusUnprocessableEntity
	case "unavailable":
		return http.StatusServiceUnavailable
	default:
		return http.StatusConflict
	}
}

// providerCall posts an operation to one named sms.provider.v1 provider and decodes its result.
func (s *Server) providerCall(ctx context.Context, provider, operation, requestID string, input, out any) error {
	if requestID == "" {
		requestID = ids.New()
	}
	b, err := json.Marshal(map[string]any{"request_id": requestID, "input": input})
	if err != nil {
		return err
	}
	resp, err := s.request(ctx, http.MethodPost, "/api/v1/modules/contracts/"+url.PathEscape(contractProvider)+"/"+url.PathEscape(operation),
		"", map[string]string{"Content-Type": "application/json", "X-Togavsu-Contract-Provider": provider}, bytes.NewReader(b))
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	if resp.StatusCode >= httpClientFloor {
		var e struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		}
		_ = json.Unmarshal(raw, &e)
		if resp.StatusCode == http.StatusConflict && e.Code == coreConflict {
			// The core forwards the provider's own answer, envelope and all, whatever its
			// status. It answers 409 conflict itself, with no envelope, when the provider
			// didn't answer the forwarded call at all ("provider did not answer": the
			// connection failed or dropped, possibly after the provider took the request)
			// and, before forwarding anything, when the module runtime isn't available. The
			// two can't be told apart without reading the core's message, so both count as
			// no answer: a send may have gone, and nothing about it is final.
			return &apiError{Code: codeUnavailable, Message: "The texting provider didn't answer. Try again in a minute.", Status: http.StatusBadGateway, NoAnswer: true}
		}
		if e.Code == "" {
			e.Code = "unavailable"
		}
		if e.Message == "" {
			e.Message = "The texting provider didn't answer. Try again in a minute."
		}
		return &apiError{Code: e.Code, Message: e.Message, Status: resp.StatusCode}
	}
	var wrap struct {
		OK     *bool           `json:"ok"`
		Result json.RawMessage `json:"result"`
		Error  *struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(raw, &wrap); err != nil || wrap.OK == nil {
		return &apiError{Code: "invalid_response", Message: "The texting provider sent an answer Texting can't read.", Status: http.StatusBadGateway}
	}
	if !*wrap.OK {
		code, msg := "unavailable", "The texting provider refused the request."
		if wrap.Error != nil {
			code, msg = wrap.Error.Code, wrap.Error.Message
		}
		return &apiError{Code: code, Message: msg, Status: contractStatus(code), Answered: true}
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(wrap.Result, out)
}

// providersLinked lists the sms.provider.v1 providers the admin linked to texting.
func (s *Server) providersLinked(ctx context.Context) ([]string, error) {
	resp, err := s.request(ctx, http.MethodGet, "/api/v1/modules/contracts/"+url.PathEscape(contractProvider)+"/providers", "", nil, nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, int64(maxBodyBytes)))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= httpClientFloor {
		return nil, &apiError{Code: "core_unavailable", Message: "Togavsu couldn't list the linked texting providers.", Status: http.StatusServiceUnavailable}
	}
	var out struct {
		Data      []string `json:"data"`
		Providers []string `json:"providers"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		var arr []string
		if err2 := json.Unmarshal(raw, &arr); err2 == nil {
			return arr, nil
		}
		return nil, err
	}
	if out.Data != nil {
		return out.Data, nil
	}
	return out.Providers, nil
}

type matterBrief struct {
	ID     string `json:"id"`
	Number string `json:"number"`
	Name   string `json:"name"`
	Status string `json:"status"`
}

func (m matterBrief) Label() string {
	if m.Number == "" {
		return m.Name
	}
	return m.Number + " " + m.Name
}

func (s *Server) getMatter(ctx context.Context, tok, id string) (matterBrief, error) {
	var m matterBrief
	if err := s.call(ctx, http.MethodGet, "/api/v1/matters/"+url.PathEscape(id), tok, nil, &m); err != nil {
		return matterBrief{}, err
	}
	return m, nil
}

// coreContact is the part of a core contact the texting screens name.
type coreContact struct {
	ID               string `json:"id"`
	FullName         string `json:"full_name"`
	DisplayName      string `json:"display_name"`
	GivenName        string `json:"given_name"`
	FamilyName       string `json:"family_name"`
	OrganizationName string `json:"organization_name"`
}

func (c coreContact) Name() string {
	for _, n := range []string{c.DisplayName, c.FullName, strings.TrimSpace(c.GivenName + " " + c.FamilyName), c.OrganizationName} {
		if strings.TrimSpace(n) != "" {
			return strings.TrimSpace(n)
		}
	}
	return "Unnamed contact"
}

func (s *Server) getContact(ctx context.Context, tok, id string) (coreContact, error) {
	var c coreContact
	err := s.call(ctx, http.MethodGet, "/api/v1/contacts/"+url.PathEscape(id), tok, nil, &c)
	return c, err
}

type contactPhone struct {
	ID        string `json:"id"`
	ContactID string `json:"contact_id"`
	E164      string `json:"e164"`
	Label     string `json:"label"`
	Primary   bool   `json:"primary"`
}

func (s *Server) contactPhones(ctx context.Context, tok, contactID string) ([]contactPhone, error) {
	rows, err := s.coreList(ctx, "/api/v1/contact-phones?contact_id="+url.QueryEscape(contactID), tok)
	if err != nil {
		return nil, err
	}
	out := []contactPhone{}
	for _, raw := range rows {
		var p contactPhone
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, err
		}
		if p.ContactID == "" || p.ContactID == contactID {
			out = append(out, p)
		}
	}
	return out, nil
}

// mobileNumber is the contact's mobile phone: a mobile or cell label, the primary first.
func mobileNumber(phones []contactPhone) string {
	best := ""
	for _, p := range phones {
		label := strings.ToLower(strings.TrimSpace(p.Label))
		mobile := false
		for _, l := range mobileLabels {
			if label == l {
				mobile = true
			}
		}
		if !mobile {
			continue
		}
		if p.Primary || best == "" {
			best = normalizeE164(p.E164)
			if p.Primary {
				return best
			}
		}
	}
	return best
}

type matterParty struct {
	ID        string `json:"id"`
	MatterID  string `json:"matter_id"`
	ContactID string `json:"contact_id"`
	Role      string `json:"role"`
	Primary   bool   `json:"primary"`
}

func (s *Server) parties(ctx context.Context, tok, query string) ([]matterParty, error) {
	rows, err := s.coreList(ctx, "/api/v1/matter-parties?"+query, tok)
	if err != nil {
		return nil, err
	}
	out := []matterParty{}
	for _, raw := range rows {
		var p matterParty
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, nil
}

// primaryClient is the matter's primary client party, else its only client party.
func primaryClient(ps []matterParty) string {
	clients := []string{}
	for _, p := range ps {
		if !strings.EqualFold(p.Role, "client") {
			continue
		}
		if p.Primary {
			return p.ContactID
		}
		clients = append(clients, p.ContactID)
	}
	if len(clients) == one {
		return clients[zero]
	}
	return ""
}

// phoneContact is one contact the core's phone lookup found: its id, and whether it is a
// party on a matter walled from Texting (has_hidden_matters), which the lookup and the
// matter parties list otherwise leave out without saying so.
type phoneContact struct {
	ID     string
	Hidden bool
}

// lookupPhone is every contact holding the number, from the core's CORE-43 lookup
// (GET /api/v1/contacts/lookup-phone) with Texting's own bearer. The core returns a
// contact whose only matters are walled from Texting too, with no matter, so the matcher
// can still name the contact and leave the text in triage. Only the matcher uses it: a
// viewer's read goes through contactsByPhone, where the core's contact access applies.
func (s *Server) lookupPhone(ctx context.Context, e164 string) ([]phoneContact, error) {
	if !validE164(e164) {
		return []phoneContact{}, nil
	}
	var out struct {
		Data []struct {
			ContactID        string `json:"contact_id"`
			HasHiddenMatters bool   `json:"has_hidden_matters"`
		} `json:"data"`
	}
	if err := s.call(ctx, http.MethodGet, "/api/v1/contacts/lookup-phone?"+url.Values{"e164": {e164}}.Encode(), "", nil, &out); err != nil {
		return nil, err
	}
	found := make([]phoneContact, zero, len(out.Data))
	for _, c := range out.Data {
		if c.ContactID == "" {
			return nil, errors.New("the core's phone lookup returned a contact with no id")
		}
		found = append(found, phoneContact{ID: c.ContactID, Hidden: c.HasHiddenMatters})
	}
	return found, nil
}

func (s *Server) contactsByPhone(ctx context.Context, tok, e164 string) ([]string, error) {
	rows, err := s.coreList(ctx, "/api/v1/contacts?phone="+url.QueryEscape(e164), tok)
	if err != nil {
		return nil, err
	}
	out := []string{}
	for _, raw := range rows {
		var c struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal(raw, &c); err != nil {
			return nil, err
		}
		out = append(out, c.ID)
	}
	return out, nil
}

// openMatters reads the contact's party rows, then keeps the open and on-hold matters. It
// also returns the matters the core refused to show, which make the list incomplete.
func (s *Server) openMatters(ctx context.Context, tok, contactID string) ([]matterBrief, []string, error) {
	ps, err := s.parties(ctx, tok, "contact_id="+url.QueryEscape(contactID))
	if err != nil {
		return nil, nil, err
	}
	out := []matterBrief{}
	refused := []string{}
	seen := map[string]bool{}
	for _, p := range ps {
		if p.ContactID != contactID {
			return nil, nil, errors.New("the core ignored the contact filter on matter parties")
		}
		if seen[p.MatterID] {
			continue
		}
		seen[p.MatterID] = true
		m, err := s.getMatter(ctx, tok, p.MatterID)
		if err != nil {
			if isRefused(err) {
				refused = append(refused, p.MatterID)
				continue
			}
			return nil, nil, err
		}
		if m.Status == matterOpen || m.Status == matterOnHold {
			out = append(out, m)
		}
	}
	return out, refused, nil
}

// writeEvent appends a module event to a matter's timeline.
func (s *Server) writeEvent(ctx context.Context, tok, action, recordID, matterID, summary string) error {
	return s.call(ctx, http.MethodPost, "/api/v1/events", tok, map[string]any{
		"action": action, "record_type": "texting_message", "record_id": recordID,
		"summary": summary, "client_visible": false, "matter_id": matterID,
	}, nil)
}

type firmProfile struct {
	Name     string `json:"name"`
	TimeZone string `json:"time_zone"`
}

func (s *Server) firm(ctx context.Context) (firmProfile, *time.Location, error) {
	var f firmProfile
	if err := s.call(ctx, http.MethodGet, "/api/v1/firm-profile", "", nil, &f); err != nil {
		return f, nil, err
	}
	if f.TimeZone == "" {
		return f, time.UTC, nil
	}
	loc, err := time.LoadLocation(f.TimeZone)
	if err != nil {
		return f, nil, err
	}
	return f, loc, nil
}

// normalizeE164 turns a typed number into E.164; ten digits are a North American number.
func normalizeE164(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	var digits strings.Builder
	for _, r := range raw {
		if r >= '0' && r <= '9' {
			digits.WriteRune(r)
		}
	}
	d := digits.String()
	if d == "" {
		return ""
	}
	if strings.HasPrefix(raw, "+") {
		return "+" + d
	}
	if len(d) == ten {
		return "+1" + d
	}
	return "+" + d
}

// validE164 reports whether e is + and 8 to 15 digits.
func validE164(e string) bool {
	if !strings.HasPrefix(e, "+") {
		return false
	}
	d := e[one:]
	return len(d) >= ten-two && len(d) <= ten+two+two+one && strings.Trim(d, "0123456789") == ""
}

// displayPhone shows an E.164 number for people: a North American number reads as
// (555) 555-0100; any other number keeps its +country form.
func displayPhone(e164 string) string {
	local, ok := strings.CutPrefix(e164, "+1")
	if !ok || len(local) != ten || strings.Trim(local, "0123456789") != "" {
		return e164
	}
	area, rest := local[:three], local[three:]
	return "(" + area + ") " + rest[:three] + "-" + rest[three:]
}

func clip(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}
