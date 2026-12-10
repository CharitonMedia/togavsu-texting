package acceptance

import (
	"net/http"
	"strings"
	"testing"

	"github.com/CharitonMedia/togavsu/pkg/modulekit/coretest"
)

// Signing links by text (batch 3 PRD 11.5, MOD-SIG-05, B3-INT-02), on the CORE-42 fixture
// (future_core_pg_test.go). The signature kind answers as the integration core's
// GET /api/v1/portal/links?kind=signature&id=<signing request id> does: the portal page
// /portal/signatures/{id}, which needs the portal sign-in. Texting takes that address from
// the core and never builds one.

func smsOK(t *testing.T, what string, resp map[string]any) map[string]any {
	t.Helper()
	if ok, _ := resp["ok"].(bool); !ok {
		t.Fatalf("%s: %v", what, resp)
	}
	res, _ := resp["result"].(map[string]any)
	if id, _ := res["message_id"].(string); id == "" {
		t.Fatalf("%s: no message_id in %v", what, resp)
	}
	return res
}

// A signer set to text gets the signing link through sms.send.v1 with link_kind signature
// and link_id the signing request id. The address is the core's portal signing page, read
// with the caller's viewer context, and goes where body has {link}. A resend with the same
// link_id gets the same address. An unknown signing request, a body without {link} and an
// unknown link kind send nothing, and an opted-out signer's text is refused as opted_out.
func TestSigningLinkByText(t *testing.T) {
	k, w := setup(t)
	k.future.enable()
	k.want(k.consent(coretest.Staff, averyNumber), http.StatusOK)
	a := k.fakes[providerA]
	sig := uuid()
	k.future.signingRequest(sig)
	link := "https://portal.example.test/portal/signatures/" + sig
	words := "Example Law LLC: your engagement letter is ready to sign: {link}"
	want := strings.ReplaceAll(words, "{link}", link)
	input := map[string]any{"contact_id": w.Avery, "matter_id": w.Matter, "to_e164": averyNumber, "body": words,
		"kind": "link_notice", "link_kind": "signature", "link_id": sig}

	res := smsOK(t, "signing link", k.smsSend(coretest.Staff, uuid(), input))
	msg, _ := res["message_id"].(string)
	sends := a.Sends()
	if len(sends) != 1 || sends[0].Body != want || sends[0].To != averyNumber {
		t.Fatalf("signing link sends %+v, want one to %s with %q", sends, averyNumber, want)
	}
	reads := k.future.portalLinkReads()
	if len(reads) != 1 || reads[0].kind != "signature" || reads[0].id != sig || !reads[0].context {
		t.Fatalf("portal link reads %+v, want one signature read for %s with the viewer's context", reads, sig)
	}
	if got := k.str(`SELECT kind||':'||body||':'||sent_by FROM messages WHERE id=$1`, msg); got != "link_notice:"+want+":module" {
		t.Fatalf("stored signing text is %q", got)
	}

	// A resend (PRD 11.6) is a new text with the same link_kind and link_id.
	smsOK(t, "signing link resend", k.smsSend(coretest.Staff, uuid(), input))
	if n := sendsOf(a, want); n != 2 {
		t.Fatalf("the signing link went %d times after the resend, want twice with the same address", n)
	}

	// A signing request the core gives no address for sends nothing.
	other := uuid()
	missing := map[string]any{"contact_id": w.Avery, "matter_id": w.Matter, "body": words, "kind": "link_notice", "link_kind": "signature", "link_id": other}
	if code := errCode(k.smsSend(coretest.Staff, uuid(), missing)); code != "not_found" {
		t.Fatalf("unknown signing request answered %q, want not_found", code)
	}
	// link_kind signature needs {link} in body, and a kind the contract doesn't list is
	// refused before the core is asked.
	noLink := map[string]any{"contact_id": w.Avery, "matter_id": w.Matter, "body": "Please sign " + link, "kind": "link_notice", "link_kind": "signature", "link_id": sig}
	if code := errCode(k.smsSend(coretest.Staff, uuid(), noLink)); code != "invalid_input" {
		t.Fatalf("signature link without {link} answered %q, want invalid_input", code)
	}
	odd := map[string]any{"contact_id": w.Avery, "matter_id": w.Matter, "body": words, "kind": "link_notice", "link_kind": "docuseal", "link_id": sig}
	if code := errCode(k.smsSend(coretest.Staff, uuid(), odd)); code != "invalid_input" {
		t.Fatalf("unknown link kind answered %q, want invalid_input", code)
	}
	if n := len(k.future.portalLinkReads()); n != 3 {
		t.Fatalf("%d portal link reads, want 3 (two sends and the unknown request)", n)
	}

	// An opted-out signer's text is refused and the sender sees why.
	k.received(providerA, "a-in-stop-sig", averyNumber, "STOP")
	if code := errCode(k.smsSend(coretest.Staff, uuid(), input)); code != "opted_out" {
		t.Fatalf("signing link after STOP answered %q, want opted_out", code)
	}
	if n := sendsOf(a, want); n != 2 {
		t.Fatalf("the signing link went %d times, want only the first two", n)
	}
}

// A core that doesn't serve the signature kind yet refuses it as a validation error.
// Texting answers invalid_input, as the contract says for that core, sends nothing and
// keeps that answer for a repeat of the same request_id.
func TestSigningLinkCoreWithoutSignatureKind(t *testing.T) {
	k, w := setup(t)
	k.future.enable()
	k.future.withoutSignatureKind()
	k.want(k.consent(coretest.Staff, averyNumber), http.StatusOK)
	sig := uuid()
	k.future.signingRequest(sig)
	input := map[string]any{"contact_id": w.Avery, "matter_id": w.Matter, "body": "Please sign: {link}",
		"kind": "link_notice", "link_kind": "signature", "link_id": sig}
	req := uuid()
	for i := 0; i < 2; i++ {
		if code := errCode(k.smsSend(coretest.Staff, req, input)); code != "invalid_input" {
			t.Fatalf("try %d on a core without the signature kind answered %q, want invalid_input", i+1, code)
		}
	}
	if n := len(k.fakes[providerA].Sends()); n != 0 {
		t.Fatalf("%d texts went", n)
	}
	if n := k.count(`SELECT COUNT(*) FROM messages WHERE direction='out'`); n != 0 {
		t.Fatalf("%d outbound texts stored, want none", n)
	}
	if n := len(k.future.portalLinkReads()); n != 1 {
		t.Fatalf("%d portal link reads, want 1: the repeat gets the stored answer", n)
	}
}
