package texting

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/CharitonMedia/togavsu-texting/internal/ids"
)

// convRow is a conversation with its firm number.
type convRow struct {
	ID, NumberID, Outside, ContactID, MatterID, State, LinkedBy, Assigned string
	LastAt                                                                sql.NullTime
	Unread                                                                int
	Provider, ProviderNumberID, NumberE164, NumberLabel, NumberUser       string
	Shared                                                                bool
	// HiddenMatters are the contact's matters the core refused to show the matcher.
	HiddenMatters []string
}

const convSelect = `SELECT c.id,c.number_id,c.outside_e164,COALESCE(c.contact_id,''),COALESCE(c.matter_id,''),c.state,c.linked_by,COALESCE(c.assigned_user_id,''),
	c.last_message_at,c.unread_count,n.provider,n.provider_number_id,n.e164,n.label,COALESCE(n.user_id,''),n.shared,
	array_to_string(c.hidden_matter_ids,',')
	FROM conversations c JOIN numbers n ON n.id=c.number_id`

func scanConv(sc interface{ Scan(...any) error }) (convRow, error) {
	var c convRow
	var hidden string
	err := sc.Scan(&c.ID, &c.NumberID, &c.Outside, &c.ContactID, &c.MatterID, &c.State, &c.LinkedBy, &c.Assigned,
		&c.LastAt, &c.Unread, &c.Provider, &c.ProviderNumberID, &c.NumberE164, &c.NumberLabel, &c.NumberUser, &c.Shared, &hidden)
	if hidden != "" {
		c.HiddenMatters = strings.Split(hidden, ",")
	}
	return c, err
}

func (s *Server) loadConv(ctx context.Context, id string) (convRow, error) {
	c, err := scanConv(s.c.DB.QueryRowContext(ctx, convSelect+` WHERE c.id=$1`, id))
	if err == sql.ErrNoRows {
		return c, notFound()
	}
	return c, err
}

// outText is one text to send, from a person, an agent, a module or a reminder.
type outText struct {
	Conv         string
	To           string
	ContactID    string
	MatterID     string
	Body         string
	Kind         string
	SentBy       string
	UserID       string
	Module       string
	Files        []string
	Automated    bool
	ConfirmQuiet bool
	RequestKey   string
	Token        string
	// move, when set, is the move from a conversation whose provider is no longer linked
	// (replyElsewhere); insertOut applies it in the transaction that stores the text.
	move *convMove
}

type sendResult struct {
	MessageID      string     `json:"message_id"`
	ConversationID string     `json:"conversation_id"`
	Status         string     `json:"status"`
	SendAt         *time.Time `json:"send_at,omitempty"`
	HoldReason     string     `json:"hold_reason,omitempty"`
	// FiledOnMatterID is set when the number's conversation was already filed on another
	// matter the sender can see, so the text and the client's replies go there.
	FiledOnMatterID string `json:"filed_on_matter_id,omitempty"`
	FiledOnMatter   string `json:"filed_on_matter,omitempty"`
	// MovedFromConversationID is set when a reply was asked for in a conversation whose
	// provider is no longer linked, so it went from FromNumber in ConversationID instead.
	MovedFromConversationID string `json:"moved_from_conversation_id,omitempty"`
	FromNumber              string `json:"from_number,omitempty"`
}

// filedOn is the other matter a text's conversation is filed on, if any, and the
// conversation a reply was asked for in when it went from another firm number.
type filedOn struct{ id, label, movedFrom, fromNumber string }

func (f filedOn) on(r sendResult) sendResult {
	r.FiledOnMatterID, r.FiledOnMatter = f.id, f.label
	r.MovedFromConversationID, r.FromNumber = f.movedFrom, f.fromNumber
	return r
}

var errTextingOff = conflict("texting_off", "Texting is turned off or no texting provider is linked. An admin can turn it on from the Texting admin tab.")

// sendText runs every rule a text has to pass, in one place for staff, agents, modules
// and reminders: texting on, the provider, attachments, opt-out, consent, quiet hours.
func (s *Server) sendText(ctx context.Context, o outText) (sendResult, error) {
	values, _, err := s.settings(ctx)
	if err != nil {
		return sendResult{}, err
	}
	if strings.TrimSpace(o.Body) == "" && len(o.Files) == zero {
		return sendResult{}, unprocessable("Write a message or attach a file.")
	}
	if !on(values, "texting_on") {
		return sendResult{}, errTextingOff
	}
	var prior priorMsg
	if o.RequestKey != "" {
		p, ok, err := s.priorSend(ctx, o.RequestKey)
		if err != nil {
			return sendResult{}, err
		}
		if ok {
			if p.stale() {
				return s.staleRepeat(ctx, o, p)
			}
			if !p.resend() {
				return p.answer(ctx, s)
			}
			prior = p
		}
	}
	linked, err := s.providersLinked(ctx)
	if err != nil {
		return sendResult{}, err
	}
	if prior.res.MessageID != "" {
		return s.resendPrior(ctx, values, linked, o, prior)
	}
	var conv convRow
	var filed filedOn
	if o.Conv != "" {
		if conv, err = s.loadConv(ctx, o.Conv); err != nil {
			return sendResult{}, err
		}
		if !contains(linked, conv.Provider) {
			if conv, filed, o.move, err = s.replyElsewhere(ctx, values, linked, conv, o); err != nil {
				return sendResult{}, err
			}
		}
	} else {
		if conv, filed, err = s.conversationFor(ctx, values, linked, o); err != nil {
			return sendResult{}, err
		}
	}
	o.Conv = conv.ID
	if err := s.checkAttachments(ctx, values, conv, o); err != nil {
		return sendResult{}, err
	}
	state, err := s.consentState(ctx, conv.Outside)
	if err != nil {
		return sendResult{}, err
	}
	if state == consentOptedOut {
		return sendResult{}, conflict("opted_out", "This number opted out by texting STOP. Nobody can text it until it texts START.")
	}
	now := s.now()
	if on(values, "require_consent") && state != consentOptedIn {
		if o.Automated {
			return sendResult{}, conflict("no_consent", "This number has no consent on record. Record how the client agreed, then try again.")
		}
		id, err := s.insertOut(ctx, o, conv, statusHeld, holdNoConsent, nil)
		if err != nil {
			return sendResult{}, err
		}
		return filed.on(sendResult{MessageID: id, ConversationID: conv.ID, Status: statusHeld, HoldReason: holdNoConsent}), nil
	}
	_, loc, err := s.firm(ctx)
	if err != nil {
		return sendResult{}, err
	}
	until, quiet, err := quietUntil(values, now, loc)
	if err != nil {
		return sendResult{}, err
	}
	if quiet && o.Automated {
		id, err := s.insertOut(ctx, o, conv, statusScheduled, holdQuiet, &until)
		if err != nil {
			return sendResult{}, err
		}
		return filed.on(sendResult{MessageID: id, ConversationID: conv.ID, Status: statusScheduled, SendAt: &until, HoldReason: holdQuiet}), nil
	}
	if quiet && !o.ConfirmQuiet {
		// A reply that would move to the firm's other number names the conversation it
		// was written in: the move isn't applied until the text is stored, so the other
		// conversation isn't on the matter yet.
		shown := conv.ID
		if o.move != nil {
			shown = o.move.old.ID
		}
		return sendResult{}, &inputError{Status: http.StatusConflict, Code: "quiet_hours",
			Msg:   "It's quiet hours for the firm until " + until.In(loc).Format("3:04 PM") + ". Send anyway only if the client expects it.",
			Extra: map[string]any{"send_at": until.Format(time.RFC3339), "conversation_id": shown}}
	}
	id, err := s.insertOut(ctx, o, conv, statusSending, "", nil)
	if err != nil {
		return sendResult{}, err
	}
	status, err := s.deliver(ctx, id, o.Token, statusSending)
	return filed.on(sendResult{MessageID: id, ConversationID: conv.ID, Status: status}), err
}

// priorMsg is the text an earlier call with the same request key stored. fresh says it
// was written less than requestKeep ago, so its provider still remembers its request_id.
type priorMsg struct {
	res        sendResult
	code, text string
	providerID string
	fresh      bool
}

func (s *Server) priorSend(ctx context.Context, key string) (priorMsg, bool, error) {
	var p priorMsg
	var sendAt sql.NullTime
	var created time.Time
	err := s.c.DB.QueryRowContext(ctx, `SELECT id,conversation_id,status,send_at,hold_reason,COALESCE(error_code,''),COALESCE(error_text,''),COALESCE(provider_message_id,''),created_at
		FROM messages WHERE request_key=$1`, key).Scan(&p.res.MessageID, &p.res.ConversationID, &p.res.Status, &sendAt, &p.res.HoldReason, &p.code, &p.text, &p.providerID, &created)
	if err == sql.ErrNoRows {
		return p, false, nil
	}
	if sendAt.Valid {
		p.res.SendAt = &sendAt.Time
	}
	p.fresh = s.remembered(created)
	return p, err == nil, err
}

// requestKeep is how long a provider remembers a request_id: it returns the same result
// for the same request_id for at least 7 days and never repeats a side effect (the
// contracts' request envelope rule). After that a repeat could send the text again.
var requestKeep = oneDay * time.Duration(contractKeepDays)

// remembered says a text written at created is still inside requestKeep, by the module's
// clock.
func (s *Server) remembered(created time.Time) bool {
	return s.now().Sub(created) < requestKeep
}

// retryableFailure says a failed text may go to the same provider again: its send failed
// for a temporary reason and no provider message id was stored. The provider's request_id
// is the message id, so the provider sends it at most once even when the first try reached
// it (codeNoAnswer), but only while it remembers that request_id: fresh says the text is
// still inside requestKeep. A text that sent nothing (unavailable, share_link_unavailable)
// may go again at any age.
func retryableFailure(status, code, providerID string, fresh bool) bool {
	if status != statusFailed || providerID != "" {
		return false
	}
	switch code {
	case codeUnavailable, codeShareLinkUnavailable:
		return true
	case codeNoAnswer:
		return fresh
	}
	return false
}

// neverReached says a failed text is known not to have reached any provider: the provider
// refused it as unavailable, the core asked Texting to slow down, or no share link could
// be made. Only such a text may go through another provider, which can't tell it apart
// from a new text.
func neverReached(status, code, providerID string) bool {
	return status == statusFailed && providerID == "" && (code == codeUnavailable || code == codeShareLinkUnavailable)
}

// mayHaveGone says a text's first try may have reached its provider: it stopped while being
// handed over, or no answer came back.
func mayHaveGone(status, code, providerID string) bool {
	return providerID == "" && (status == statusSending || (status == statusFailed && code == codeNoAnswer))
}

// resend says the earlier text should go to the provider again: its first try failed for
// a temporary reason, or it stopped while being handed over. The provider's request_id is
// the message id, so the provider sends it at most once while it remembers it.
func (p priorMsg) resend() bool {
	return (p.res.Status == statusSending && p.fresh) || retryableFailure(p.res.Status, p.code, p.providerID, p.fresh)
}

// stale says the earlier text may have reached its provider (mayHaveGone) more than
// requestKeep ago, so the provider may no longer remember its request_id and could send it
// a second time.
func (p priorMsg) stale() bool {
	return !p.fresh && mayHaveGone(p.res.Status, p.code, p.providerID)
}

// staleMaybeSentMsg is the answer for a text that may have been sent, when its provider
// may no longer remember the request.
const staleMaybeSentMsg = "This text may have been sent: Texting handed it to the provider and no answer came back. " +
	"It was written more than 7 days ago, and the provider only remembers a text for 7 days, so sending it again could reach the client twice. " +
	"Check with the client, and write a new text if it still needs to go."

// staleRepeat answers a repeat of a text that may have been sent more than requestKeep
// ago, as unlinkedMaybeSent does for a provider that is no longer linked: it isn't sent
// again, a text still sending is marked failed with codeNoAnswer so it is filed as
// possibly sent, and the answer says so. When another call changed the text first, the
// answer is for the text as it is now.
func (s *Server) staleRepeat(ctx context.Context, o outText, p priorMsg) (sendResult, error) {
	done, err := s.maybeSentRefusal(ctx, o, p, staleMaybeSentMsg)
	if done == nil && err == nil {
		done, err = s.answerAgain(ctx, o.RequestKey)
	}
	if done != nil {
		return *done, err
	}
	return sendResult{}, err
}

// answer is the honest result for an earlier text that won't be sent again: a text that
// failed for good or was cancelled is an error, never a success.
func (p priorMsg) answer(ctx context.Context, s *Server) (sendResult, error) {
	switch p.res.Status {
	case statusCancelled:
		code := p.code
		if code != "opted_out" {
			code = "no_consent"
		}
		msg := "The text was cancelled before it went, so nothing was sent."
		if p.text != "" {
			msg = "The text was cancelled before it went, so nothing was sent. " + p.text
		}
		return p.res, &inputError{Status: http.StatusConflict, Code: code, Msg: msg, Extra: map[string]any{"message_id": p.res.MessageID}}
	case statusFailed, statusUndeliver:
		msg := p.text
		if msg == "" {
			msg = "The provider couldn't deliver the text."
		}
		return p.res, &inputError{Status: http.StatusUnprocessableEntity, Code: "send_failed", Msg: msg, Extra: map[string]any{"message_id": p.res.MessageID}}
	}
	return p.res, nil
}

// resendPrior sends an earlier text again under the same rules a new one passes:
// opt-out, consent and quiet hours are checked again before it goes. When the provider
// that owns its conversation's firm number is no longer linked, those checks run first,
// on the earlier text where it is, and only a text that then goes now moves to the firm's
// other number (moveUnsent); a text held or scheduled here moves when it goes.
func (s *Server) resendPrior(ctx context.Context, values map[string]string, linked []string, o outText, p priorMsg) (sendResult, error) {
	conv, err := s.loadConv(ctx, p.res.ConversationID)
	if err != nil {
		return sendResult{}, err
	}
	moving := !contains(linked, conv.Provider)
	if moving {
		if done, err := s.unlinkedMaybeSent(ctx, o, p); done != nil || err != nil {
			if done != nil {
				return *done, err
			}
			return sendResult{}, err
		}
	}
	res := sendResult{MessageID: p.res.MessageID, ConversationID: conv.ID}
	state, err := s.consentState(ctx, conv.Outside)
	if err != nil {
		return sendResult{}, err
	}
	// A text whose first try may have reached its provider is never held, scheduled or
	// cancelled here: a held or scheduled text is handed over later with no 7-day check
	// and may move to another provider, and a cancelled one loses the "may have been sent"
	// mark its record carries. It is refused and stays as it is (keepMaybeSent).
	gone := mayHaveGone(p.res.Status, p.code, p.providerID)
	noConsent := on(values, "require_consent") && state != consentOptedIn
	if state == consentOptedOut || noConsent {
		code, msg := "no_consent", "This number has no consent on record. Record how the client agreed, then try again."
		if state == consentOptedOut {
			code, msg = "opted_out", "This number opted out by texting STOP. Nobody can text it until it texts START."
		}
		if gone {
			return s.keepMaybeSent(ctx, o, p, &inputError{Status: http.StatusConflict, Code: code, Msg: msg + " " + keptMaybeSentMsg,
				Extra: map[string]any{"message_id": p.res.MessageID}})
		}
		if state == consentOptedOut || o.Automated {
			ok, err := s.changePrior(ctx, p, `status='cancelled',error_code=$4,error_text=$5,updated_at=$6`, code, msg, s.now())
			if err != nil || !ok {
				return s.priorChanged(ctx, o, err)
			}
			return res, conflict(code, msg)
		}
		ok, err := s.changePrior(ctx, p, `status='held',hold_reason=$4,updated_at=$5`, holdNoConsent, s.now())
		if err != nil || !ok {
			return s.priorChanged(ctx, o, err)
		}
		res.Status, res.HoldReason = statusHeld, holdNoConsent
		return res, nil
	}
	_, loc, err := s.firm(ctx)
	if err != nil {
		return sendResult{}, err
	}
	until, quiet, err := quietUntil(values, s.now(), loc)
	if err != nil {
		return sendResult{}, err
	}
	if quiet && o.Automated {
		if gone {
			return s.keepMaybeSent(ctx, o, p, &inputError{Status: http.StatusConflict, Code: "quiet_hours", Retry: true,
				Msg: "It's quiet hours for the firm until " + until.In(loc).Format("3:04 PM") + ", so the text wasn't sent again. " +
					"It may have been sent already: Texting handed it to the provider and no answer came back, so it isn't queued for the morning. It can go after quiet hours end.",
				Extra: map[string]any{"message_id": p.res.MessageID, "send_at": until.Format(time.RFC3339), "conversation_id": conv.ID}})
		}
		ok, err := s.changePrior(ctx, p, `status='scheduled',hold_reason=$4,send_at=$5,updated_at=$6`, holdQuiet, until, s.now())
		if err != nil || !ok {
			return s.priorChanged(ctx, o, err)
		}
		res.Status, res.SendAt, res.HoldReason = statusScheduled, &until, holdQuiet
		return res, nil
	}
	if quiet && !o.ConfirmQuiet {
		return sendResult{}, &inputError{Status: http.StatusConflict, Code: "quiet_hours",
			Msg:   "It's quiet hours for the firm until " + until.In(loc).Format("3:04 PM") + ". Send anyway only if the client expects it.",
			Extra: map[string]any{"send_at": until.Format(time.RFC3339), "conversation_id": conv.ID}}
	}
	var filed filedOn
	from := p.res.Status
	if moving {
		var done *sendResult
		if conv, filed, p, done, err = s.moveUnsent(ctx, values, linked, conv, o, p); err != nil || done != nil {
			if done != nil {
				return *done, err
			}
			return sendResult{}, err
		}
		res = sendResult{MessageID: p.res.MessageID, ConversationID: conv.ID}
		// The copy on the firm's other number is stored sending.
		from = statusSending
	}
	res.Status, err = s.deliver(ctx, res.MessageID, o.Token, from)
	return filed.on(res), err
}

// keptMaybeSentMsg ends a refusal of a repeat whose first try may have reached its
// provider: the text is kept as it was, not held, scheduled or cancelled.
const keptMaybeSentMsg = "This text may have been sent already: Texting handed it to the provider and no answer came back, " +
	"so it is kept as it was and filed with a note that it may have been sent."

// noAnswerNote is the error text of a text marked failed with codeNoAnswer when it was
// left in sending.
const noAnswerNote = "This text may have been sent: Texting handed it to the provider and no answer came back."

// keepMaybeSent refuses a repeat of a text whose first try may have reached its provider
// (mayHaveGone) with refusal, and changes nothing about the text but this: a text still
// sending is marked failed with codeNoAnswer, so it is filed as possibly sent (a request
// still waiting on the provider sets its answer when it comes). A text that changed in the
// meantime is answered as it is now.
func (s *Server) keepMaybeSent(ctx context.Context, o outText, p priorMsg, refusal *inputError) (sendResult, error) {
	tx, err := s.c.DB.BeginTx(ctx, nil)
	if err != nil {
		return sendResult{}, err
	}
	defer tx.Rollback()
	var status, code, providerID string
	err = tx.QueryRowContext(ctx, `SELECT status,COALESCE(error_code,''),COALESCE(provider_message_id,'') FROM messages WHERE id=$1 AND request_key=$2 FOR UPDATE`,
		p.res.MessageID, o.RequestKey).Scan(&status, &code, &providerID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return sendResult{}, err
	}
	if err != nil || !mayHaveGone(status, code, providerID) {
		_ = tx.Rollback()
		return s.priorChanged(ctx, o, nil)
	}
	if status == statusSending {
		if _, err := tx.ExecContext(ctx, `UPDATE messages SET status='failed',error_code=$2,error_text=$3,updated_at=$4 WHERE id=$1 AND status='sending' AND provider_message_id IS NULL`,
			p.res.MessageID, codeNoAnswer, noAnswerNote, s.now()); err != nil {
			return sendResult{}, err
		}
	}
	if err := tx.Commit(); err != nil {
		return sendResult{}, err
	}
	res := p.res
	res.Status = statusFailed
	return res, refusal
}

// changePrior applies set to the earlier text only while it is as priorSend read it and
// has no provider message id; ok is false when another call changed it first. set's
// placeholders start at $4.
func (s *Server) changePrior(ctx context.Context, p priorMsg, set string, args ...any) (bool, error) {
	all := append([]any{p.res.MessageID, p.res.Status, p.code}, args...)
	r, err := s.c.DB.ExecContext(ctx, `UPDATE messages SET `+set+` WHERE id=$1 AND status=$2 AND COALESCE(error_code,'')=$3 AND provider_message_id IS NULL`, all...)
	if err != nil {
		return false, err
	}
	n, err := r.RowsAffected()
	return n == int64(one), err
}

// priorChanged answers a repeat whose earlier text another call changed first, with the
// text as it is now.
func (s *Server) priorChanged(ctx context.Context, o outText, err error) (sendResult, error) {
	if err != nil {
		return sendResult{}, err
	}
	done, err := s.answerAgain(ctx, o.RequestKey)
	if done != nil {
		return *done, err
	}
	return sendResult{}, err
}

// maybeSentMsg is the answer for a text that may have reached a provider that is no
// longer linked.
const maybeSentMsg = "This text may have been sent: Texting handed it to the provider and no answer came back. " +
	"That provider is no longer linked, so Texting can't ask it again, and sending it from the firm's other number could reach the client twice. " +
	"Check with the client, and write a new text if it still needs to go."

// unlinkedMaybeSent answers a repeat of a text whose first try may have reached the
// provider (it stopped while being handed over, or no answer came back) when that provider
// is no longer linked. Another provider can't tell it apart from a new text, so it isn't
// sent again: it stays failed with a note that it may have been sent (a text still
// sending is marked so, and a request still waiting on the old provider sets its answer
// when it comes), and the sender writes a new text on purpose. It answers nil when the
// text is known never to have reached the provider, so it can move.
func (s *Server) unlinkedMaybeSent(ctx context.Context, o outText, p priorMsg) (*sendResult, error) {
	return s.maybeSentRefusal(ctx, o, p, maybeSentMsg)
}

// maybeSentRefusal refuses to send again a text whose first try may have reached its
// provider (mayHaveGone), with msg as the reason. It reads the text again under a lock and
// answers nil when it no longer may have gone.
func (s *Server) maybeSentRefusal(ctx context.Context, o outText, p priorMsg, msg string) (*sendResult, error) {
	tx, err := s.c.DB.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var status, code, providerID string
	err = tx.QueryRowContext(ctx, `SELECT status,COALESCE(error_code,''),COALESCE(provider_message_id,'') FROM messages WHERE id=$1 AND request_key=$2 FOR UPDATE`,
		p.res.MessageID, o.RequestKey).Scan(&status, &code, &providerID)
	if errors.Is(err, sql.ErrNoRows) {
		_ = tx.Rollback()
		return s.answerAgain(ctx, o.RequestKey)
	}
	if err != nil {
		return nil, err
	}
	if !mayHaveGone(status, code, providerID) {
		return nil, nil
	}
	if status == statusSending {
		if _, err := tx.ExecContext(ctx, `UPDATE messages SET status='failed',error_code=$2,error_text=$3,updated_at=$4 WHERE id=$1 AND status='sending'`,
			p.res.MessageID, codeNoAnswer, msg, s.now()); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	res := p.res
	res.Status = statusFailed
	return &res, &inputError{Status: http.StatusUnprocessableEntity, Code: "send_failed", Msg: msg, Extra: map[string]any{"message_id": res.MessageID}}
}

// answerAgain answers with the text that now holds the request key, when another repeat
// of the same request moved or changed the text first.
func (s *Server) answerAgain(ctx context.Context, key string) (*sendResult, error) {
	again, ok, err := s.priorSend(ctx, key)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, conflict(codeConversationChanged, "The text changed while it was being sent again. Try again.")
	}
	res, err := again.answer(ctx, s)
	return &res, err
}

// moveUnsent handles a repeat of a text whose first try failed for a temporary reason
// that sent nothing (neverReached) when the provider that owns its conversation's firm
// number is no longer linked. That provider can't be asked again, so the text goes as a
// reply would, from the firm's other number (moveText), and takes the request key there.
// done is the answer when another repeat of the same request moved or changed the text
// first.
func (s *Server) moveUnsent(ctx context.Context, values map[string]string, linked []string, conv convRow, o outText, p priorMsg) (convRow, filedOn, priorMsg, *sendResult, error) {
	id, newConv, filed, err := s.moveText(ctx, values, linked, conv, p.res.MessageID, o.RequestKey, o.Token, neverReached)
	if errors.Is(err, errNotMovable) {
		done, err := s.answerAgain(ctx, o.RequestKey)
		return convRow{}, filedOn{}, p, done, err
	}
	if err != nil {
		return convRow{}, filedOn{}, p, nil, err
	}
	p.res.MessageID, p.res.ConversationID = id, newConv.ID
	return newConv, filed, p, nil, nil
}

// errNotMovable says a text was no longer in the state a move expected: another call
// sent, moved or changed it first.
var errNotMovable = errors.New("texting: the text changed before it could move")

// moveText sends a text that never reached a provider from the firm's other number, when
// the provider that owns its conversation's firm number is no longer linked
// (sms.provider.v1 Setup). The text goes as a reply would (replyElsewhere), and its files
// pass the same checks against that conversation as a new text's. Then, in one
// transaction: the new conversation takes the earlier one's contact and matter and the
// earlier thread gets its note; a copy with the same words, files, kind and sender is
// stored there, sending, and takes the request key (key, when given, has to be the
// earlier text's); and the earlier text gets a note that says where it went (a held or
// scheduled one is cancelled, a failed one stays failed). movable says which state the
// earlier text has to be in. It is read again under a lock, and errNotMovable is returned
// when it changed. The caller hands the copy to its provider.
func (s *Server) moveText(ctx context.Context, values map[string]string, linked []string, old convRow, msgID, key, tok string, movable func(status, code, providerID string) bool) (string, convRow, filedOn, error) {
	var user sql.NullString
	if err := s.c.DB.QueryRowContext(ctx, `SELECT sent_by_user_id FROM messages WHERE id=$1`, msgID).Scan(&user); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", convRow{}, filedOn{}, errNotMovable
		}
		return "", convRow{}, filedOn{}, err
	}
	files, err := queryIDs(ctx, s.c.DB, `SELECT file_id FROM media WHERE message_id=$1 AND direction='out' AND file_id IS NOT NULL ORDER BY created_at,id`, msgID)
	if err != nil {
		return "", convRow{}, filedOn{}, err
	}
	o := outText{UserID: user.String, Token: tok, Files: files}
	newConv, filed, mv, err := s.replyElsewhere(ctx, values, linked, old, o)
	if err != nil {
		return "", convRow{}, filedOn{}, err
	}
	if err := s.checkAttachments(ctx, values, newConv, o); err != nil {
		return "", convRow{}, filedOn{}, err
	}
	tx, err := s.c.DB.BeginTx(ctx, nil)
	if err != nil {
		return "", convRow{}, filedOn{}, err
	}
	defer tx.Rollback()
	var m struct {
		body, kind, sentBy, status, code, providerID, key string
		user, module                                      sql.NullString
	}
	err = tx.QueryRowContext(ctx, `SELECT body,kind,sent_by,sent_by_user_id,sent_by_module,status,COALESCE(error_code,''),COALESCE(provider_message_id,''),COALESCE(request_key,'')
		FROM messages WHERE id=$1 AND conversation_id=$2 FOR UPDATE`, msgID, old.ID).
		Scan(&m.body, &m.kind, &m.sentBy, &m.user, &m.module, &m.status, &m.code, &m.providerID, &m.key)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && (!movable(m.status, m.code, m.providerID) || (key != "" && m.key != key))) {
		return "", convRow{}, filedOn{}, errNotMovable
	}
	if err != nil {
		return "", convRow{}, filedOn{}, err
	}
	now := s.now()
	if err := s.applyMove(ctx, tx, mv, now); err != nil {
		return "", convRow{}, filedOn{}, err
	}
	note := "The provider for this firm number is no longer linked, so this text was moved to the firm's number " + displayPhone(filed.fromNumber) +
		" and handed to its provider from there. That conversation shows how it went."
	if _, err := tx.ExecContext(ctx, `UPDATE messages SET request_key=NULL,
		error_code=CASE WHEN status IN ('held','scheduled') THEN 'moved' ELSE error_code END,
		status=CASE WHEN status IN ('held','scheduled') THEN 'cancelled' ELSE status END,
		error_text=$2,updated_at=$3 WHERE id=$1`, msgID, note, now); err != nil {
		return "", convRow{}, filedOn{}, err
	}
	id := ids.New()
	if _, err := tx.ExecContext(ctx, `INSERT INTO messages(id,created_at,updated_at,conversation_id,direction,body,kind,provider,status,hold_reason,send_at,sent_by,sent_by_user_id,sent_by_module,request_key,timeline_state,
		firm_e164,firm_label)
		VALUES($1,$2,$2,$3,'out',$4,$5,$6,'sending','',NULL,$7,$8,$9,$10,'pending',`+firmNumberCopy+`)`,
		id, now, newConv.ID, m.body, m.kind, newConv.Provider, m.sentBy, m.user, m.module, nullable(m.key)); err != nil {
		return "", convRow{}, filedOn{}, err
	}
	for _, f := range files {
		if _, err := tx.ExecContext(ctx, `INSERT INTO media(id,created_at,updated_at,message_id,direction,file_id,state) VALUES($1,$2,$2,$3,'out',$4,'attached')`, ids.New(), now, id, f); err != nil {
			return "", convRow{}, filedOn{}, err
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE conversations SET last_message_at=$2,updated_at=$2 WHERE id=$1`, newConv.ID, now); err != nil {
		return "", convRow{}, filedOn{}, err
	}
	if err := tx.Commit(); err != nil {
		return "", convRow{}, filedOn{}, err
	}
	s.c.Log.Printf("texting: text %s: its provider is no longer linked, so it goes again as text %s", msgID, id)
	return id, newConv, filed, nil
}

// conversationFor finds or starts the conversation for a text with no conversation yet:
// the provider setting picks the provider, and the sender's assigned number goes first.
// A conversation already filed on another matter stays there: the text goes into it when
// the sender can read that matter, and is refused when they can't, so a text and the
// client's replies never land on a matter the sender can't see.
func (s *Server) conversationFor(ctx context.Context, values map[string]string, linked []string, o outText) (convRow, filedOn, error) {
	to := normalizeE164(o.To)
	if !validE164(to) {
		return convRow{}, filedOn{}, conflict("no_number", "There's no mobile number to text.")
	}
	number, err := s.settingNumber(ctx, values, linked, o.UserID)
	if err != nil {
		return convRow{}, filedOn{}, err
	}
	id, _, err := s.ensureConversation(ctx, number, to, false)
	if err != nil {
		return convRow{}, filedOn{}, err
	}
	if o.MatterID != "" {
		// A conversation marked not client business with no matter becomes a matter's
		// conversation again when a text is filed on that matter, so it shows on the matter.
		if _, err := s.c.DB.ExecContext(ctx, `UPDATE conversations SET contact_id=$2,matter_id=$3,state=CASE WHEN state='triage' OR (state='not_client' AND matter_id IS NULL) THEN 'open' ELSE state END,
			linked_by=CASE WHEN matter_id IS NULL THEN 'send' ELSE linked_by END,updated_at=$4 WHERE id=$1 AND (matter_id IS NULL OR matter_id=$3)`,
			id, nullable(o.ContactID), o.MatterID, s.now()); err != nil {
			return convRow{}, filedOn{}, err
		}
	}
	c, err := s.loadConv(ctx, id)
	if err != nil || o.MatterID == "" || c.MatterID == "" || c.MatterID == o.MatterID {
		return c, filedOn{}, err
	}
	other, err := s.getMatter(ctx, o.Token, c.MatterID)
	if err != nil {
		if isRefused(err) {
			return convRow{}, filedOn{}, conflict("filed_elsewhere", "This number's texts are filed on another matter you can't see, so the text wasn't sent. Texts on a matter stay on it, so ask someone who works on that matter to send it.")
		}
		return convRow{}, filedOn{}, err
	}
	return c, filedOn{id: other.ID, label: other.Label()}, nil
}

// settingNumber is the firm number a text in no conversation yet goes from: the provider
// setting picks the provider (the only linked one when the setting is empty), and that
// provider's number assigned to the sender goes first, else one of its shared numbers.
func (s *Server) settingNumber(ctx context.Context, values map[string]string, linked []string, userID string) (string, error) {
	provider := strings.TrimSpace(values["provider"])
	if provider == "" && len(linked) == one {
		provider = linked[zero]
	}
	if !contains(linked, provider) {
		return "", errTextingOff
	}
	number, err := s.pickNumber(ctx, provider, userID)
	if err != nil {
		return "", err
	}
	if number == "" {
		if err := s.refreshNumbers(ctx, provider); err != nil {
			return "", err
		}
		if number, err = s.pickNumber(ctx, provider, userID); err != nil {
			return "", err
		}
	}
	if number == "" {
		return "", conflict("no_number", "Texting has no firm number to send from. An admin can refresh numbers on the Texting admin tab.")
	}
	return number, nil
}

// replyElsewhere is the conversation a reply goes into when the provider that owns the
// conversation's firm number is no longer linked (sms.provider.v1 Setup). The reply goes
// as a text in no conversation would, through the provider the setting picks and from
// its number, so it opens or continues the conversation between that firm number and the
// same outside number, linked to the same contact and matter. When that conversation is
// already on another matter (or on a matter while the earlier one is on none), the reply
// is refused as filed_elsewhere, whoever sends it: texts on a matter stay on it, and the
// reply belongs with the earlier conversation's matter. With no linked provider to pick,
// the reply is refused as texting_off.
//
// Nothing is written here but the conversation row, when there was none. The returned
// conversation shows the contact and matter it will take, for the checks a text passes,
// and the move is applied (applyMove) in the transaction that stores the text, so a text
// refused by a later check leaves no link and no note behind.
func (s *Server) replyElsewhere(ctx context.Context, values map[string]string, linked []string, old convRow, o outText) (convRow, filedOn, *convMove, error) {
	number, err := s.settingNumber(ctx, values, linked, o.UserID)
	if err != nil {
		return convRow{}, filedOn{}, nil, err
	}
	id, _, err := s.ensureConversation(ctx, number, old.Outside, false)
	if err != nil {
		return convRow{}, filedOn{}, nil, err
	}
	c, err := s.loadConv(ctx, id)
	if err != nil {
		return convRow{}, filedOn{}, nil, err
	}
	if c.MatterID != "" && c.MatterID != old.MatterID {
		return convRow{}, filedOn{}, nil, filedElsewhereMoved()
	}
	if old.MatterID != "" {
		c.MatterID = old.MatterID
	}
	if c.ContactID == "" {
		c.ContactID = old.ContactID
	}
	return c, filedOn{movedFrom: old.ID, fromNumber: c.NumberE164}, &convMove{old: old, to: id, e164: c.NumberE164, label: c.NumberLabel}, nil
}

// filedElsewhereMoved refuses a reply whose conversation on the firm's other number is on
// a different matter (replyElsewhere).
func filedElsewhereMoved() error {
	return conflict("filed_elsewhere", "This conversation's texting provider is no longer linked, and this client's conversation on the firm's other number is filed on a different matter, so the text wasn't sent. Texts on a matter stay on it. Send the text from the matter that conversation is on.")
}

// convMove is a reply moving from a conversation whose provider is no longer linked to
// the conversation from the firm's other number (replyElsewhere).
type convMove struct {
	old         convRow
	to          string
	e164, label string
}

// applyMove links the new conversation to the earlier one's contact and matter and adds
// the note on the earlier thread, in tx, the transaction that stores the text that goes
// there. The new conversation row is locked first, so a delete as spam or a link made at
// the same moment either comes before this or waits for it; one filed on a different
// matter in the meantime is refused as filed_elsewhere.
func (s *Server) applyMove(ctx context.Context, tx *sql.Tx, mv *convMove, now time.Time) error {
	var matter string
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(matter_id,'') FROM conversations WHERE id=$1 FOR UPDATE`, mv.to).Scan(&matter); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return conflict(codeConversationChanged, "The conversation changed while the text was being sent. Try again.")
		}
		return err
	}
	old := mv.old
	if matter != "" && matter != old.MatterID {
		return filedElsewhereMoved()
	}
	if old.MatterID != "" {
		linkedBy := old.LinkedBy
		if linkedBy == "" || linkedBy == "none" {
			linkedBy = "send"
		}
		if _, err := tx.ExecContext(ctx, `UPDATE conversations SET contact_id=COALESCE(contact_id,$2),matter_id=$3,
			state=CASE WHEN state IN ('triage','not_client') THEN 'open' ELSE state END,
			linked_by=CASE WHEN matter_id IS NULL THEN $4 ELSE linked_by END,
			assigned_user_id=COALESCE(assigned_user_id,$5),updated_at=$6
			WHERE id=$1 AND (matter_id IS NULL OR matter_id=$3)`,
			mv.to, nullable(old.ContactID), old.MatterID, linkedBy, nullable(old.Assigned), now); err != nil {
			return err
		}
	} else {
		if _, err := tx.ExecContext(ctx, `UPDATE conversations SET contact_id=COALESCE(contact_id,$2),
			state=CASE WHEN state='triage' THEN $3 ELSE state END,
			assigned_user_id=COALESCE(assigned_user_id,$4),updated_at=$5
			WHERE id=$1 AND matter_id IS NULL`,
			mv.to, nullable(old.ContactID), old.State, nullable(old.Assigned), now); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO conversation_moves(id,created_at,conversation_id,to_conversation_id,firm_e164,firm_label)
		VALUES($1,$2,$3,$4,$5,$6) ON CONFLICT (conversation_id,to_conversation_id) DO NOTHING`,
		ids.New(), now, old.ID, mv.to, mv.e164, mv.label); err != nil {
		return err
	}
	s.c.Log.Printf("texting: conversation %s: its provider %s is no longer linked, so the reply goes in conversation %s", old.ID, old.Provider, mv.to)
	return nil
}

func (s *Server) pickNumber(ctx context.Context, provider, userID string) (string, error) {
	var id string
	err := s.c.DB.QueryRowContext(ctx, `SELECT id FROM numbers WHERE provider=$1 AND (user_id=$2 OR shared) ORDER BY (user_id IS NOT DISTINCT FROM $2) DESC, shared DESC, created_at, id LIMIT 1`,
		provider, nullable(userID)).Scan(&id)
	if err == sql.ErrNoRows {
		return "", nil
	}
	return id, err
}

// refreshNumbers asks the provider for its numbers and adds any Texting doesn't hold.
func (s *Server) refreshNumbers(ctx context.Context, provider string) error {
	var out struct {
		Numbers []struct {
			ProviderNumberID string  `json:"provider_number_id"`
			E164             string  `json:"e164"`
			Label            string  `json:"label"`
			ProviderUserID   *string `json:"provider_user_id"`
		} `json:"numbers"`
	}
	if err := s.providerCall(ctx, provider, "numbers", "", map[string]any{}, &out); err != nil {
		return err
	}
	now := s.now()
	for _, n := range out.Numbers {
		var pu any
		if n.ProviderUserID != nil {
			pu = *n.ProviderUserID
		}
		if _, err := s.c.DB.ExecContext(ctx, `INSERT INTO numbers(id,created_at,updated_at,provider,provider_number_id,e164,label,provider_user_id,shared)
			VALUES($1,$2,$2,$3,$4,$5,$6,$7,true) ON CONFLICT (provider,provider_number_id) DO UPDATE SET e164=EXCLUDED.e164,label=EXCLUDED.label,
			provider_user_id=EXCLUDED.provider_user_id,updated_at=EXCLUDED.updated_at`,
			ids.New(), now, provider, n.ProviderNumberID, normalizeE164(n.E164), n.Label, pu); err != nil {
			return err
		}
	}
	return nil
}

func nullable(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func (s *Server) insertOut(ctx context.Context, o outText, conv convRow, status, hold string, sendAt *time.Time) (string, error) {
	id := ids.New()
	now := s.now()
	kind := o.Kind
	if kind == "" {
		kind = kindMessage
	}
	var at any
	if sendAt != nil {
		at = *sendAt
	}
	tx, err := s.c.DB.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	if o.move != nil {
		if err := s.applyMove(ctx, tx, o.move, now); err != nil {
			return "", err
		}
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO messages(id,created_at,updated_at,conversation_id,direction,body,kind,provider,status,hold_reason,send_at,sent_by,sent_by_user_id,sent_by_module,request_key,timeline_state,
		firm_e164,firm_label)
		VALUES($1,$2,$2,$3,'out',$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,'pending',`+firmNumberCopy+`)`,
		id, now, conv.ID, o.Body, kind, conv.Provider, status, hold, at, o.SentBy, nullable(o.UserID), nullable(o.Module), nullable(o.RequestKey)); err != nil {
		return "", err
	}
	for _, f := range o.Files {
		if _, err := tx.ExecContext(ctx, `INSERT INTO media(id,created_at,updated_at,message_id,direction,file_id,state) VALUES($1,$2,$2,$3,'out',$4,'attached')`, ids.New(), now, id, f); err != nil {
			return "", err
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE conversations SET last_message_at=$2,updated_at=$2 WHERE id=$1`, conv.ID, now); err != nil {
		return "", err
	}
	return id, tx.Commit()
}

// deliver hands one stored text to its provider. The provider's request_id is the
// message id, so a retry never sends twice. from is the status the caller found the text
// in; a text that has left it since isn't handed over. When the provider already took it
// (it has a provider message id), its status now is returned with no error. Otherwise
// (a scheduled reminder cancelled because the reminder moved, a first try that failed
// meanwhile) the answer is an error, so no caller counts it as released or sent
// (notHandedOver).
func (s *Server) deliver(ctx context.Context, msgID, tok, from string) (string, error) {
	var convID, body string
	if err := s.c.DB.QueryRowContext(ctx, `SELECT conversation_id,body FROM messages WHERE id=$1`, msgID).Scan(&convID, &body); err != nil {
		return "", err
	}
	conv, err := s.loadConv(ctx, convID)
	if err != nil {
		return "", err
	}
	// Only a text the provider hasn't taken, still in the status the caller found it in,
	// is handed over. A repeat of a no_answer text can start after the first request's
	// answer landed; it must not set that text back. A text cancelled after a pass listed
	// it must not go either.
	r, err := s.c.DB.ExecContext(ctx, `UPDATE messages SET status='sending',updated_at=$2 WHERE id=$1 AND status=$3 AND provider_message_id IS NULL`, msgID, s.now(), from)
	if err != nil {
		return "", err
	}
	if n, err := r.RowsAffected(); err != nil {
		return "", err
	} else if n == int64(zero) {
		return s.notHandedOver(ctx, msgID, from)
	}
	media := []string{}
	rows, err := s.c.DB.QueryContext(ctx, `SELECT file_id FROM media WHERE message_id=$1 AND direction='out' AND file_id IS NOT NULL ORDER BY created_at,id`, msgID)
	if err != nil {
		return "", err
	}
	files := []string{}
	for rows.Next() {
		var f string
		if err := rows.Scan(&f); err != nil {
			rows.Close()
			return "", err
		}
		files = append(files, f)
	}
	rows.Close()
	for _, f := range files {
		link, err := s.shareLink(ctx, tok, f)
		if err != nil {
			code := codeShareLinkUnavailable
			if !temporary(err) {
				code = "share_link_refused"
			}
			return s.failSend(ctx, msgID, code, "Togavsu couldn't make a share link for the attachment, so the text wasn't sent.", err)
		}
		media = append(media, link)
	}
	if len(media) > zero {
		// Each link is kept only as a mark (its first bytes, which name no file, its length
		// and its SHA-256), so a later message.status whose carrier record still holds one
		// can be told apart without the link itself being stored.
		raw, err := json.Marshal(linkMarks(media))
		if err != nil {
			return "", err
		}
		if _, err := s.c.DB.ExecContext(ctx, `UPDATE messages SET share_link_marks=share_link_marks||$2::jsonb WHERE id=$1`, msgID, string(raw)); err != nil {
			return "", err
		}
	}
	var out struct {
		ProviderMessageID string          `json:"provider_message_id"`
		Status            string          `json:"status"`
		CarrierRecord     json.RawMessage `json:"carrier_record"`
	}
	err = s.providerCall(ctx, conv.Provider, "send", msgID, map[string]any{
		"provider_number_id": conv.ProviderNumberID, "to_e164": conv.Outside, "body": body, "media": media,
	}, &out)
	withheld := false
	if holdsLink(out.CarrierRecord, media) {
		// The provider is to replace every share link with [removed] before it makes a
		// carrier record. If one slipped through, the record isn't kept: a filed record
		// can never change, and a share link opens the client's file.
		s.c.Log.Printf("texting: send %s: the provider's carrier record held a share link Texting sent, so it is stored as null", msgID)
		out.CarrierRecord = nil
		withheld = true
	}
	media = nil
	if err != nil {
		var ae *apiError
		msg := "The provider didn't take the text."
		code := "unavailable"
		if errors.As(err, &ae) {
			code, msg = ae.Code, ae.Message
		}
		return s.failSend(ctx, msgID, code, msg, err)
	}
	status := out.Status
	switch status {
	case statusQueued, statusSent, statusDelivered, statusFailed, statusUndeliver:
	default:
		status = statusQueued
	}
	if err := s.recordSend(ctx, msgID, out.ProviderMessageID, status, out.CarrierRecord, withheld); err != nil {
		return "", err
	}
	if err := s.recountUsage(ctx, s.now()); err != nil {
		// The provider has the text; the next recount picks it up.
		s.c.Log.Printf("texting: usage after send %s: %v", msgID, err)
	}
	if err := s.fileMessage(ctx, tok, msgID); err != nil {
		s.c.Log.Printf("texting: filing text %s waits: %s", msgID, filingCode(err))
	}
	s.writeTimeline(ctx, tok, msgID)
	return status, nil
}

// holdsLink says whether a carrier record holds any of the share links Texting sent with
// the text: in its JSON as written, in any string value once decoded, or in its decoded
// payload, as written, JSON-escaped or URL-encoded.
func holdsLink(raw json.RawMessage, links []string) bool {
	forms := linkForms(links)
	if len(forms) == zero {
		return false
	}
	return scanRecord(raw, func(text string) bool {
		for _, f := range forms {
			if strings.Contains(text, f) {
				return true
			}
		}
		return false
	})
}

// linkForms is every way a share link can be written in a carrier record: as written,
// JSON-escaped, with escaped slashes, and query- or path-escaped.
func linkForms(links []string) []string {
	forms := []string{}
	seen := map[string]bool{}
	for _, l := range links {
		if l == "" {
			continue
		}
		esc, _ := json.Marshal(l)
		for _, f := range []string{l, strings.Trim(string(esc), `"`), strings.ReplaceAll(l, "/", `\/`), url.QueryEscape(l), url.PathEscape(l)} {
			if f != "" && !seen[f] {
				seen[f] = true
				forms = append(forms, f)
			}
		}
	}
	return forms
}

// linkMark stands for one form of a share link Texting sent: its first bytes, its length
// and the SHA-256 of the whole form. It can't be turned back into the link.
type linkMark struct {
	Prefix string `json:"p"`
	Len    int    `json:"n"`
	SHA256 string `json:"h"`
}

func linkMarks(links []string) []linkMark {
	out := []linkMark{}
	for _, f := range linkForms(links) {
		if len(f) <= linkMarkPrefix {
			continue
		}
		out = append(out, linkMark{Prefix: f[:linkMarkPrefix], Len: len(f), SHA256: hashOf(f)})
	}
	return out
}

// sentLinkMarks reads the marks of every share link Texting sent with a text.
func sentLinkMarks(ctx context.Context, q dbExec, msgID string) ([]linkMark, error) {
	var raw string
	if err := q.QueryRowContext(ctx, `SELECT share_link_marks::text FROM messages WHERE id=$1`, msgID).Scan(&raw); err != nil {
		return nil, err
	}
	var marks []linkMark
	if err := json.Unmarshal([]byte(raw), &marks); err != nil {
		return nil, err
	}
	return marks, nil
}

// holdsMarkedLink is holdsLink for a link known only by its marks: each place a mark's
// first bytes appear is hashed over the mark's length and compared.
func holdsMarkedLink(raw json.RawMessage, marks []linkMark) bool {
	if len(marks) == zero {
		return false
	}
	return scanRecord(raw, func(text string) bool {
		for _, m := range marks {
			from := zero
			for {
				i := strings.Index(text[from:], m.Prefix)
				if i < zero {
					break
				}
				at := from + i
				if at+m.Len <= len(text) && hashOf(text[at:at+m.Len]) == m.SHA256 {
					return true
				}
				from = at + one
			}
		}
		return false
	})
}

// scanRecord says whether has finds something in a carrier record: in its JSON as
// written, in any string value once decoded, or in its decoded payload_base64.
func scanRecord(raw json.RawMessage, has func(string) bool) bool {
	if isNull(raw) {
		return false
	}
	if has(string(raw)) {
		return true
	}
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return false
	}
	found := false
	var walk func(key string, x any)
	walk = func(key string, x any) {
		switch t := x.(type) {
		case map[string]any:
			for k, y := range t {
				walk(k, y)
			}
		case []any:
			for _, y := range t {
				walk(key, y)
			}
		case string:
			if has(t) {
				found = true
			}
			if key == "payload_base64" {
				if b, err := base64.StdEncoding.DecodeString(t); err == nil && has(string(b)) {
					found = true
				}
			}
		}
	}
	walk("", v)
	return found
}

// recordSend stores the provider's answer to a send (withheld says Texting dropped its
// carrier record because it held a share link): its message id, the status, when it
// took the text, the first status in the text's history and the carrier's answer. A
// repeated answer for the same request adds nothing to the history, and never sets back a
// status a later message.status gave. Statuses that came before the answer (kept in
// early_statuses) join the history here.
func (s *Server) recordSend(ctx context.Context, msgID, providerID, status string, carrier json.RawMessage, withheld bool) error {
	tx, err := s.c.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var provider string
	if err := tx.QueryRowContext(ctx, `SELECT provider FROM messages WHERE id=$1`, msgID).Scan(&provider); err != nil {
		return err
	}
	if providerID != "" {
		if err := lockProviderMessage(ctx, tx, provider, providerID); err != nil {
			return err
		}
	}
	// The provider took the text, so a failure an earlier try stored (no_answer, set by a
	// repeat while this request still waited, or unavailable and share_link_unavailable
	// from a try that sent nothing) no longer holds: its code and its "may have been sent"
	// or "try again" text are cleared with it. A failure a status event gave is kept.
	if _, err := tx.ExecContext(ctx, `UPDATE messages SET provider_message_id=$2,hold_reason='',sent_at=COALESCE(sent_at,$4),updated_at=$4,
		error_code=CASE WHEN error_code IN ($5,$6,$7) AND NOT EXISTS (SELECT 1 FROM status_events WHERE message_id=$1 AND source='event') THEN NULL ELSE error_code END,
		error_text=CASE WHEN error_code IN ($5,$6,$7) AND NOT EXISTS (SELECT 1 FROM status_events WHERE message_id=$1 AND source='event') THEN NULL ELSE error_text END,
		status=CASE WHEN EXISTS (SELECT 1 FROM status_events WHERE message_id=$1 AND source='event') THEN status ELSE $3 END WHERE id=$1`,
		msgID, providerID, status, s.now(), codeNoAnswer, codeUnavailable, codeShareLinkUnavailable); err != nil {
		return err
	}
	var seen int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM status_events WHERE message_id=$1 AND source='send'`, msgID).Scan(&seen); err != nil {
		return err
	}
	if seen == zero {
		evID, _, err := s.addStatus(ctx, tx, msgID, statusFromSend, "", status, "", s.now(), nil, nil, nil, nil)
		if err != nil {
			return err
		}
		if err := s.storeCarrier(ctx, tx, msgID, carrierSend, evID, carrier); err != nil {
			return err
		}
		if withheld {
			if _, err := tx.ExecContext(ctx, `UPDATE status_events SET carrier_note=$2 WHERE id=$1`, evID, carrierWithheld); err != nil {
				return err
			}
		}
	}
	if providerID != "" {
		if err := s.applyEarly(ctx, tx, msgID, provider, providerID); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *Server) failSend(ctx context.Context, msgID, code, msg string, cause error) (string, error) {
	retry := temporary(cause)
	if retry && code != codeShareLinkUnavailable {
		code = codeUnavailable
		if maybeSent(cause) {
			code = codeNoAnswer
		}
	}
	// A text another request's answer already gave a provider message id or a status
	// (a repeat in flight when the first answer landed) went out; this try's failure
	// doesn't change it.
	r, err := s.c.DB.ExecContext(ctx, `UPDATE messages SET status='failed',error_code=$2,error_text=$3,updated_at=$4
		WHERE id=$1 AND provider_message_id IS NULL AND NOT EXISTS (SELECT 1 FROM status_events WHERE message_id=$1 AND source='event')`, msgID, code, msg, s.now())
	if err != nil {
		return "", err
	}
	if n, err := r.RowsAffected(); err != nil {
		return "", err
	} else if n == int64(zero) {
		s.c.Log.Printf("texting: send %s: this try failed (%s), but the provider had already taken the text", msgID, code)
		return s.takenStatus(ctx, msgID)
	}
	s.c.Log.Printf("texting: send %s failed: %s", msgID, code)
	var ae *apiError
	if errors.As(cause, &ae) && ae.Code == "too_large" {
		return statusFailed, &inputError{Status: http.StatusUnprocessableEntity, Code: "too_large", Msg: msg}
	}
	return statusFailed, &inputError{Status: http.StatusBadGateway, Code: code, Msg: msg, Retry: retry}
}

// notHandedOver answers deliver for a text that was no longer in the status from when it
// was to be handed over. A text the provider already took (it has a provider message id)
// went: its status is the answer, with no error. Any other text didn't go from this call,
// so the answer is a conflict, never a success: a held text cancelled after the release
// listed it isn't counted as released, and a reminder whose text failed meanwhile isn't
// recorded as sent. The conflict is marked Retry only while the text may still go:
// another call is handing it over now (a repeat then reads the answer that call stores),
// or it failed in a way a repeat may send again (retryableFailure). A text that failed
// for good (a refused share link, too large, a provider's refusal) or was scheduled,
// held or cancelled meanwhile isn't marked Retry, so a reminder records the outcome at
// once, with the text's message_id, instead of waiting a pass.
func (s *Server) notHandedOver(ctx context.Context, msgID, from string) (string, error) {
	var status, code, providerID string
	var created time.Time
	if err := s.c.DB.QueryRowContext(ctx, `SELECT status,COALESCE(error_code,''),COALESCE(provider_message_id,''),created_at FROM messages WHERE id=$1`, msgID).
		Scan(&status, &code, &providerID, &created); err != nil {
		return "", err
	}
	if providerID != "" {
		return status, nil
	}
	s.c.Log.Printf("texting: text %s wasn't handed over: it is %s now, not %s", msgID, status, from)
	retry := status == statusSending || retryableFailure(status, code, "", s.remembered(created))
	msg := "The text changed before it was handed to the provider (it is " + status + " now), so it wasn't sent."
	if retry {
		msg += " It can be tried again."
	}
	return "", &inputError{Status: http.StatusConflict, Code: codeTextChanged, Msg: msg, Retry: retry,
		Extra: map[string]any{"message_id": msgID, "status": status}}
}

// takenStatus is the status of a text the provider has already taken, for a try that
// found it so: it isn't handed over again or marked failed.
func (s *Server) takenStatus(ctx context.Context, msgID string) (string, error) {
	var status string
	if err := s.c.DB.QueryRowContext(ctx, `SELECT status FROM messages WHERE id=$1`, msgID).Scan(&status); err != nil {
		return "", err
	}
	return status, nil
}

// temporary says a provider or core error may clear up by itself: the service didn't
// answer, answered unavailable, asked to slow down or failed on its side. A refusal that
// names a reason, such as invalid_input or too_large, isn't temporary.
func temporary(err error) bool {
	var ae *apiError
	if !errors.As(err, &ae) {
		return true
	}
	return ae.NoAnswer || ae.Code == codeUnavailable || ae.Code == "core_unavailable" || ae.Status == http.StatusTooManyRequests || ae.Status >= http.StatusInternalServerError
}

// maybeSent says a temporary send failure may have come after the provider took the text:
// no answer came back (the core or the provider didn't answer, the core said the provider
// didn't answer with its own 409, or the answer couldn't be read), or the call failed with
// a 5xx after it was sent. A provider's own refusal in
// the contract's envelope (unavailable) and a 429 asking Texting to slow down sent nothing.
func maybeSent(err error) bool {
	var ae *apiError
	if !errors.As(err, &ae) {
		return true
	}
	if ae.NoAnswer {
		return true
	}
	if ae.Answered || ae.Status == http.StatusTooManyRequests {
		return false
	}
	return ae.Status >= http.StatusInternalServerError
}

// shareLink asks the core for a one-time share link (CORE-44). It is passed to the
// provider and never stored, logged or shown.
func (s *Server) shareLink(ctx context.Context, tok, fileID string) (string, error) {
	var out struct {
		URL string `json:"url"`
	}
	if err := s.call(ctx, http.MethodGet, "/api/v1/files/"+url.PathEscape(fileID)+"/share-link", tok, nil, &out); err != nil {
		return "", err
	}
	if out.URL == "" {
		return "", errors.New("the core returned no share link")
	}
	return out.URL, nil
}

// autoReply answers a carrier keyword. It skips consent and quiet hours, which carriers
// expect for these three replies. key ties the reply to the text it answers, so a retry
// finishes a reply already written instead of writing a second one.
func (s *Server) autoReply(ctx context.Context, convID, tmpl, key string) error {
	var prior, status, code, providerID string
	var created time.Time
	err := s.c.DB.QueryRowContext(ctx, `SELECT id,status,COALESCE(error_code,''),COALESCE(provider_message_id,''),created_at FROM messages WHERE request_key=$1`, key).
		Scan(&prior, &status, &code, &providerID, &created)
	fresh := err == nil && s.remembered(created)
	switch {
	case err == nil && ((status == statusSending && fresh) || retryableFailure(status, code, providerID, fresh)):
		return swallowInput(s.deliver(ctx, prior, "", status))
	case err == nil && status == statusSending:
		// Stopped while being handed over more than requestKeep ago: the provider may no
		// longer remember the request, so the reply isn't sent again. It is marked as one
		// whose answer was lost, and is filed as possibly sent.
		_, err := s.c.DB.ExecContext(ctx, `UPDATE messages SET status='failed',error_code=$2,error_text=$3,updated_at=$4 WHERE id=$1 AND status='sending'`,
			prior, codeNoAnswer, staleMaybeSentMsg, s.now())
		return err
	case err == nil:
		return nil
	case !errors.Is(err, sql.ErrNoRows):
		return err
	}
	values, _, err := s.settings(ctx)
	if err != nil {
		return err
	}
	if !on(values, "texting_on") || strings.TrimSpace(tmpl) == "" {
		return nil
	}
	f, _, err := s.firm(ctx)
	if err != nil {
		return err
	}
	conv, err := s.loadConv(ctx, convID)
	if err != nil {
		return err
	}
	id, err := s.insertOut(ctx, outText{Body: fill(tmpl, map[string]string{"firm_name": f.Name}), Kind: kindAutoReply, SentBy: bySystem, RequestKey: key}, conv, statusSending, "", nil)
	if err != nil {
		return err
	}
	return swallowInput(s.deliver(ctx, id, "", statusSending))
}

// swallowInput drops a send failure already recorded on the message for good. A
// temporary failure, such as a provider outage, and anything else is returned, so the
// delivery is retried and the reply stays owed.
func swallowInput(_ string, err error) error {
	var ie *inputError
	if errors.As(err, &ie) && !ie.Retry {
		return nil
	}
	return err
}

// sendDue sends texts whose quiet-hours wait is over, checking opt-out and consent again.
// A text whose conversation's provider is no longer linked goes as a reply would then
// (moveQueued).
func (s *Server) sendDue(ctx context.Context) error {
	ctx = withSettingsCache(ctx)
	rows, err := s.c.DB.QueryContext(ctx, `SELECT m.id,c.id,c.outside_e164,m.sent_by FROM messages m JOIN conversations c ON c.id=m.conversation_id
		WHERE m.status='scheduled' AND m.send_at <= $1 ORDER BY m.send_at,m.id LIMIT $2`, s.now(), inboxBatch)
	if err != nil {
		return err
	}
	type due struct{ id, conv, to, by string }
	list := []due{}
	for rows.Next() {
		var d due
		if err := rows.Scan(&d.id, &d.conv, &d.to, &d.by); err != nil {
			rows.Close()
			return err
		}
		list = append(list, d)
	}
	rows.Close()
	if len(list) == zero {
		return nil
	}
	values, _, err := s.settings(ctx)
	if err != nil {
		return err
	}
	linked, err := s.providersLinked(ctx)
	if err != nil {
		return err
	}
	for _, d := range list {
		state, err := s.consentState(ctx, d.to)
		if err != nil {
			return err
		}
		// A text that may already have gone leaves the queue first (failed:no_answer, or the
		// status its provider gave when the provider took it), so the opt-out cancel below
		// never takes its "may have been sent" note away or cancels a text that went, and
		// a text the provider took isn't listed again on every pass. This runs while
		// texting is off too: it hands nothing over.
		if kept, err := s.keepQueuedMaybeSent(ctx, d.id, statusScheduled); err != nil {
			return err
		} else if kept {
			continue
		}
		if !on(values, "texting_on") {
			continue
		}
		if state == consentOptedOut || (on(values, "require_consent") && state != consentOptedIn && d.by != byUser) {
			code := "no_consent"
			if state == consentOptedOut {
				code = "opted_out"
			}
			if _, err := s.c.DB.ExecContext(ctx, `UPDATE messages SET status='cancelled',error_code=$4,error_text=$2,updated_at=$3 WHERE id=$1 AND status='scheduled' AND COALESCE(error_code,'')<>'no_answer' AND provider_message_id IS NULL`, d.id, "The number opted out or has no consent on record.", s.now(), code); err != nil {
				return err
			}
			continue
		}
		id, err := s.moveQueued(ctx, values, linked, d.id, d.conv, statusScheduled, "")
		if err != nil {
			s.c.Log.Printf("texting: scheduled text %s: %v", d.id, err)
			continue
		}
		if id == "" {
			continue
		}
		// moveQueued answers the text itself, still scheduled, or its copy on the firm's
		// other number, stored sending.
		from := statusScheduled
		if id != d.id {
			from = statusSending
		}
		if _, err := s.deliver(ctx, id, "", from); err != nil {
			s.c.Log.Printf("texting: scheduled text %s: %v", id, err)
		}
	}
	return nil
}

// moveQueued is the text to hand to a provider when a held or scheduled text (status)
// goes: the text itself while its conversation's provider is linked, else the copy that
// goes from the firm's other number as a reply would (moveText, under the same rules).
// When the move is refused (a conversation on a different matter, a file that no longer
// passes, no provider to pick), the text is marked failed with that reason and "" is
// returned; "" is also returned when the text changed in the meantime. A temporary fault
// leaves the text as it is, for the next pass.
//
// A queued text that may already have reached its provider (it carries codeNoAnswer and
// no provider message id) is never handed over or moved from here, since a queued text
// goes with no 7-day check: it is set back to failed, so it is filed as possibly sent,
// and "" is returned. resendPrior never queues such a text; this keeps the rule for any
// that was.
func (s *Server) moveQueued(ctx context.Context, values map[string]string, linked []string, msgID, convID, status, tok string) (string, error) {
	if kept, err := s.keepQueuedMaybeSent(ctx, msgID, status); err != nil || kept {
		return "", err
	}
	conv, err := s.loadConv(ctx, convID)
	if err != nil {
		return "", err
	}
	if contains(linked, conv.Provider) {
		return msgID, nil
	}
	id, _, _, err := s.moveText(ctx, values, linked, conv, msgID, "", tok, func(st, code, pid string) bool {
		return st == status && pid == "" && code != codeNoAnswer
	})
	if errors.Is(err, errNotMovable) {
		return "", nil
	}
	var ie *inputError
	if errors.As(err, &ie) && ie.Code == codeConversationChanged {
		// The conversation on the firm's other number went away between finding it and
		// moving the text, as when the spam sweep deletes an empty one at that moment. That
		// clears up by itself, so the text stays as it is for the next pass.
		s.c.Log.Printf("texting: text %s waits: its conversation on the firm's other number changed while it moved", msgID)
		return "", nil
	}
	if errors.As(err, &ie) && !ie.Retry {
		s.c.Log.Printf("texting: text %s can't go from the firm's other number: %s", msgID, ie.Code)
		if _, err := s.c.DB.ExecContext(ctx, `UPDATE messages SET status='failed',error_code=$3,error_text=$4,updated_at=$5 WHERE id=$1 AND status=$2`,
			msgID, status, ie.Code, ie.Msg, s.now()); err != nil {
			return "", err
		}
		return "", nil
	}
	return id, err
}

// keepQueuedMaybeSent takes a held or scheduled text (status) out of its queue when it
// may already have gone, and says whether it did. Every queue runs it before anything else
// touches such a text: an opt-out cancel or a reminder's cancel would lose its "may have
// been sent" note or mark a text that went as cancelled, a quiet-hours reschedule would
// hand it over later with no 7-day check, and deliver never hands over a text the provider
// already took, so it would stay queued and be listed on every pass.
//
// A text the provider already took (it has a provider message id) gets the status its
// provider's answers give (providerStatusSQL), with no hold reason or send time; a
// "may have been sent" or "try again" mark no longer holds and is cleared, as recordSend
// clears it. A text that may have reached its provider with no answer back (codeNoAnswer,
// no provider message id) goes back to failed, so it is filed once with the note that it
// may have been sent.
func (s *Server) keepQueuedMaybeSent(ctx context.Context, msgID, status string) (bool, error) {
	r, err := s.c.DB.ExecContext(ctx, `UPDATE messages SET status=`+providerStatusSQL+`,hold_reason='',send_at=NULL,updated_at=$3,
		error_code=CASE WHEN error_code IN ($4,$5,$6) THEN `+providerErrorSQL+` ELSE error_code END,
		error_text=CASE WHEN error_code IN ($4,$5,$6) THEN `+providerErrorTextSQL+` ELSE error_text END
		WHERE id=$1 AND status=$2 AND provider_message_id IS NOT NULL`, msgID, status, s.now(), codeNoAnswer, codeUnavailable, codeShareLinkUnavailable)
	if err != nil {
		return false, err
	}
	if n, err := r.RowsAffected(); err != nil {
		return false, err
	} else if n > int64(zero) {
		s.c.Log.Printf("texting: text %s was %s, but the provider already took it, so it takes the status the provider gave", msgID, status)
		return true, nil
	}
	r, err = s.c.DB.ExecContext(ctx, `UPDATE messages SET status='failed',hold_reason='',send_at=NULL,error_text=$3,updated_at=$4
		WHERE id=$1 AND status=$2 AND error_code=$5 AND provider_message_id IS NULL`, msgID, status, noAnswerNote, s.now(), codeNoAnswer)
	if err != nil {
		return false, err
	}
	n, err := r.RowsAffected()
	if err != nil {
		return false, err
	}
	if n == int64(zero) {
		return false, nil
	}
	s.c.Log.Printf("texting: text %s may already have been sent, so it isn't handed over again", msgID)
	return true, nil
}

// providerStatusSQL is the status a messages row ($1 is its id) takes from its provider's
// answers, as recordSend and applyStatus set it: the latest final status (delivered,
// failed, undelivered), else the latest message.status, else the send answer's status,
// else queued.
const providerStatusSQL = `COALESCE(
		(SELECT se.status FROM status_events se WHERE se.message_id=$1 AND se.status IN ('delivered','failed','undelivered') ORDER BY se.created_at DESC,se.id DESC LIMIT 1),
		(SELECT se.status FROM status_events se WHERE se.message_id=$1 AND se.source='event' ORDER BY se.created_at DESC,se.id DESC LIMIT 1),
		(SELECT se.status FROM status_events se WHERE se.message_id=$1 AND se.source='send' ORDER BY se.created_at DESC,se.id DESC LIMIT 1),
		'queued')`

// providerErrorSQL and providerErrorTextSQL are the error a message.status gave the row
// ($1), the latest one, or null.
const (
	providerErrorSQL     = `(SELECT se.error_code FROM status_events se WHERE se.message_id=$1 AND se.source='event' AND se.error_code IS NOT NULL ORDER BY se.created_at DESC,se.id DESC LIMIT 1)`
	providerErrorTextSQL = `(SELECT se.error_text FROM status_events se WHERE se.message_id=$1 AND se.source='event' AND se.error_code IS NOT NULL ORDER BY se.created_at DESC,se.id DESC LIMIT 1)`
)

// writeTimeline adds texting.message_in or texting.message_out to the matter's timeline.
// A walled matter refuses the module's own token; the event waits for someone inside the
// wall to open the conversation, and is written with their context then.
func (s *Server) writeTimeline(ctx context.Context, tok, msgID string) {
	var dir, body, matter, state string
	if err := s.c.DB.QueryRowContext(ctx, `SELECT m.direction,m.body,COALESCE(c.matter_id,''),m.timeline_state FROM messages m JOIN conversations c ON c.id=m.conversation_id WHERE m.id=$1`, msgID).
		Scan(&dir, &body, &matter, &state); err != nil || matter == "" || state != "pending" {
		return
	}
	action := eventMessageIn
	if dir == "out" {
		action = eventMessageOut
	}
	summary := clip(body, timelineChars)
	if strings.TrimSpace(summary) == "" {
		summary = "Picture or file"
	}
	if err := s.writeEvent(ctx, tok, action, msgID, matter, summary); err != nil {
		if !isRefused(err) {
			s.c.Log.Printf("texting: timeline for message %s: %v", msgID, err)
		}
		return
	}
	_, _ = s.c.DB.ExecContext(ctx, `UPDATE messages SET timeline_state='written',updated_at=$2 WHERE id=$1`, msgID, s.now())
}

// catchUp writes the waiting timeline events, files the staged pictures and files every
// due text of a linked conversation as a record, with the viewer's context so a walled
// matter accepts them.
func (s *Server) catchUp(ctx context.Context, tok, convID string) {
	rows, err := s.c.DB.QueryContext(ctx, `SELECT id FROM messages WHERE conversation_id=$1 AND timeline_state='pending' AND status NOT IN ('held','scheduled','cancelled','failed','sending') ORDER BY created_at`, convID)
	if err != nil {
		return
	}
	list := []string{}
	for rows.Next() {
		var id string
		if rows.Scan(&id) == nil {
			list = append(list, id)
		}
	}
	rows.Close()
	for _, id := range list {
		s.writeTimeline(ctx, tok, id)
	}
	s.fileStaged(ctx, tok, convID)
	s.fileConversation(ctx, tok, convID)
}
