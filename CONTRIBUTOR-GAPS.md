# Contributor gaps at core 2ffe2d3

| Gap | CORE item | Status and module behavior | Evidence |
| --- | --- | --- | --- |
| Smart Embed messages exceed phone.provider.v1's message enum | CORE-31 | Pending consumer integration for init config, contact matching and AI summaries; descriptor omits false call lifecycle mappings. Contract changes are proposed in the PR body, never applied to binding files. | Binding contract allows only ready/call_started/call_ended/dial. The frame bridge belongs to the phone consumer repository. |

Closed:

- CORE-36: `kit_test.go` is restored byte for byte to reviewed head `2749348`, including `TestCheckSource`'s original `t.Fatal(err)`. Fixed protocol values use the pinned Matter Clock example’s package-level arithmetic variables and retain their numeric values, including replay/skew windows, page sizes, retries, retention, body limits and Zoom status codes. Durations derive from nanoseconds. Firm tunables remain module settings. The unused `webhookReplaySeconds` and `webhookSkewSeconds` variables are removed.

- CORE-31 / CORE-36: artifact and meeting transcript downloads read `modules.contract_call_max_bytes` through the public API using the real provider service principal. Acceptance uses no limit-reader fake; changing the core setting changes download behavior, with byte-identical 3 MiB audio and `too_large` on overflow.
- CORE-07 / CORE-36: CRC and Zoom HMAC checks use `modulekit.ProviderCRC` and `modulekit.VerifyProviderHMAC`. Validation requests require a verified signature and a timestamp inside the five-minute replay window before any CRC response; challenges accept only `[A-Za-z0-9_-]`. Invalid signatures are stored dismissed and receive 401. Regression coverage rejects signing-oracle challenges and CRC replies replayed as event signatures. Provider-specific timestamp parsing and the replay guard remain in the module. Core events and contract calls use `VerifyWebhookHeaders` and the authenticated 2d timestamps.
- CORE-20 / CORE-36: the setup form saves through `PUT /api/v1/modules/phone-zoom/own-settings` with `module_settings:write` and an admin context. Acceptance exercises the real core, credential refresh, secret masking, successful JSON/form saves, failed saves, and refusal of background, non-admin and cross-module writes.

Core 2d's targeted event transport now carries the complete binding contract envelope in its payload. Stable event ids survive retries; the destination is the contract's phone consumer, and the acceptance phone fixture verifies the timestamped transport signature and matching envelope fields.
