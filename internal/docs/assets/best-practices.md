# PushWard Integration Best Practices

Rules for writing PushWard integrations that hold up in production. This is the
short list of things that actually bite bridges, not a feature tour. Pair it with
the live reference: call `get_pushward_docs(kind="index")` first to see what
exists, then `kind="full"` (with `section`) for guides, or `kind="api_openapi"` /
`kind="relay_openapi"` for exact request/response schemas.

The H2 headings below are the `topic` values accepted by
`get_pushward_best_practices`. Request one to get just that section.

## integration

General rules for any code that talks to the PushWard REST API
(`https://api.pushward.app`).

- **Authentication.** Send `Authorization: Bearer <key>`. User integration keys
  are prefixed `hlk_`. Never hard-code a key; read it from config/env (the
  bridges use the `PUSHWARD_*` env prefix, where env always overrides file
  config).
- **Shell scripts and CI.** Before writing a bridge for a cron job, a script or a
  workflow, check whether the `pushward` CLI
  (github.com/mac-lucky/pushward-cli) or the GitHub Action
  (`mac-lucky/pushward-action`) already covers it: both wrap every API
  operation, with retries, the two-phase end and waiting for answers built in.
- **Idempotency via slugs.** An activity is identified by a unique `slug`.
  `POST /activities` creates it; `PATCH /activities/{slug}` updates it. Make the
  slug deterministic from the source event (e.g. `grafana-<fingerprint>`,
  `sonarr-<series>-<episode>`) so retries and re-deliveries converge on the same
  activity instead of creating duplicates.
- **Respect rate limits and 429s.** The API returns RFC 9457 problem responses;
  on `429` it includes `retry_after_ms`. Back off and retry with jitter rather
  than hammering. The relay enforces both per-IP and per-key limits, so bound
  your retries (the reference bridges retry about 5 times with exponential
  backoff).
- **Metadata caps.** Activity/notification metadata is capped at **20 key/value
  pairs**, each value **512 characters max**. Truncate or summarize before
  sending; oversized payloads are rejected.
- **Lifecycle & cleanup.** Set a sensible `priority` (higher wins when the device
  hits Apple's concurrent-activity ceiling). Let the server clean up ended
  activities via `ended_ttl` (the bridges expose this as `cleanup_delay`) and
  stale ongoing ones via `stale_timeout`. Don't rely on your process staying
  alive to delete them.
- **Send only what changed.** `PATCH` is a merge-patch, so include the fields you
  are updating plus the `content.template`. Avoid resending unchanged large
  blobs on every tick.
- **Let the server hold future notifications.** For a notification that should
  arrive later, `POST /notifications/scheduled` with `send_at` (up to 365 days
  ahead) instead of keeping a timer in your process. For one that repeats, add
  `recurrence: {cron, timezone}` (5-field cron such as `0 8 * * 1-5`, an IANA
  zone, optionally `until` or `count`); `send_at` then only says where the
  schedule starts. A repeating schedule is one id that re-arms after each send,
  so cancel it to stop the series. Sends closer than 15 minutes apart are
  refused. Up to 25 can be pending per account; a send counts against the
  notification quota when it goes out, and one that finds the quota used up is
  marked `failed` with `quota_exceeded` (a repeating one just skips that send).
  Keep the returned `id` if you may need to cancel it
  (`DELETE /notifications/scheduled/{id}`): it then reads `canceled` for 24
  hours, and the owner sees it as canceled in the app. When you replace a
  schedule with a new one, cancel the old one with `?purge=true` so it leaves
  no canceled record. A key only sees and cancels what it scheduled itself,
  and revoking the key deletes its pending ones. A key the user granted
  `schedules: read` in the app also lists and reads every other schedule of
  the account (without the other keys' `actions` and `callback_url`), for a
  dashboard of upcoming sends; it still cancels only its own.
- **Ask with a notification when a Live Activity is too much.** Leave `url` off
  a silent action and the server records the tap itself; add `text_input` to
  get a typed reply too. The create response says `answerable: true`. Read the
  answer with `wait_for_answer` (`notification_id`) or
  `GET /notifications/answers/{id}?wait=20`, which holds the request until the
  tap lands. The first answer wins. Foreground actions without a `url` still
  just open the app.
- **Say what each option does.** Give an action a one-line `description` (at
  most 256 characters): the PushWard app and the Mac show it under the title,
  the Lock Screen and notification-shade buttons do not. When a push would go
  over its size limit the descriptions are the first thing left out of it, but
  the notification list always returns them and the app fetches them from
  there. Keep the title clear on its own.
- **Many questions: follow the answer stream.** One reader on
  `GET /notifications/answers` (`list_notification_answers`) beats a wait per
  notification. The reader keeps one cursor. With none yet, it takes the
  cursor of a first call without `after`, or the `answer_cursor` of its first
  answerable `POST /notifications` (every answer to that send comes after it),
  and keeps it; the `answer_cursor` of later sends adds nothing. Cursors are
  opaque and never compared. Then loop on `?after=<cursor>&wait=20`. Items come
  oldest first with the `collapse_id` and `thread_id` the notification was sent
  with, which is how you route them. Store the cursor after each page so a
  restart resumes without gaps or replays; a full page means call again at
  once. Two waits per key at a time (`429 answer_wait.limit_exceeded` past
  that), and answers are kept 30 days.
- **Several questions in a row: one notification per step.** Send each
  question as its own answerable notification with `step`, `step_count` and a
  `step_group` you pick for the form (1-64 characters, new for each form, the
  same on all of its questions). All three or none, with
  `1 <= step <= step_count <= 20`; a partial set or a `step` past `step_count`
  is a `400 notification.invalid`. Send question N+1 only after reading the
  answer to N (`wait_for_answer`, or the answer stream above), so it can follow
  from that answer: the server records each answer on its own and ties nothing
  together. Make the last step (counted in `step_count`) a review whose body
  lists the answers, with url-less Submit and Cancel actions, and act only on
  Submit. The PushWard app (1.35.0 or later on iOS and Mac, 1.9.0 or later on
  Android) moves from one step to the next on the same screen; older apps show
  each question as its own notification. `step_group` and the descriptions
  stay readable beside `encrypted`.
- **Take back what is no longer true.** Send state alerts with a
  `collapse_id` and, once the state clears, `POST /notifications/retract` with
  `{"collapse_id": "..."}` (`retract_notifications`): the devices remove those
  notifications and acknowledged ones stop repeating (`cancel_reason:
  retracted`). Best effort, since a force-quit app keeps it on screen until it
  runs again, and Apple devices need PushWard 1.20 or later. The response's
  `devices` is how many devices it was sent to, not how many notifications
  were removed: every Android device counts, older app versions too, which
  only sync their inbox. 10 a minute with a burst of 5, per account or organization
  across all its keys, so retract on the change, not on every check.
- **Snooze.** `"snooze": [15, 60]` adds one snooze action per duration in
  minutes (1 to 3, up to 1440 each). The device brings the notification back
  itself; the server records nothing, and a snooze is not an answer. Not with
  `acknowledge`, and actions plus snooze count at most 10.
- **Alerts that must not be missed: `acknowledge`.** Add
  `"acknowledge": {"repeat_seconds": 300, "expire_seconds": 7200}` to
  `POST /notifications` (each field optional: 30-3600 s between repeats,
  default 60; 60-10800 s until it gives up, default 3600) and the push repeats
  under the same collapse id until someone taps an action without a `url`. If
  the request has none, the server adds an Acknowledge button (`pw_ack`,
  labeled by `action_title`). Not with `push: false` or `level: passive`.
  Repeats are free of quota, capped at 50. The response carries a `receipt`;
  follow it with `GET /notifications/receipts/{id}?wait=20` (the
  `wait_for_ack` tool) and stop it with
  `POST /notifications/receipts/{id}/cancel` once the condition clears on its
  own. `tags` (up to 10) let you stop a group in one call:
  `POST /notifications/receipts/cancel` with `{"tag": "..."}`. An integration
  key reaches only the receipts of what it sent; an app token, the whole
  account. An account can have 25 repeating at once, an organization's sends
  counting against the organization (`409 notification_receipt.limit_exceeded`
  beyond that), and a new acknowledged send from the same key with the same
  `collapse_id` replaces the older one's repeats, so a flapping check does not
  pile up alerts.
- **Acknowledgement callbacks.** With an `hlk_` key, `callback_url` (https,
  public host) gets one signed POST when the alert is acknowledged or expires:
  `{"type": "notification.acknowledged" | "notification.expired", "timestamp",
  "data": <receipt>}` with Standard Webhooks headers `webhook-id`,
  `webhook-timestamp` and `webhook-signature: v1,<base64>`. The signing secret
  comes from the sending key, so there is nothing new to store: secret =
  HMAC-SHA256(key = SHA-256(the full hlk_ key), message
  `pushward/callback/v1`), which Standard Webhooks libraries take as
  `whsec_` + base64(secret) (`pushward receipt secret` prints it). Sign
  `id.timestamp.body` with it, compare in constant time, and refuse timestamps
  more than 5 minutes off. Delivery is at least once and retried for about an
  hour; a 410 stops it. Rolling the key re-keys the signature.
- **End-to-end encryption.** When the user has an encryption key (Settings >
  End-to-End Encryption in the app, 1.17.0 or later), seal `title`, `subtitle`, `body` and `url` into one
  `encrypted` field and leave those four empty: the server stores and pushes a
  placeholder, and only the user's devices holding the key can read the text.
  Format `pw1.<key id>.<base64url>`: AES-256-GCM under a key derived with
  HKDF-SHA256, at most 3072 characters (about 2,200 bytes of text). Level,
  sound, thread and collapse ids, source, media, metadata, actions and target
  stay readable to the server and to Apple, so keep secrets out of them.
  Organization keys seal with the organization's own key, which an admin
  creates (the console never does) and members add in PushWard 1.18 or later
  under Organization Keys; give each group that must not read the others its
  own key. A `422 notification.encryption_unavailable` there means PushWard
  has not enabled encryption for organizations. Spec and test vectors:
  pushward.app/docs/notifications/encryption. A stdio or single-user MCP
  server with `PUSHWARD_E2E_KEY` set, and the CLI with a saved key, seal for
  you; never put the key itself in a request.

## live-activity

Writing Live Activity content that renders well on the Dynamic Island and Lock
Screen.

- **Pick the right template.** Thirteen templates, each with a distinct layout:
  `generic` (progress for builds/downloads/deploys), `timer` (also accepted as
  `countdown`: counts down to a deadline with automatic warning/completion
  pushes, or up from a start time, and pauses either way), `steps` (an ordered
  pipeline of stages, such as lint, test, deploy; `step_rows` counts the parallel
  jobs inside a stage; every app build draws it), `alert` (severity-based
  monitoring with deep links), `gauge`
  (numeric value within min/max, progress auto-computed server-side, with up
  to 4 `thresholds`: a single one in range is drawn as the target), `timeline`
  (real-time sparkline; each push appends a data point and the server keeps the
  history), `board` (a grid of 1-4 labeled status tiles such as room sensors or
  service health, `tiles` replaced wholesale per update), `log` (a scrolling feed
  of 1-20 newest-first `lines`, replaced wholesale per update; the server also
  keeps a rolling backlog readable via `GET /activities/{slug}?include=log_backlog`),
  `media` (a remote player card: cover art, `media_title` over `subtitle`, a
  scrubber that ticks on device while playing, and transport buttons that fire
  your webhooks), `approval` (a question card with 2-4 answer buttons; the
  server can record the tapped option itself and end the card), `checklist`
  (a short list of 1-8 items a person ticks off from the card, such as a
  packing or pre-flight list; not for a decision, which is what `approval` is
  for), `code` (one code to type in or show, such as a locker pickup or a
  sign-in code, optionally with a QR code and an expiry), `queue` (1-8 named
  jobs or downloads side by side, each with its own status and progress, so a
  failed one stays visible; needs iOS 1.34.0 or Android 1.8.0, and older builds
  show only "N of M", so stay on `steps` for CI when old builds matter). Always
  set `content.template`.
- **Images are fetched by the device, not the server.** `content.image_url` is
  accepted on `generic`, `steps` and `media` only (anything else is a `422`), and the
  phone downloads it itself - a LAN or Tailscale host renders nothing at all.
  Send `image_thumbhash` alongside it: the blurred ThumbHash is what shows until
  the download lands, and the only thing that shows when it never does.
  `image_shape` picks the frame (`poster`, `square`, `circle`). Every viewer's
  device requests the URL itself and activities can be shared, so host the image
  somewhere you are happy to expose to whoever holds the link.
- **Two-phase end.** To end an activity with a clean final frame: first `PATCH`
  to `state="ongoing"` with the *final* content (so the last visible frame is
  correct), pause briefly so the user sees it, then `PATCH` to `state="ended"` to
  dismiss. Ending in one step can flash a stale frame before dismissal. The MCP
  `end_activity` tool does not do this: it is a single `PATCH` to `ended` that
  keeps the stored content and sets only the state text, which is enough for a
  manual end. The `pushward` CLI (`activity end --status`) does the full two
  phases and is the one to mirror.
- **State text.** On end, set a short human reason as the state text
  (e.g. "Completed", "Failed", "Cancelled") rather than leaving the last
  in-progress label.
- **`tap_action` routing.** Set `content.tap_action` to make the activity
  tappable: a foreground HTTPS URL opens in-app, a custom scheme routes
  cross-app, and an HTTP URL with method/headers/body fires a silent webhook.
- **Timer specifics.** Counting down, set it and forget it: the server
  drives the warning and completion pushes from the target time. Use
  `snooze_seconds` to extend rather than recreating the activity. With
  `direction: "up"` the clock counts from `start_date` (now when omitted, or a
  past time for something that already started) and takes no `end_date` or
  `duration`; an optional `goal` such as `"2h"` fills the ruler and then shows
  overtime in orange. Nothing has to be pushed while it runs. Send `paused: true`
  and `paused: false` to pause and resume in either direction; re-sending the
  current state is harmless, so a producer can send it on every update.
  Responses still say `countdown`. iOS builds older than 1.19.0 show neither
  counting up nor a pause, so keep `state` meaningful.
- **Media specifics.** The device ticks the scrubber itself from
  `position_seconds` and `position_at`, so re-send `position_seconds` on every
  play/pause/seek transition (leave `position_at` out; it defaults to the
  server's receive time) and on a slow timer while playing - a position-only
  patch is a low-priority, coalescable push. `controls` are silent webhooks:
  an http(s) URL is `POST` by default and `foreground` is rejected, a custom
  scheme opens that app. Prefer the `play_pause` toggle unless the player has
  separate play and pause endpoints. Keep control headers and bodies small:
  when the payload runs over the APNs budget the server drops whole optional
  buttons, never their headers, in the order `extra` -> volume -> `favorite`
  -> `stop` -> image -> `previous`/`next`. iOS builds older than 1.9.0 render
  the card as `generic` with a static progress bar and no buttons.
- **Approval specifics.** The question rides `state`; keep it short and
  interrogative. Prefer url-less options: the server signs an answer URL into
  each one, writes the first tap to the read-only `answer` field, pushes that
  to every device and ends the activity a few seconds later (`dismissal_ttl`
  decides how long the answered card lingers). Read the outcome with the
  `wait_for_answer` tool, or poll `get_activity`, rather than hosting a webhook
  of your own. An option carrying your own `url` needs a stable endpoint and
  records no `answer`. Set `end_date` with `on_expire` so an ignored question
  resolves itself; two options render as labeled buttons, three or four as icon
  tiles (icons required there). Older iOS builds render the card as `generic`
  with the first two options as working buttons. Set
  `authentication_required: true` on an option that does something risky, so
  the phone asks for an unlock before it fires; Android builds older than the
  field fire it with one tap. A locked iPhone asks for Face ID or the passcode
  before any button on the card, flagged or not.
- **Several questions on one card.** Send `step` and `step_count` (both or
  neither, at most 10 steps) and PATCH `step` + 1 with the next question and
  its options once the answer lands. An answer before the last step leaves the
  card ongoing; the server ends it with that answer if no next step comes
  within 10 minutes or `end_date` passes first, and the last step's answer ends
  it as above. A changed step clears the stored answer even when the options
  are the same. Keep the activity name generic for the whole walk, since iOS
  cannot rename a running card.
- **Checklist specifics.** Give each item a stable `id` and keep labels short
  (40 characters). The server records every tap in the item's `checked`,
  pushes it to every device, and ends the activity a few seconds after the
  last item is ticked. Send `auto_end: false` when the list is a step in
  something longer: a fully ticked card then stays up reading "All done"
  until you end it (or flip `auto_end` back to `true`, which ends it after the
  same delay). `items` is replaced wholesale, so send the full list,
  but leave `checked` out on items you are not ticking yourself: a PATCH that
  omits it keeps the user's tick, except one that restarts an ended checklist,
  which starts unticked. Do not send `progress` or `state`; the
  server fills them from the count. Read ticks with `wait_for_answer` (pass
  the ids you last saw checked as `seen_checked` so a tick between two calls
  is not missed) or `get_activity`.
- **Code specifics.** Send `code` (1-16 characters, one line) and, when it
  expires, `end_date`: the card counts down to it and the server ends the
  activity at that time, so there is no end call to schedule. `qr` (at most 84
  bytes) adds a QR code on the Lock Screen. With `sensitive: true` only the
  PushWard app and the Mac notch show the code: the Lock Screen shows dots,
  the Dynamic Island never shows it, Android hides the whole card while the
  phone is locked, and it never reaches the watch or any alert. It is not
  encryption; the code still passes through the server and APNs. Send `sensitive: true` with every update of a private code: a card
  that was deleted and created again, or moved to another template and back,
  starts with it `false`. An update with a new `code` drops the stored `qr`
  and `end_date` unless it sends them (the same code keeps them), so send both
  with every new code that has them. The card has no buttons (`url_action` and
  the rest are a `422`), and the server fills `state` and `progress` for
  builds older than iOS 1.34.0 or Android 1.8.0, which draw a plain card.
  Every new code is a high-priority push, so change it only when the code
  changes.
- **Queue specifics.** `rows` is replaced wholesale, so send every row each
  time, each with a `label` and a `status` (`active` by default, `pending`,
  `done`, `failed`). A PATCH that changes only rows' `progress` or `value` goes
  out as a low-priority, coalescable push; any other change goes out at once.
  The server ends the activity a few seconds after every row is `done` (not
  with `auto_end: false`), and a `failed` row never counts as done, so end a
  failed run yourself. `order: "status"` floats failed rows to the top;
  `row_progress: "ring"` fits a fourth row on the Lock Screen. Do not send
  `progress` or `state`; the server fills them ("3 of 7").

## relay-provider

Wiring an external service's webhook to PushWard through the relay
(`https://relay.pushward.app`) instead of running your own bridge.

- **Prefer the relay for webhook-style sources.** Point the service's webhook at
  the relay's provider endpoint (e.g. `POST /grafana`, `/sonarr`, `/proxmox`).
  The relay is multi-tenant: it extracts the caller's `hlk_` key from the
  `Authorization` header, so no per-user container or config is needed.
- **A service with no endpoint of its own posts to the root**, `POST /`, with
  `?source=<name>`. The relay maps payloads it has a preset for (Alertmanager,
  PagerDuty, GitHub, GitLab, Sentry and more) and sends any other JSON as one
  notification titled from its fields.
- **Check the exact payload shape.** Each provider has its own request schema, so
  pull `get_pushward_docs(kind="relay_openapi")` and read the provider's
  `*Payload` schema before constructing test or production payloads. Some
  providers accept flat top-level fields, others nest under an object.
- **Dedup and grouping are stateful.** The relay persists per-event state (in
  PostgreSQL) to deduplicate repeated webhooks and to group related events (e.g.
  alert fingerprints, media by TMDB/TVDB id) into a single activity. Send a
  stable identifier in the payload so grouping works; don't generate a fresh id
  per delivery.
- **Per-tenant isolation.** The relay pools an API client per tenant key, so keep
  one integration key per logical source and activities and limits stay scoped
  correctly.
- **Test before shipping.** Use the MCP `test_relay_provider` tool (or
  `relay_<provider>`, or `relay_universal` for the root) to send a
  representative payload and confirm the response before pointing real traffic
  at it.

## email

Sending transactional email through `POST /emails`.

- **Recipients must be verified.** Email only delivers to an address that is
  registered **and** double-opt-in verified on the account, and not
  unsubscribed. On a personal account the owner adds recipients in the
  PushWard app. A personal `hlk_` integration key can add one only with the
  `account` level, which every key starts without and only the app grants, so
  a bridge (or this MCP) normally sends to an existing verified recipient.
- **Organizations register their own recipients.** An organization has no
  app, so an organization key with the `emails` permission that is not limited
  to some groups and tags manages its recipients through the API:
  `POST /emails/recipients` with `{"address": "...", "label": "..."}` mails a
  single-use confirmation link, and `GET /emails/recipients`,
  `POST /emails/recipients/{id}/resend` and `DELETE /emails/recipients/{id}`
  list, re-send and remove them. They are in the full public OpenAPI spec
  (not in the copy this MCP embeds), and this MCP has no tool for them. Organization email goes only
  to those recipients, never to the members' personal ones.
- **Provide a body.** `subject` and `to` are required; send `html_body`,
  `text_body`, or both.
- **Read the send outcome, don't trust the HTTP status.** The response is an
  email-log record: `status` is `sent` / `bounced` / `complained` / `failed` /
  `suppressed`, and `delivery` is `all` or `none`. When `delivery` is `none`,
  `reason` explains it (`suppressed` = recipient not verified or unsubscribed;
  `send_failed` = provider error). A `2xx` does not guarantee delivery, so always
  inspect `status`.
- **Test it.** Use the MCP `run_self_test` tool with `kind: "email"` (or
  `send_email`) with a known verified recipient and confirm a `sent` status
  before pointing real traffic at it.

## references

- PushWard docs index: <https://pushward.app/llms.txt> (and the full bundle
  <https://pushward.app/llms-full.txt>), also available offline via
  `get_pushward_docs`.
- API explorer: <https://pushward.app/api>; OpenAPI: <https://api.pushward.app/openapi.yaml>.
- Limits and examples: <https://pushward.app/docs/limits>, <https://pushward.app/docs/examples>.
- Apple ActivityKit (Live Activities): <https://developer.apple.com/documentation/activitykit>.
- APNs sending best practices (collapse ids, priority, expiry):
  <https://developer.apple.com/documentation/usernotifications/sending-notification-requests-to-apns>.
- The `llms.txt` convention (fetch the index, then pull only the pages you need):
  <https://llmstxt.org>.
