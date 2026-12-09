# Togavsu Zoom

This module connects to the Togavsu core and, through HTTPS_PROXY, zoom.us, api.zoom.us and *.zoom.us for API calls and downloads; the softphone opens applications.zoom.us in your browser.

A Togavsu marketplace module (`phone-zoom`). Connects Zoom Phone and Zoom Meetings to the phone module through their provider contracts.

The spec is [docs/SPEC.md](docs/SPEC.md). Build rules are in [AGENTS.md](AGENTS.md).

Webhooks are stored before acknowledgement and deduplicated by raw-body digest for verified deliveries. Dismissed deliveries remain auditable and cannot block a later verified copy. The `serve` process runs the inbox worker independently of webhook requests. It claims due rows with `FOR UPDATE SKIP LOCKED`, checkpoints successful event pushes, retries failed pushes, and polls pending voicemail transcripts. Settings are read once per worker pass, including OAuth refreshes. `inbox_retry_seconds` (default 30) and `transcript_retry_seconds` (default 60) are module settings. Ready or absent transcripts are never queued; 404/410 voicemails stop polling. Backfill reads Zoom call history with its live field names (caller_did_number, call_result, start_time, end_time, caller_user_id/callee_user_id), asks Zoom with plain dates in windows of at most 30 days, keeps only calls inside the exact range, and queues every page through the same inbox worker. Audio references are opaque; download locations remain in the module's private table.

The public core kit is pinned to core main `295a6145f766`. Administrators save Zoom credentials and retry intervals in the setup form or its JSON endpoint. Saves use the core’s own-settings API with `module_settings:write` and an admin viewer context. Secrets stay masked; blank secret fields preserve saved values. Downloads read the core’s current contract byte limit using the module service principal and account for the base64 JSON envelope.

Zoom CRC/HMAC checks use the public kit helpers with Zoom’s own timestamp format and five-minute replay window. Validation requests must pass the same signature and timestamp checks before receiving a CRC response. Challenges accept only ASCII letters, digits, hyphens and underscores, preventing CRC responses from signing event inputs. Invalid validation signatures are stored dismissed and refused. Core events verify the authenticated `t=,v1=` signature and matching timestamp header. Contract calls verify both the v1 and the sender-bound v2 signatures with `modulekit.VerifyWebhookSender`, require `X-Togavsu-Sender` to equal `X-Togavsu-Contract-Consumer`, refuse the sender `core`, and require the contract and operation headers to match the path; any failure is 401 with no effect. Stored contract answers are keyed to the verified sender and `request_id`. Contract events include the binding event envelope inside the core’s targeted transport, addressed to the phone consumer with stable ids for retries.

Fixed protocol numbers follow the pinned Matter Clock example: package variables derived from `zero = int(0)` and `one = zero + 1`, with durations derived from nanoseconds. Firm tunables remain module settings. `kit_test.go` is restored byte for byte to reviewed head `2749348`, including `TestCheckSource`'s original `t.Fatal(err)`.

Meeting uuids are double-encoded with encodeURIComponent, AI Companion summaries read overview, labeled sections, then next steps, and a transcript Zoom doesn't have is a not-available result rather than an error. A 429 waits for Zoom's Retry-After. The setup tab names the public webhook path `/hooks/phone-zoom/zoom`, the nine events to subscribe and the read scopes those subscriptions need.

Remaining gaps are documented in [CONTRIBUTOR-GAPS.md](CONTRIBUTOR-GAPS.md) and [package/pending.yaml](package/pending.yaml):

- CORE-31: Smart Embed init configuration, contact matching and AI summaries need the proposed provider-contract additions and phone consumer bridge integration. The descriptor pins the origin and uses only the binding contract’s message enum. Server-side `place_call` returns unsupported; dialing uses Smart Embed.

License: Same as Togavsu; see LICENSE.
