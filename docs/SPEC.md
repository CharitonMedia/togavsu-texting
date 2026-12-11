# Texting (texting): module specification

This is the texting module's part of the approved batch 3 PRD (togavsu-features-batch3-prd.md). Section 8 is copied word for word, followed by the parts of sections 2 and 3 that apply to this module, also word for word. It wins over every other source on what it states.

## 8. Texting (texting)

### 8.1 Purpose

Staff and clients text each other from a firm number, and every text lands on the right matter. Togavsu sends event and invoice reminders by text with the client's pay link, keeps each number's consent and opt-out, and gives other modules a way to text a client a link. Erin and clients asked for it.

### 8.2 What Unified does and what carries over

Unified never sent a text. It built the parts and planned the rest, and those carry over:

- **Zoom Phone as the carrier.** Unified's Zoom server-to-server app already holds the five SMS scopes, and its empty zoom_sms_messages table was the planned store. The Zoom provider is in phone-zoom (section 9).
- **The webhook receiver.** A signature check (Zoom's x-zm-signature HMAC), an inbox table that stores every delivery before processing, and a processor that works the inbox every 15 seconds. Each provider module keeps this shape.
- **The matcher.** The phone module's rule, from Unified: when exactly one contact holds the number and that contact has exactly one open or on-hold matter, the message goes to that matter; anything else goes to triage.

Unified's standing decision "SMS killed if per-message cost significant" is replaced by Patrick's Dec 9 answer: "We should do it." The admin page shows each month's message count and, when the provider reports it, the cost, so the firm sees what texting costs.

### 8.3 Shape

texting is a hub like the phone module: it does nothing alone, and a provider module carries the messages. Providers in this batch are phone-zoom (section 9) and texting-telnyx (section 10). phone-google doesn't provide texting, because Google Voice offers no business texting API. The firm picks which installed provider sends (module setting provider); inbound messages come in from every linked provider.

Contracts (CORE-40):

- **sms.provider.v1**, provided by each provider, consumed by texting. Operations: numbers (the firm numbers the provider can text from: provider_number_id, e164, label, provider_user_id or null for shared); send (provider_number_id, to_e164, body, media as core file share links from CORE-44) returning provider_message_id and status; media (an opaque media_ref) returning content_type and bytes_base64, with too_large and expired errors like phone.provider.v1's artifact. Events to texting: message.received (provider, provider_message_id, provider_number_id, from_e164, to_e164, body, media_refs, received_at) and message.status (provider_message_id, status queued, sent, delivered, failed or undelivered, error_code, error_text, cost and currency when known).
- **sms.send.v1**, provided by texting, consumed by any module. Operation send (contact_id, matter_id, body, kind link_notice or reminder or message, optional link_kind and link_id for CORE-42) returning message_id and status, with errors no_consent, opted_out, no_number, quiet_hours (with the time it will go) and texting_off.

### 8.4 Numbers and conversations

- The admin maps each provider number as shared (one inbox for the firm or a team) or assigned to a user. A user's assigned number sends as that user.
- A conversation is one firm number and one outside number. It links to one contact and one matter, chosen by the matcher or by staff. Later messages follow the conversation's link until someone changes it.
- Unmatched conversations go to triage with the candidate contacts and matters from CORE-43. Staff link a conversation, make a new contact from it (contacts:write), or mark it not client business, which keeps it out of every matter.

### 8.5 Screens

- **Texts inbox** (/m/texting/): conversations with unread counts, filters for mine, shared, triage and done, assign to a user, and mark done. A conversation opens as a thread with the compose box, saved snippets, and an attach picker.
- **Matter tab Texts:** every conversation linked to the matter, with compose to any contact on the matter who has a mobile number.
- **Contact page panel Texts:** the contact's conversations and consent state.
- **Home widget:** unread texts for me.
- **Admin:** provider, numbers, consent rules, quiet hours, reminders, snippets, the reminder and notice texts, and the monthly count and cost.

### 8.6 Consent and opt-out

- Each phone number has a consent state: none, opted_in or opted_out, with the source (staff recorded, intake form, inbound text, portal), who recorded it and when.
- require_consent (default on): an outbound text to a number with no consent is held, and staff see Record consent, which asks how the client agreed. Reason: carriers and federal rules on business texting expect consent on record before a firm starts a text thread. A firm that handles consent another way turns it off.
- inbound_counts_as_consent (default on): when a client texts the firm first, replies are allowed.
- STOP, STOPALL, UNSUBSCRIBE, CANCEL, END and QUIT (any case, alone in the message) set opted_out and send stop_reply once. START, UNSTOP and YES set opted_in and send start_reply. HELP sends help_reply. The three replies are settings with plain defaults naming the firm. An opted-out number can't be texted by anyone or any module until it texts START, and the compose box says why.
- Automated texts (reminders, link notices) also need consent under require_consent; staff texts are the only ones Record consent can release.

### 8.7 Quiet hours

quiet_hours_start and quiet_hours_end (default 8:00 PM to 8:00 AM, firm time zone). Automated texts due inside quiet hours wait until they end. A staff text inside quiet hours shows a warning and sends on confirm.

### 8.8 Reminders and notices

All of these are on by default only when the firm turns texting on, and each kind has its own on switch and message text in settings.

- **Event reminders:** for events on a client's matter whose kind is in reminder_event_kinds (default client meeting and court date) and that are client-visible, texted to the matter's primary client party at each offset in event_reminder_offsets (default 1 day and 2 hours before). Default text: "Reminder from {firm_name}: {event_label} on {date} at {time}{location_part}. Reply to this text with any questions." {event_label} is the event's client-facing title, never its internal title or notes. The module reads events with calendar:read and follows calendar.event_created, updated and deleted (CORE-41) to keep its schedule; a moved or deleted event moves or cancels its reminders.
- **Invoice notices and reminders:** a text when an invoice is sent (default off, because the email already goes), and reminders at invoice_reminder_offsets (default 3 days before the due date, on the due date, and 7 days after) while the balance is over zero. Each carries the portal link from CORE-42, the same address the invoice email carries. Default text: "{firm_name}: invoice {number} for {balance} is due {due_date}. You can pay in your client portal: {link}"
- **Payment plan notices:** on payments.plan_offered (the review link) and payments.plan_occurrence_failed (the update link), with the same consent and quiet-hour rules. Each goes to the plan's payer (payer_contact_id from GET /api/v1/payment-plans/{id}, read just before it goes), who must be a party on the matter, at the payer's mobile number; never to the primary client in the payer's place. A review notice goes only while the plan is offered and an update notice only while it is active or past due; otherwise it is recorded cancelled. A payer with no mobile number or no consent is recorded skipped with the reason.
- **A portal link the core refuses is final.** When GET /api/v1/portal/links answers 409 (the firm's web address isn't set, the client portal is off) or 422, the reminder or notice is recorded skipped with the core's reason and isn't retried.
- **Signing links** from lawpay-docuseal through sms.send.v1 (section 11).

Every automated text is logged on its conversation like any other message, so staff see exactly what went out.

### 8.9 Pictures and files

- Inbound pictures and files are fetched through the provider's media operation and filed as core files on the conversation's matter (files:write), where Doc Tender names and files them. On an unmatched conversation they're held in the module's staging until the conversation is linked, then filed; staged media older than unmatched_media_days (default 30) is deleted, and the conversation shows "Picture expired" in its place.
- Outbound attachments come from the matter's files. attach_only_shared_files (default on) allows only files shared with the client. Each attachment goes to the provider as a CORE-44 share link. Files over the provider's size limit are refused with the limit in plain words.

### 8.10 Texts are not secure messages

Texts travel over the phone network and aren't encrypted. The compose box shows the setting secure_warning_text (default "Texts aren't private. Use the client portal for anything confidential.") and the matter's Texts tab links to the portal's secure messaging. The client portal's README line "There are no text messages" is changed to say texting is a separate module and portal messages stay the secure channel.

### 8.11 Records

- Each message is a timeline event on its matter (texting.message_in or texting.message_out, client_visible false) with the first 140 characters, so the matter's history is complete.
- Messages, conversations, consent and schedules live in mod_texting. Message bodies are kept until the matter is deleted under the core's retention rules; the module follows the core's matter delete and Release events like the batch 1 modules.

### 8.12 Data

mod_texting: numbers (provider, provider_number_id, e164, label, shared or user_id), conversations (number_id, outside_e164, contact_id, matter_id, state, assigned_user_id, last_message_at, unread counts), messages (conversation_id, direction, body, provider, provider_message_id unique per provider, status, error, sent_by user or module or reminder, cost, created_at), media (message_id, file_id or staged ref), consent (e164, state, source, recorded_by, at, history), reminder_schedule (kind, record id, offset, due_at, state), snippets, inbox (raw provider deliveries before processing, kept 30 days), monthly_usage.

### 8.13 Permissions, events and settings

Scopes: contacts:read, contacts:write (new contact from triage), matters:read, files:read, files:write, files:share (CORE-44), calendar:read, invoices:read, payments:read (payment plan events and plan links), events:read, events:write, notifications:write, settings:read, contracts:call, contracts:provide. Events written: texting.message_in, texting.message_out. Settings: every value named in this section, with the defaults given. Endpoints for agents cover listing and reading conversations, sending a message, linking a conversation, recording consent, and every admin action; an agent's send follows the same consent, opt-out and quiet-hour rules as a person's.

### 8.14 Acceptance

- **MOD-TXT-01** A message.received from the fixture provider from Avery Sample's number links to 2026-0001 and writes one timeline event; the same event delivered twice writes one message.
- **MOD-TXT-02** A number held by two contacts, or by a contact with two open matters, goes to triage with the candidates listed; linking it sends later messages to that matter.
- **MOD-TXT-03** With require_consent on, a staff text to a number with no consent is held until Record consent; with inbound_counts_as_consent on, a reply to a client who texted first sends at once.
- **MOD-TXT-04** "stop" makes the number opted_out and sends stop_reply once; staff, reminders and sms.send.v1 are all refused until "START".
- **MOD-TXT-05** A court date reminder due at 9:00 PM waits until 8:00 AM; moving the event moves the reminder; deleting it cancels the reminder.
- **MOD-TXT-06** A reminder text uses the client-facing title and never the event's notes or internal title.
- **MOD-TXT-07** An invoice reminder carries the CORE-42 link for that invoice and stops once the balance is zero.
- **MOD-TXT-08** An inbound picture on a linked conversation becomes a core file on the matter; on an unmatched one it's staged and filed when the conversation is linked.
- **MOD-TXT-09** With attach_only_shared_files on, attaching an unshared file is refused.
- **MOD-TXT-10** A walled matter's conversation, its messages, its unread count and its files are invisible to a staff user outside the wall on every screen, widget, search and endpoint, and sms.send.v1 called with that user's context answers not_allowed.
- **MOD-TXT-11** The provider setting picks which provider sends; inbound from both fixture providers lands in one inbox.
- **MOD-TXT-12** The monthly count and cost on the admin page equal the fixture's message.status costs.
- **MOD-TXT-13** No module table, log, page or response holds a provider key or a CORE-44 share link.

## From section 2. Fixed decisions

- **Order.** Core update 3 (section 4) and the three core features ship as one signed core update. The module lanes build beside it against coretest fixtures and finish against the released core. Section 13 has the order.
- **Core or module.** Payment plans, calendar sync and trust reconciliation are core, because each sits on records only the core holds (the LawPay connection, calendar events and the sealed trust ledger) and Patrick called calendar sync a base part of the calendar. Texting, signing and conditional templates are modules under every rule in core PRD sections 9 and 9.9.
- **Repos.** Core work lands in CharitonMedia/togavsu. Module work lands in CharitonMedia/togavsu-documents, togavsu-lawpay-docuseal, togavsu-client-portal and togavsu-phone-zoom. Two new repos are made from the batch 2 module repo layout and CI: CharitonMedia/togavsu-texting and CharitonMedia/togavsu-texting-telnyx. Images publish to ghcr.io/charitonmedia/togavsu-{id}.
- **Versions.** Each upgraded module takes the next minor version after the one on its main branch when its lane starts, because every change here is additive and old callers keep working. texting and texting-telnyx start at 1.0.0. Author Chariton Media. Price free, license "Same as Togavsu".
- **Public kit only.** Every module change is built only from the public kit (pkg/modulekit, cmd/togavsu-module, pkg/modulekit/coretest), the public API and the docs. A gap goes into docs/modules/CONTRIBUTOR-GAPS.md and gets fixed in the core, never worked around inside a module.
- **Self-contained modules.** No module reads core tables. Each keeps its own schema, mod_{id} with hyphens as underscores, links to core records by id, and stores every file as a core file record. Modules reach each other only through core-brokered service contracts (CORE-31), never by calling another module's address.
- **Access comes from the core.** Walls, roles and attorney-only rules are decided in the core's service layer for every page, API call, MCP tool, module call, sync push and text. Nothing in this batch sends a walled matter's details to someone outside the wall, inside Togavsu or out of it.
- **No legal rule is hard-coded.** Where a choice depends on a state's rules or a firm's practice (where installment money goes, whether a reconciliation can be signed with a difference, who signs off, whether consent must be recorded before a first text), it's a firm setting with a stated default, and the attorney or admin chooses. Patrick's words, Dec 7, 2026: "just leave it as an option - every state is different. We give the attorney options and choices."
- **Provider choice is a firm setting.** The texting carrier is picked on the texting module's settings page from the provider modules installed. Calendar accounts and the DocuSeal edition are admin settings.
- **The admin page holds everything a firm might change.** Every tunable in this batch is a setting in the core's settings registry (core features) or a module setting checked by settings.CheckModule (modules), with a label, help text and the default named here. Limits an outside service fixes stay constants.
- **Endpoints for agents.** Every action on every new screen is also an /api/v1 endpoint (core) or an /m/{id}/api/ endpoint (modules) and an MCP tool where the core's MCP covers that area. Core endpoints are added to the OpenAPI spec and docs/api. Modules serve /m/{id}/api/openapi.json and list their endpoints in their help guide.
- **Credentials at runtime only.** LawPay keys, Google service account keys, Microsoft app secrets, DocuSeal tokens, Zoom and Telnyx keys are entered by the firm admin at runtime and held in the core's sealed secret store or as secret settings. None appears in a table other than the secret store, a log, a page, an event or a response. The build creates no service credential and never touches client data.
- **Outside services are faked in every test.** No test, CI job or default setting reaches LawPay, Google, Microsoft, DocuSeal, Zoom, Telnyx or a bank. Each fake is built from the service's published API reference and serves only test hosts.
- **Time.** Every stored time is timestamptz. Provider timestamps pass through as ISO strings. Date-only values stay dates. "Today" is computed in the firm's time zone.
- **Release stays private.** Images and packages stay private and nothing is published until Patrick says so.

## From section 3. Sources and precedence

- **This PRD.** It wins over every other source on what it states.
- **Core PRD** (togavsu-core-prd.md), docs/payments/lawpay.md, docs/modules/CORE-CHANGES.md, MODULE-KIT.md and CONTRIBUTOR-GAPS.md on main.
- **Batch 1 and batch 2 PRDs** (togavsu-initial-modules-prd.md, togavsu-modules-batch2-prd.md) for every shared rule this PRD doesn't restate, and the batch 2 contract rules in togavsu-phone docs/contracts/README.md for every new contract.
- **Unified's working code** on Render-1 at /mnt/claude-workspace/nolan-pms/nolan-pms-unified, for the behavior each feature copies:
  - payments: the Hosted Fields pay page, the api.8am.com charge calls and the LawPay webhook log
  - calendar: src/lib/google-calendar (service account sign-in, the shared firm calendar, the write order and rollback rules, CALENDAR_WRITES_DISABLED)
  - texting: the Zoom webhook receiver (x-zm-signature check, inbox table, 15-second processor, matcher) and the Zoom Phone SMS plan behind the empty zoom_sms_messages table
  - signing: the DocuSeal send (X-Auth-Token, Client then Firm submitters, the link email, the X-Webhook-Token check)
  - trust: the immutable ledger triggers and the rule that a check entry needs its check number
  - templates: the {{token}} vocabulary and the DocForge engine call
- **DocForge** in CharitonMedia/togavsu-mo-estate-planning (engine and templates) as the reference for the template language in section 12. Its legal text is never copied into a public repo or a test.
- **Vendor API references:** 8am (LawPay) at api.8am.com, Google Calendar API v3, Microsoft Graph v1.0 calendar and subscription APIs, DocuSeal's API reference, Zoom Phone API and webhooks, Telnyx Messaging API v2.

Criterion ids: CU3 for core update 3, PLN for payment plans and autopay, CAL for calendar sync, TRC for trust reconciliation, MOD-TXT for texting, MOD-ZSM for Zoom texting, MOD-TEL for Telnyx, MOD-SIG for signing, MOD-TPL for conditional templates, MOD-CPT for the client portal changes. Shared and cross-feature criteria are B3-ALL and B3-INT.

## Texts kept as records (the module's own section)

This section isn't PRD text. It describes what the module does under Patrick's direction of December 9, 2026, given after the PRD was approved: a text on a matter can never be deleted, every text sent or received on a matter is filed in full on the matter with all its transmission coding for proof, staff can delete spam that isn't on a matter, and texts still on no matter 30 days after they arrived are deleted. That direction replaces the second bullet of 8.11 where they differ: message bodies on a matter are never released, not even when the core deletes the matter, so the module doesn't follow the core's matter delete or Release events for them. It adds the tables listed at the end of this section to 8.12.

**Texts on a matter are never deleted.** Once a conversation is linked to a matter (conversations.matter_id is set), nothing in the module removes or changes its texts or their pictures: no page, endpoint, scheduled job, provider event or core event. A matter that is closed, archived or deleted keeps its texts. A later message.status adds a status to a text's history and never removes the text, so a sender who unsends a text on their phone changes nothing here. A linked conversation never moves to another matter and can't be marked not client business. POST /api/release refuses every matter_id, and refuses a file_id that is a record file or a picture on a linked conversation. Every delete in the module checks, inside the same transaction and with the conversation row locked, that the conversation is on no matter, so a link made at the same moment wins and the delete is refused.

**The database refuses it too.** Texting installs Postgres triggers in mod_texting, through its own login, on the first processor pass after it starts (the core's migration check allows only tables, indexes and views, so they can't live in a migration). They refuse, whatever runs the SQL: deleting a conversation on a matter, or changing its matter_id once set to null; deleting a text, picture, status event or carrier record whose conversation is on a matter; deleting any record file; changing a text's body or conversation; once its conversation is on a matter, changing a text's direction, provider, created_at, received_at, sent_by, sent_by_user_id or sent_by_module, or its provider_message_id or sent_at once set (each may only be filled in where it was empty); changing the firm number (number_id) or outside number (outside_e164) of a conversation on a matter; changing a carrier record, a status event's status, time, error or cost, or a record file's frozen content, name, sha256 or core file id, or setting its matter to null; expiring or releasing a picture on a matter, or changing its saved bytes, content type, file name, size or text, other than the one change Texting makes when it files the picture (its staged bytes cleared as it becomes filed with its core file set); and TRUNCATE of these tables while any conversation is on a matter. Spam on no matter is still deleted as below. A conversation, and its record files, may move from one matter to another: a core matter merge moves module rows that point at the merged matter to the surviving matter, and the texts go with it, still on a matter and never deleted. Texting's own screens and endpoints still never move a linked conversation. The functions are written with CREATE OR REPLACE, so an install that already has older guards gets these on its next start. While the guards can't be added, GET /healthz answers 503 (the reason is in the log) and Texting tries again on every pass.

**Spam on no matter.** On a conversation on no matter, staff can delete one text with its pictures, or the whole conversation, from a plain confirmation page (Delete as spam), or with POST /api/conversations/{id}/delete and confirm true. On every pass of the processor, every text still on no matter unlinked_text_days (default 30) after it arrived is deleted with its staged pictures, status history and carrier records, and a conversation left with no texts goes too. unmatched_media_days stays a separate setting for staged pictures alone, so a firm can drop pictures sooner than texts; it too applies only to conversations on no matter, and it locks each conversation's row and checks again that it is on no matter before it expires a picture, so a picture on a conversation assigned at the same moment, or one waiting because Texting's own token can't file on a walled matter, is kept. A delete posted again with the same request_key after the conversation is gone is answered as done (deleted 0) only to the person who sent it with that key; anyone else, another key, and an id that never was a conversation get not found. A delete of one text works the same way: posted again with the same message_id and request_key by the person who sent it, it is answered as done (deleted 0); any other text id, person or key gets not found. These marks go after inbox_keep_days. Consent and opt-out records are never deleted with a text: a STOP outlives any spam delete.

**Assign to matter.** Every conversation on no matter shows an Assign to matter button. Its page offers the contacts that hold the number, a contact search, the picked contact's matters, and a matter search, all read with the viewer's context, so the core's walls decide what is offered and a walled matter can't be picked by someone outside the wall. GET /api/conversations/{id}/matter-choices gives an agent the same choices. Assigning (POST /api/conversations/{id}/assign-matter with matter_id and contact_id, or the older link endpoint; assigning again to the same matter changes nothing, so it needs no request key) reads the matter with the viewer's context, so staff without access to the matter are refused, then links the conversation and files every text and picture on it.

**Every text is filed as a record file.** Each text on a matter becomes one UTF-8 .txt core file on that matter, filed with record true (modulekit.PublishFile with Record set), named "Text from {contact} {date} {time}.txt" or "Text to ...". A received text is filed with origin received and a sent text with origin firm. A record file can't take a new version, be restored, trashed, purged or moved, so the core keeps it as filed. It holds:

- a header: direction, matter, contact, from and to numbers, the firm number's label, the time in the firm's time zone and in UTC, the carrier's time as the provider gave it, the provider module and provider message id, and for a sent text who sent it (a user, a module or a reminder);
- the full body exactly as received or sent, between start and end lines;
- the attachments, each with the core file name and Togavsu file id it was filed as;
- the delivery status history: each status, from the send answer and every message.status, with status_at, error_code, error_text, cost and currency, and which carrier record came with it (or null);
- a Transmission record section with every carrier record (sms.provider.v1 Carrier records) from the send answer, message.received and message.status. Each is shown readably (source, received_at, signature_verified, payload_sha256, the redacted paths, each header, the payload decoded as UTF-8 when it is valid UTF-8, and whether the stored payload's SHA-256 matches payload_sha256), and then copied as the provider passed it on, every value unchanged, as JSON between start and end lines. The payload bytes and payload_sha256 are kept exactly; only the JSON's key order and spacing may differ from the provider's, since Texting holds the delivery as Postgres jsonb.

Texting stores carrier_record values as the provider passed them on and puts them in the record unchanged. The provider has already replaced every share link and carrier media address with [removed] and listed each in redacted before making the record, so a record holds nothing that opens a file. If the send answer's carrier record, or a later message.status's carrier record, still holds a share link Texting sent with the text (in its JSON, any decoded string value or its decoded payload_base64, as written, JSON-escaped or URL-encoded), Texting stores null in its place, logs only that it did, and the record says why the carrier record is null. To check later statuses without keeping the links, Texting keeps only a mark of each link it sent (messages.share_link_marks: its first eight bytes, which are the scheme, its length and its SHA-256). A missing carrier_record is null and the record says so; a missing status_at is the time the event reached Texting. No log line holds a carrier record's bytes. Every carrier record and status event is stored in mod_texting (carrier_records, status_events) and never trimmed while its text exists.

**When a text is filed.**

- A received text is filed as soon as it arrives on a linked conversation and its pictures are fetched and filed, so the record names their core files. A text on no matter is filed when the conversation is assigned.
- A sent text is filed at its final status (delivered, failed or undelivered), or outbound_file_hours (default 24) after the provider took it if no final status has come. A text that never reached the provider (held, cancelled, or refused before sending) isn't filed.
- A record file can't take a new version, so a status or carrier record that comes after the text's file is filed as a new "Text status update ..." record file that names the first file and its Togavsu file id. Each status that arrives after the text's file is filed makes its own update file, even while the core can't take files; those update files then wait in the queue. Statuses that arrive after the text's record was built but before the core took it wait, and go together into one update file once the text's file is filed. Either way the whole delivery history is on the matter. Once a text's own record exists, a later status goes into an update file whatever the text's status now says, without asking again whether the text is due (so a failed settings read can't hold it back). Every processor pass also files, as an update record, any status or carrier record left in no record file on a text whose own file is filed.
- The text's current status (messages.status) never goes from a final status (delivered, failed, undelivered) back to queued or sent when a late status arrives; that status is still kept in the history and filed.
- A message.status can come before Texting has stored the send answer that names its provider_message_id (for example when the answer was lost and a retry recovers it). Texting keeps it in early_statuses and adds it to the text's history, with its carrier record, when the send answer is stored. An early status that never finds its text is dropped after inbox_keep_days.
- A message.status delivery worked twice (its first run stored the status and then failed, so the delivery ran again) adds its status and carrier record once: status events are unique per text and event id.

**Filing never loses a text.** A record's content is built once and frozen with its sha256, so every try files the same bytes. If the core refuses or doesn't answer, the record stays queued with the reason, the conversation shows "Not filed yet" and that reason on the text, and the record is tried again on the next provider event, once a day, and when someone who works on the matter opens the conversation (which also files records the module's own token can't, such as on a walled matter). Each filed text shows "Filed on the matter" with a link to the core file. Every failed try, including one that fails while building the record or filing its pictures, counts on the record with its time. The frequent retry after each provider event takes the ten records waiting longest, skipping records the core refused to Texting's own token (forbidden or not found, as on a walled matter), so they can't hold back other matters; the once-a-day pass still tries every queued record.

**No duplicates.** The core file id is kept on the record (unique), each try sends a stable Idempotency-Key, and before a retry Texting looks for a record file on the matter with the same origin and sha256 that no other record claims, whatever its name now (record files may be renamed), and takes it instead of filing again. It looks only after a try whose answer may have been lost (the core didn't answer or failed on its side; maybe_filed on the record or picture), never after a plain refusal, and it reads the versions of at most 25 candidates per try, those named as the earlier try named them first, then the newest. Only one process files a record at a time (a Postgres advisory lock per record), and only one files a picture at a time (an advisory lock per picture, which re-reads the picture before filing it), so a picture filed by an assign, the processor and people opening the thread at once is filed once.

**Tables added to 8.12.** record_files (each record file of a text: its frozen content, sha256, state, the core file id and the last filing error), status_events (every delivery status), carrier_records (every carrier record, as given), job_runs (when the once-a-day retry last ran), early_statuses (statuses waiting for their send answer), deleted_conversations and deleted_messages (who deleted a conversation or a text with which request_key, so a repeat can be answered).

**Telling the provider a picture is saved (sms.provider.v1 media_filed).** A successful media answer no longer confirms anything to the provider. Texting saves the picture's bytes first (in media.staged, in the same database write that marks the picture's provider_confirm as owed), and only after that write commits does it call the provider's media_filed with the picture's media_ref. The provider keeps its copy, and answers every media call with the file, until then. An ok answer marks the picture done. A failure leaves it owed, and every processor pass tries the owed pictures again, oldest first, skipping a provider that failed earlier in the same pass; it never holds up staging or filing. A picture whose fetch or save failed is never confirmed, so the provider keeps it until its own limit runs out. A provider that doesn't offer media_filed (the core answers not_found for the operation, as for a provider built before it existed) has nothing to wait for, so the picture is marked done; nothing about the picture is logged beyond its id and the error code.

## Not working yet

- **Plan notices need a service read of the plan.** The pinned core answers GET /api/v1/payment-plans/{id} (getPaymentPlan) only for a viewer (delegated_viewer), so Texting's own token can't learn the payer, and the plan events carry only plan_id and matter_id. Until the core marks getPaymentPlan delegated_viewer_or_service_principal (or puts payer_contact_id and status in the events), every plan notice is recorded skipped with that reason and nothing goes to anyone in the payer's place.
- **Walled matters the matcher can't see.** The core's phone lookup (CORE-43) and its matter-parties list leave out a matter walled from Texting without saying so. A contact with one open matter Texting can read and one walled from it is linked to the open matter, so a text about the walled work lands there. The core signal needed is has_hidden_matters (or a hidden matter count) on each lookup-phone contact; with it, the matcher sends such a conversation to triage instead.

- **Invoice reminders need the due date.** Reminders are set from the invoice's due date. The pinned core sends invoices.due_soon and gives the CORE-42 invoice link, but neither GET /api/v1/invoices/{id} nor the invoices.due_soon event carries the due date, so no invoice reminder is scheduled until one of them does.
- **Core idempotency on uploads.** The core's file upload routes don't honour Idempotency-Key yet. Texting sends one on every try and also checks for an earlier copy by origin and sha256 before a retry, so a lost answer doesn't make a second file.
