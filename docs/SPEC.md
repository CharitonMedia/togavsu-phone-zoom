# Zoom module specification

Module id `phone-zoom`, repository CharitonMedia/togavsu-phone-zoom. This is this module's part of the Togavsu modules PRD, batch 2, approved by Patrick on 2026-11-16, copied unchanged. The full PRD is on this repository's `reference` branch. Where this file and any other source differ, this file wins.

## 10. Zoom (phone-zoom)

### 10.1 Purpose

Connects Zoom Phone and Zoom Meetings to the phone module.

### 10.2 Behavior

- **Sign-in:** a Server-to-Server OAuth app the firm admin creates, with account id, client id and secret entered at runtime. The setup tab lists the read scopes the module needs, the least-privilege set from Unified's scope plan, and nothing more.
- **Webhooks** through the core's inbound webhook item from batch 1: the CRC check, the HMAC over the raw body, a five-minute replay window, stored first and acknowledged at once, then processed. A forged event is stored as dismissed.
- **Phone events:** phone.callee_call_log_completed, phone.caller_call_log_completed, phone.voicemail_received, phone.recording_completed, each turned into a contract event.
- **Meeting events:** meeting.started, meeting.ended, meeting.participant_joined, meeting.participant_left, recording.completed.
- **Fetches:** call history (not the retired call logs endpoint), recordings, voicemails and their transcripts, recording transcripts, meeting summaries (with the double-encoded meeting uuid).
- **Softphone:** Zoom Phone Smart Embed. The descriptor gives the embed address, the one allowed origin, and the message map: ready, init config, ringing, connected, ended, call log completed, contact match (answered from the phone module's matching), AI call summary, make call. The parser accepts the known variants of each field name.
- **Place call** goes through Smart Embed's make call, because Zoom has no server-side callout.
- **Create meeting link** makes a Zoom meeting for the booking and returns its join address and id.
- **Backfill** for a date range, through the same path, marked backfill.

### 10.3 Acceptance

MOD-ZOM-01 The CRC check answers correctly; a bad signature or a stale timestamp is stored dismissed and makes no call.

MOD-ZOM-02 Each fake phone and meeting event becomes the right contract event in the phone module.

MOD-ZOM-03 A voicemail with transcription status pending is fetched again later; status none records no transcript.

MOD-ZOM-04 A recording transcript refused by Zoom records transcript pending and leaves the fallback to Doc Tender.

MOD-ZOM-05 The softphone descriptor pins the origin; a message from any other origin is ignored.

MOD-ZOM-06 Create meeting link returns a join address the phone module writes on the calendar event.

MOD-ZOM-07 No test reaches zoom.us; the fake answers every call.


---

The section below is the module this provider feeds, for its contract. It is built in CharitonMedia/togavsu-phone; this repository implements only section 10.

## 9. Phone and meetings (phone)

### 9.1 Purpose

The provider-neutral home for calls and meetings: the call log, triage, click-to-call, the softphone panel, voicemail and recordings filed to matters, and meeting capture. It talks to no phone company. A provider module (Zoom, Google, or another author's) feeds it through the phone.provider.v1 and meetings.provider.v1 contracts. A firm installs only the providers it uses.

### 9.2 Kept from Unified

Unified already split this in October: a comms event contract with opaque provider ids, pass-through ISO times, and artifacts as fetchers so the core never sees a provider token or URL. The module ports that contract as phone.provider.v1 and meetings.provider.v1:

- **Events:** call.completed, voicemail.ready, recording.ready, meeting.started, meeting.ended, meeting.participant, meeting.recording.ready.
- **Fetch operations:** artifact (bytes and type), transcript (available, text, type, reason), summary (text or none).
- **Outcome per event:** processed, unmatched, pending_disposition or failed.
- **Provider operations:** softphone descriptor (embed address, allowed origin, message map), place call (when the provider supports it), create meeting link, and staff mapping list.

And from Unified's Zoom work:

- **Call log fields:** provider call id (upsert key), staff user, external number in E.164, contact and matter when matched, direction, result (connected, missed, voicemail, declined, busy, failed, no answer, other), start, end, duration, recording, transcript and voicemail file ids, voicemail transcript, AI summary note, placed from Togavsu, and triage state (auto, pending, manual, dismissed, orphan).
- **Matching:** the contact only when exactly one contact holds the number; the matter only when that contact has exactly one open or on-hold matter. Anything else leaves it for triage.
- **Number classes:** spam, solicitation, vendor, referral source, opposing counsel general, court clerk, expert, client matter, personal, other; auto-dismiss applies to future calls.
- **Triage** for inbound calls that didn't connect: assign or re-link matter, mark handled, dismiss, classify number. Assigning files the recording and transcript to the matter.
- **Click-to-call** from matter people, the overview card and contact phone rows, through the softphone, paired to the finished call by number and staff within a setting's window (6 hours).
- **Filing:** recordings, transcripts and voicemails become core files on the matched matter, idempotent, and the call record survives any download failure. A file needs a matched matter; unmatched artifacts wait in triage.
- **Backfill** through the provider marks backfilled calls auto, so triage isn't flooded.
- **Transcripts** the provider can't give fall back to Doc Tender, which transcribes filed audio.

### 9.3 Screens

- **Home widget Calls to triage.**
- **Calls page:** work queue (calls and meetings to place, handle or clear, pending transcripts) and health (provider link, last event, counts).
- **Softphone panel:** a sidebar panel that loads the linked provider's embed through the frame bridge.
- **Click-to-call buttons** as matter items and contact phone rows.
- **Matter tab Calls and meetings.**
- **Admin:** staff mapping, number classes, who sees the Calls page (staff and attorney, or attorney only).

### 9.4 Behavior

- **Events arrive by contract** from the linked provider, each handled once by event id.
- **Click-to-call** writes an outbound intent and asks the softphone to dial. A contact page with no single open matter offers a matter picker instead of guessing.
- **Meeting links.** When intake or a staff user books a video meeting, the module asks the linked meetings provider for a link and writes it on the core calendar event.
- **Meetings** match by the calendar event that holds the meeting id first, then participant emails, then the host, each needing one contact and one open matter.
- **AI summaries** come only from the provider. The module makes none of its own.
- **Phone intake link.** With intake installed, a triaged call offers Start intake from this call, prefilling the number.
- **No provider linked:** every page says "No phone provider is linked. Install a provider module such as Zoom or Google Voice and Meet."

### 9.5 Data

Schema mod_phone: calls, call_artifacts, outbound_intents, number_classes, meetings, meeting_participants, staff_mappings (extension of user), received_events. Every time column is timestamptz; end before start is refused at write. Published view call_log (call, matter, contact, direction, result, start) under views:phone.call_log:read.

### 9.6 Permissions, events and settings

- **Required scopes:** contacts:read, matters:read, files:write, notes:write, calendar:read, calendar:write, events:read, events:write, contracts:call, settings:read.
- **Optional:** doc_tender:read (transcript fallback status).
- **Consumes:** phone.provider.v1, meetings.provider.v1.
- **Events:** writes call_associated, call_reassociated (once per change), call_dismissed, meeting_associated.
- **Settings:** intent window hours (6), Calls page access, auto-dismiss default.

### 9.7 Acceptance

MOD-PHN-01 With no provider linked, the module installs and every page names what to install.

MOD-PHN-02 A fake provider's call.completed for a number one contact holds, with one open matter, logs the call matched to both.

MOD-PHN-03 A number two contacts hold logs the call unmatched and puts it in triage.

MOD-PHN-04 Assigning a matter files the recording and transcript to it, idempotently.

MOD-PHN-05 A download failure leaves the call record whole and shows the artifact as pending.

MOD-PHN-06 Click-to-call from a contact with two open matters shows a picker; the finished call pairs to its intent.

MOD-PHN-07 An auto-dismiss class dismisses the next call from that number and leaves earlier ones alone.

MOD-PHN-08 A backfill of 1,000 calls marks them auto and adds none to triage.

MOD-PHN-09 Times show the same on every screen in the firm's zone across a daylight saving change.

MOD-PHN-10 A video booking from intake gets a meeting link from the fake meetings provider on the calendar event.

MOD-PHN-11 A re-association writes one event, not two.

MOD-PHN-12 Every screen action has an agent endpoint.


---

The shared rules below apply to every batch 2 module.

## 2. Fixed decisions

- **Order.** Batch 1's module API update (CORE-01 to CORE-29) lands first. Then module API update 2 (CORE-30 onward) and the opening invoice import ship as one signed core update. The marketplace listing work builds beside it. Then the nine modules build in parallel. Section 18 has the order.
- **Marketplace modules, not core.** Each module is its own signed package and container image under every rule in core PRD sections 9 and 9.9. The core installs and runs with none of them.
- **One repo per module.** Each module lives in its own repo, CharitonMedia/togavsu-{id}: togavsu-intake, togavsu-discovery, togavsu-phone, togavsu-phone-zoom, togavsu-phone-google, togavsu-workflows, togavsu-google-notebooklm, togavsu-matter-wiki and togavsu-mo-estate-planning. Images publish to ghcr.io/charitonmedia/togavsu-{id}. Each repo copies the layout and CI of the batch 1 module repos.
- **Public kit only.** Every module is built only from the public kit (pkg/modulekit, cmd/togavsu-module, pkg/modulekit/coretest), the public API and the docs, the same way an outside author would build one. This batch tests the module system for future contributors as much as it ships features. A gap a module hits goes into docs/modules/CONTRIBUTOR-GAPS.md and gets fixed in the core, never worked around inside the module.
- **Author and version.** Author Chariton Media for all nine. Each starts at 1.0.0.
- **Price and license.** Eight modules are free under "Same as Togavsu", the core's source-available license. mo-estate-planning is $150 a month per firm under a Chariton Media commercial license, and its repo is private. Chariton Media sells, bills and licenses it outside Togavsu (section 15.5). The listing shows the price as the provider's information, and the author can change it (section 17), because Patrick said the fee is subject to change.
- **Self-contained.** No module reads core tables. Each has its own schema, mod_{id} with hyphens as underscores, links to core records by id with ON DELETE RESTRICT, and copies no core record. Every file is a core file record. Modules reach each other only through core-brokered service contracts (CORE-31), never by calling another module's address.
- **Access comes from the core.** Walls, roles and attorney-only rules are decided in the core's service layer for every module call. A service call runs as the module's service principal, which sits outside every wall: a walled matter's records are left out of its lists and not_found on its gets.
- **No restarts.** Installing, configuring, updating, disabling and removing a module never restarts the core.
- **Endpoints for agents.** Every action on a module screen is also a JSON endpoint under /m/{id}/api/, authenticated by a context token from POST /api/v1/modules/{id}/context-tokens. Each module serves /m/{id}/api/openapi.json and lists its endpoints in its help guide.
- **Every tunable is a setting.** Any value a firm might change is a module setting, checked by settings.CheckModule. Limits an outside service fixes stay constants.
- **Credentials at runtime only.** Zoom, Google, NotebookLM connector and AI keys are entered by the firm admin, or for the marketplace by its operator, at runtime. Secrets sit in the core's sealed secret store or as secret settings, never in a module table, log or response. The build creates no service credential and never uses client data.
- **Outside services are faked in every test.** No test, CI job or default setting reaches Zoom, Google, NotebookLM, a payment service or an AI provider.
- **AI goes through the core.** Every model call is a createAiCall with a task the manifest declares in ai_tasks. The module never holds a provider key, and the core's router, wall check and call log apply.
- **Time.** Every stored time is timestamptz. Provider timestamps pass through as ISO strings. Date-only values stay dates. "Today" is computed in the firm's time zone. Unified's naive-timestamp bug is the reason.
- **Release stays private.** Images and packages stay private, and no listing goes public, until Patrick says so. The build tests against a local marketplace.

## 5. Shared module rules

Every rule in batch 1 PRD section 5 holds: manifest, data, access, events, help and agent endpoints. These change or add:

- **Code.** Go standard library and the kit's dependencies, server-rendered HTMX pages, a Dockerfile on a distroless runtime, and serve and package subcommands. mo-estate-planning is the one exception, in section 16.
- **Repos.** Each lane writes only its own repo. A lane that needs a core change files it in CONTRIBUTOR-GAPS.md through the module-core lane; it never edits the core repo.
- **CI.** Each repo runs gofmt, go vet, go test -race against a Postgres 17 service, togavsu-module check -installable -strict package, and a docker build, as the batch 1 repos do. Each also gets a release workflow (section 17.5).
- **Contracts.** A consumer works when no provider is linked and says so on screen, in plain words naming what to install.
- **Client screens.** A module's client pages come through client-portal's client page slots (batch 1). A module with client screens works without client-portal installed, and shows staff "Client portal not installed" where a share would go.
- **Synthetic data.** Every acceptance test uses batch 1's fixture firm: Example Law LLC, attorney Jordan Testwell (bar MO 00001), matter 2026-0001 Sample v. Placeholder, client Avery Sample, opposing party Riley Placeholder, county Testcounty. Discovery fixtures come from the fictitious set in Unified's docs/model-comparison/fixtures. No real client document is ever a fixture.

### 18.3 Tests

Every module has unit tests and one Postgres acceptance suite built on pkg/modulekit/coretest, which builds and signs the package with a generated test key, installs it on the composed core, approves its scopes, and drives every MOD criterion with users of every role, a walled matter, and context and agent tokens. Failure paths are part of each criterion. Outside services are fakes and local test servers only, and test helpers refuse any other host.

### 18.4 Review gate

Every PR gets the Codex checkpoint at its exact base and head SHAs; a missing, failed or stale review blocks the merge. Review-bot comments are fixed by the lane, not passed to Patrick. Fix passes: limit passes to fix the same issue to 3, then raise it with Patrick. When automation stops for any reason, the build controller emails Patrick at the stall-alert address naming the issue, the attempts and what's blocking, and work that doesn't depend on it keeps going.

---

The section below is this module's part of the Togavsu features PRD, batch 3 (togavsu-features-batch3-prd.md), copied word for word. Its contract is docs/contracts/sms.provider.v1.md.

## 9. Zoom texting (phone-zoom upgrade)

### 9.1 What changes

phone-zoom adds `provides: sms.provider.v1` and serves its operations and events, using the same Zoom server-to-server app the firm already configured for calls. Nothing about calls or meetings changes.

### 9.2 Behavior

- **Numbers:** the numbers operation lists the firm's Zoom Phone numbers that are SMS-enabled, with the Zoom user each is assigned to (mapped to a Togavsu user through the existing staff mapping) or shared for a call queue or shared line.
- **Send:** through Zoom Phone's SMS send API as the number's assigned user or shared line, with any media fetched from the share link and uploaded the way Zoom's API takes attachments.
- **Inbound and status:** Zoom's SMS webhook events (received and sent) arrive at the module's existing Zoom webhook endpoint, pass the same x-zm-signature check, land in the same inbox table, and the 15-second processor turns them into message.received and message.status events. This is Unified's receiver, unchanged, with SMS event types added.
- **Media:** the media operation fetches a Zoom attachment by its id with the app's token and returns the bytes.
- **Registration:** Zoom requires business texting registration (10DLC) in the firm's Zoom admin. When Zoom refuses a send for that reason, the status event carries Zoom's error, and texting shows "Zoom hasn't approved texting for this number yet" with no retry.
- **Scopes:** the Zoom setup checklist on the module's settings page lists the SMS scopes beside the call scopes, so the admin can confirm the Zoom app has them.

### 9.3 Acceptance

- **MOD-ZSM-01** Against the Zoom fake, numbers returns only SMS-enabled numbers with their mapped users.
- **MOD-ZSM-02** A signed inbound SMS webhook becomes one message.received event; a bad signature is refused and stored nowhere; the same webhook twice makes one event.
- **MOD-ZSM-03** send with a picture fetches the share link once and sends one message in the fake, and a status webhook becomes message.status delivered.
- **MOD-ZSM-04** A registration refusal from the fake becomes message.status failed with Zoom's error and no second send.
- **MOD-ZSM-05** Every existing phone-zoom criterion still passes.
