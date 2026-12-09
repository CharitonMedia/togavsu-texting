# sms.provider.v1

Send and receive text messages through a carrier. Provided by phone-zoom (Zoom Phone SMS) and texting-telnyx
(Telnyx); consumed by texting. Many providers per firm: texting sends through the one its provider setting picks
and takes inbound messages from every linked provider.

## Setup

Each provider declares `provides: sms.provider.v1` with `many: true` and the numbers, send and media operations,
and requests `contracts:provide`. Texting declares `consumes: sms.provider.v1` and requests `contracts:call`.
The admin approves both and links texting to each provider. Calls follow the broker rules in
[the README](README.md). Texting lists its linked providers with
`GET /api/v1/modules/contracts/sms.provider.v1/providers` and names the one its provider setting picks in
`X-Togavsu-Contract-Provider` on every call.

## Operations the provider serves

- **numbers** `{}` returns `{ "numbers": [ { "provider_number_id": "...", "e164": "+1...", "label": "...",
  "provider_user_id": string|null } ] }`: the firm numbers the provider can text from. `provider_user_id` is the
  provider's user the number is assigned to, or null for a shared number.
- **send** `{ "provider_number_id": "...", "to_e164": "+1...", "body": "...", "media": [ "<CORE-44 file share
  link>" ] }` returns `{ "provider_message_id": "...", "status": "queued" | "sent" | "delivered" | "failed" |
  "undelivered" }`. `media` may be empty. The provider fetches each link once and never stores, logs or returns
  it. Errors add `too_large` (a media file is over the provider's size limit; the message names the limit). A
  carrier refusal after the provider accepts the message, such as a 10DLC registration refusal, comes back as a
  message.status event with status `failed`, not as an error, and the provider doesn't send it again.
- **media** `{ "media_ref": "..." }` returns `{ "content_type": "...", "bytes_base64": "..." }`. Errors add
  `too_large` (the file is over the core's modules.contract_call_max_bytes setting) and `expired` (the provider
  no longer holds the file).

## Events (provider to consumer)

- **message.received:** `{ "provider": "<provider module id>", "provider_message_id", "provider_number_id",
  "from_e164", "to_e164", "body", "media_refs": [ string ], "received_at" }`. `media_refs` are opaque values for
  the media operation and may be empty.
- **message.status:** `{ "provider_message_id", "status": "queued" | "sent" | "delivered" | "failed" |
  "undelivered", "error_code": string|null, "error_text": string|null, "cost": string|null,
  "currency": string|null }`. `cost` is a decimal string as the provider reports it and `currency` is its ISO
  4217 code; both are null when the provider doesn't report a cost.

Every linked texting consumer receives these events. Texting takes the provider from the delivery's verified
`X-Togavsu-Sender`. The `provider` field in message.received is a copy for display; when it differs from the
verified sender, texting drops the event.

## Exception to the shared rules

Each entry in send's `media` is a CORE-44 file share link, a signed URL. It is the only one this contract
carries. Neither side stores, logs or shows it, and no response or event repeats it.
