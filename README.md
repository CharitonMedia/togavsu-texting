# Texting

A Togavsu marketplace module for two-way client texting. docs/SPEC.md holds the
requirements. Provider contracts are in docs/contracts.

- `go run ./cmd/texting serve` runs the module.
- `go run ./cmd/texting package` writes the signed package.
- `go test -p 1 ./...` runs the unit tests. Set `TOGAVSU_TEST_DATABASE_URL` to
  a Postgres database to run the acceptance suite in acceptance/.

Parts that wait on core changes are held in package/pending.yaml.

Texts on a matter are never deleted, even when the matter is closed, archived or
deleted. Every text sent or received on a matter is filed in full on the matter as a
record file, with its delivery history and every carrier record the provider passed on.
Texts on no matter can be deleted as spam, and are deleted automatically
unlinked_text_days (default 30) after they arrived. Each conversation on no matter has
an Assign to matter button. Postgres triggers that Texting installs refuse any delete or
change of a text on a matter, whatever runs the SQL. They still let a core matter merge
move a conversation and its record files from the merged matter to the surviving one,
since the texts stay on a matter and are never deleted; taking a conversation off its
matter is refused. The section "Texts kept as records" in docs/SPEC.md has the
design.

Each picture a client texts in is fetched through the provider's media operation and
saved in Texting (staged, then filed on the matter once there is one). Only after the
bytes are saved does Texting call the provider's media_filed for that picture, so the
provider can delete its own copy; until then the provider keeps it and answers every
media call with the file. A failed media_filed is tried again on every processor pass
until the provider answers ok, and never holds up filing. A provider built before
media_filed existed doesn't offer it, so Texting counts those pictures as confirmed.

A reply in a conversation goes from that conversation's firm number, through the
provider that owns it, while that provider is linked. Once it is no longer linked, the
reply goes through the provider the Provider setting picks, from that provider's number
assigned to the sender (else a shared one). That opens or continues the conversation
between the new firm number and the same client number, on the same contact and matter,
and the earlier conversation's thread shows a note that texts to this client now go from
the new number. When the client's conversation on the new number is already on a different
matter, the reply is refused as filed_elsewhere, whoever sends it. A reply refused by any
check (opt-out, consent, quiet hours, files) leaves no note and no link. A held or
scheduled reply goes the same way when it goes. A repeat of a send that failed and sent
nothing goes the same way too, after the same checks. A repeat of a send that may have
reached the old provider (no answer came back, or it stopped while being handed over) is
never sent from the new number, since that provider can't tell it apart from a new text:
it answers send_failed, saying the text may have been sent, and is filed as such. With no
linked provider to pick, the reply is refused as texting_off and nothing is sent.

A send that failed for a temporary reason is stored as unavailable when it sent nothing
(the provider refused it as unavailable, or a 429) and as no_answer when it may have
reached the provider (no answer came back, or a 5xx after the call was sent). The core
forwards a provider's own answer whatever its status, and answers 409 conflict itself,
outside the contract's envelope, when the provider didn't answer the forwarded call; Texting
reads that 409 as no answer too. Only no_answer texts are filed with the note that they may
have been sent. A repeat of a no_answer text, or of one that stopped while being handed
over, goes to the same provider only within 7 days of when the text was written, the time
the contracts say a provider remembers a request. After that it isn't sent again: it
answers send_failed, saying the text may have been sent. When the provider's answer to the
first try arrives after a repeat marked the text no_answer, the text takes the answer and
the no_answer code and note go.

A repeat of a text that may have reached its provider is never cancelled, held or queued
for the morning. When the number has opted out, has no consent on record, or an automated
repeat comes in quiet hours, the repeat is refused (opted_out, no_consent or quiet_hours)
and the text stays failed as no_answer, so it is filed once with the note that it may have
been sent. A held or queued text is handed over later with no 7-day check and may move to
the firm's other number, so a queued text that carries no_answer is set back to failed
instead of going, before an opt-out cancel or a quiet-hours reschedule can touch it, and
recording consent doesn't count it. Once the provider has given a text its message id, no
later try hands it over again or marks it failed. A text is handed over only while it is
still in the status the pass or call found it in, so a reminder text cancelled after the
scheduled pass listed it (the reminder moved) never goes. Such a refused hand-over is an
error (text_changed), never a success: recording consent doesn't count a held text
cancelled in the meantime, and a reminder whose text failed just before its repeat went
stays scheduled (the refusal is marked "try again" while the text is still being handed
over, or failed in a way a repeat may send again) and goes on the next pass. A text that
failed for good (a refused share link, too large, a provider's refusal) or was scheduled,
held or cancelled meanwhile isn't marked "try again": the reminder is recorded skipped at
once and keeps the text's message_id, so a later move or cancel of the reminder still
finds the text. A reminder whose repeat is refused in quiet hours stays scheduled and goes
on the first pass after they end. When a reminder moves or is cancelled, a text it left
waiting that may already have gone isn't cancelled: it goes back to failed as no_answer
first and keeps its note. A queued text the provider already took (it has a provider
message id) leaves the queue with the status the provider gave, so it isn't cancelled and
isn't listed again on every pass. The scheduled pass does this while texting is off too.

sms.send.v1 takes link_kind invoice, plan, payment_method or signature, with link_id. For
signature, link_id is the signing request id. Texting asks the core for the client portal
address (CORE-42, GET /api/v1/portal/links with the caller's context) and puts it where
body has {link}; it never builds an address. The signature address is the portal page that
opens signing after the portal sign-in, so the text filed on the matter holds no address
that signs without one. When the core won't give the address (a core that doesn't serve the
kind answers 400 validation; the pinned core answers 409 when the record has no portal page
right now, such as a signing link while lawpay-docuseal is off), the send answers
invalid_input and sends nothing. A body may carry a web address only over https: one with
http:// is invalid_input. A body with any link_kind (invoice, plan, payment_method or
signature) carries no web address of its own; its one link is the core's page in place of
{link}. Texting refuses such a body as invalid_input when it holds "://", "www.", a dotted
IPv4 address, a domain-like token followed by "/", "?", "#" or a port (docuseal.example/s/abc,
sign.example.zz?id=abc, sign.example.zz:8443), or a host ending in a real top-level domain
from the public suffix list or a reserved test name (example.com, mysite.ai, rb.gy,
sign.example.test). Whole email addresses (mary.law@firm.com) are taken out before that
check, and a token whose last label is written in title case is read as prose unless it is
an address ending such as Com, so "Dr. Smith", "9 a.m.", "St.Louis/KC", "U.S.Bank",
"Mo.Ct.App.", "Mo.App. E.D.", "2:24-cv-123" and "contract.pdf" pass.

The matcher finds the contacts holding an incoming number through the core's phone lookup
(CORE-43, GET /api/v1/contacts/lookup-phone). A contact whose only matters are walled from
Texting comes back with no matter, so the text waits in triage under that contact, seen
only by people who can read the contact, rather than as an unknown number. Viewer reads
(triage candidates, assign, consent on a bare number) still list contacts with the
viewer's own access. The lookup marks a contact who is a party on a matter walled from
Texting (has_hidden_matters). Such a contact's text is never filed on the one open matter
Texting can see, since it may be about the walled work: it waits in triage under the
contact for a person to assign.

Payment plan notices follow payments.plan_offered and payments.plan_occurrence_failed,
which the core sends only to a module with payments:read; each carries the core's plan or
payment method link. A notice goes to the plan's payer, who may be any contact on the
matter, never to the primary client in the payer's place: just before it goes, Texting
reads the plan (GET /api/v1/payment-plans/{id}), takes payer_contact_id, checks the payer
is a party on the matter and texts the payer's mobile number under the payer's consent.
Texting reads the plan with its own token (payments:read). A "ready to review" notice goes
only while the plan is offered, and a failed-payment notice only while it is active or past
due; otherwise the notice is recorded cancelled. A plan the core answers not found for is
recorded cancelled when Texting can still read the matter, and skipped when it can't (the
core answers not found for a plan on a walled matter). A payer with no mobile number or no
consent is recorded skipped with the reason. A plan read or a portal link the core refuses
with 409 (for a portal link: the firm's web address isn't set, or the client portal is off)
is recorded skipped with the core's reason, not retried. Invoice reminders are held in
package/pending.yaml: the core sends invoices.due_soon but neither it nor GET
/api/v1/invoices/{id} carries the due date.

A scheduled or held text whose move to the firm's other number finds that conversation
changed under it (deleted as spam at that moment) waits for the next pass. Recording
consent counts only the held texts that went to a provider or now wait to go.

go.mod pins the core at 25ce67b2 (core pull request 207, ahead of its merge), which has
the core's record files, the CORE-42 signature link kind, CORE-43 phone lookup with
has_hidden_matters, CORE-44 share links, the payment plan events and the plan read for a
module's own token, so everything builds and runs without a local go.work.
