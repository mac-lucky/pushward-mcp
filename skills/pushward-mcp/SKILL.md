---
name: pushward-mcp
description: Reach the user's phone through the PushWard MCP server - push notifications, questions with buttons that wait for their tap, Live Activities on the Lock Screen and Dynamic Island, home screen widgets, scheduled notifications and email. Use when PushWard tools such as create_notification or create_activity are connected and the user says "notify me when done", "ask me before you deploy", "show progress on my lock screen" or "remind me at 6", when they want to connect PushWard to their agent, or when writing code that integrates with the PushWard API.
---

# PushWard MCP

The PushWard MCP server puts the PushWard API behind tools. Everything you send lands on the
user's own devices, so this skill is mostly about what is worth sending and how to clean up
after yourself.

## Connecting

The hosted server is `https://mcp.pushward.app/mcp` (OAuth; the user pastes their `hlk_`
integration key into the consent page once, and the client never sees it):

```sh
claude mcp add --scope user --transport http pushward https://mcp.pushward.app/mcp
```

Skip that if PushWard tools are already there; a second copy of the server doubles every tool.
Other clients: add a remote MCP server or custom connector with that URL. The Claude Code plugin
(`/plugin marketplace add mac-lucky/pushward-mcp`, then `/plugin install pushward@pushward`)
installs the server and this skill together. A local stdio build takes the key from
`PUSHWARD_API_TOKEN` instead (and needs `PUSHWARD_RELAY_TOKEN`, or
`PUSHWARD_MCP_RELAY_ENABLED=false`, to start). Never ask the user to paste a key into the chat.

If this skill is loaded but no PushWard tools are available, the server is added but not
authorized yet. In Claude Code the user runs `/mcp`, picks the pushward server and signs in
once; do not add another server to work around it.

Clients prefix tool names, for example `mcp__pushward__create_notification`, or
`mcp__plugin_pushward_pushward__create_notification` through the plugin. The names below are
the bare ones.

If the user wants the agent on a short leash, they can give it a key of its own in the app
with only the permissions it needs, limited to slugs starting with `agent-`. The examples
below use that prefix.

## Pick the surface

| The user wants | Use |
|---|---|
| to know when something finished or failed | `create_notification` |
| to be told right away that you are blocked | `create_notification` with `level: "time-sensitive"` |
| to approve, pick an option, or type a reply | `create_notification` with url-less `actions`, then `wait_for_answer`; or an approval Live Activity |
| to tick off a short list of things | a checklist Live Activity, then `wait_for_answer` for each tick |
| an alert that keeps coming back until they react | `create_notification` with `acknowledge`, then `wait_for_ack` |
| to drop a notification that no longer applies | `retract_notifications` with the `collapse_id` it was sent with |
| to watch a long task move | `create_activity`, then `update_activity` a few times, then `end_activity` |
| to watch several jobs or downloads at once | a queue Live Activity |
| a code to type in somewhere else (a locker, a door, a sign-in prompt) | a code Live Activity |
| a number to glance at later | `create_widget` once, then `update_widget` |
| a reminder later or on a repeat | `create_scheduled_notification` |
| a report to read at a desk | `send_email` (only to addresses verified in the app) |
| to pause PushWard, or silence one source, for a while | `create_mute` (`list_mutes` shows what is muted, `delete_mute` ends one early) |

One notification at the end beats five along the way. Do not notify about what the user is
watching you do right now; notify when they would otherwise have to come back and check.

## Notifications

```
create_notification {"title": "Tests pass on feat/login", "body": "412 passed in 3m10s"}
create_notification {"title": "Blocked: migration needs a decision", "body": "users.email has 31 duplicates", "level": "time-sensitive"}
```

Titles carry the news, bodies the one detail that matters. `level` is `passive`, `active`
(default), `time-sensitive` or `critical`; keep `time-sensitive` for "I am stuck until you
answer" and do not use `critical` unless asked. `collapse_id` replaces an earlier notification
with the same id instead of stacking a new one; `url` opens a page on tap.
`open_url_on_tap: true` (needs `url`) opens that page on the tap itself instead of the detail
view, for a link the app trusts (PushWard 1.31.0).

```
create_notification {"title": "Garage door open", "body": "Open since 21:40", "collapse_id": "garage-door", "snooze": [15, 60]}
retract_notifications {"collapse_id": "garage-door"}
```

`retract_notifications` takes what was sent under a `collapse_id` back off the devices once it
is no longer true, and stops its repeats if it was sent with `acknowledge`. It is best effort
(a force-quit app keeps it on screen until it runs again) and limited to 10 a minute, at most 5
at once, so call it when the state changes, not on every check. Its `devices` count is devices
sent to, not notifications removed. `snooze` adds one snooze action per duration in
minutes, 1 to 3 of them; the device brings the notification back by itself, and a snooze is
not an answer, so there is nothing to wait for. It cannot be combined with `acknowledge`.

## Asking and waiting

```
create_notification {"title": "Merge PR #42?", "body": "CI green, 3 files changed",
  "actions": [{"id": "merge", "title": "Merge"}, {"id": "hold", "title": "Not yet"},
              {"id": "reply", "title": "Reply", "text_input": true}]}
wait_for_answer {"notification_id": 1234, "timeout_seconds": 600}
```

Actions with no `url` (and no `foreground: true`) are recorded by the server; the create
response then says `answerable: true` and carries the `id` to wait on. Without `answerable`,
nothing will be recorded, so do not wait. The tap comes back as `answer.action_id`, plus
`answer.text` for a `text_input` action. `wait_for_answer` waits at most 600 seconds per call:
call it again to wait longer, and treat a final `answered: false` as "no decision", not as a
no. `get_notification_answer` reads the current state without blocking.

Waiting on several questions at once, or reacting to answers as they come, is one loop over
`list_notification_answers` that keeps one cursor. Get it once: a first call without `after`
returns only the current `cursor`, or, if you sent a question before reading, take the
answer_cursor of that first answerable `create_notification`. Keep it from then on: the
answer_cursor of later sends adds nothing, and cursors are opaque, never compared. Pass the
cursor as `after` with `wait_seconds`, handle the items (each has `notification_id`,
`action_id`, `text` and the notification's `collapse_id`), and pass the new `cursor` next time:

```
list_notification_answers {"after": "57", "wait_seconds": 20}
```

For a question that should sit on the Lock Screen until answered, use an approval card. Give
every question a new slug (add a timestamp): an approval that is started again with the same
buttons keeps the answer from last time.

```
create_activity {"slug": "agent-release-ask-1791150000", "name": "Release", "ended_ttl": 900}
update_activity {"slug": "agent-release-ask-1791150000", "state": "ongoing",
  "content_json": "{\"template\":\"approval\",\"state\":\"Ship 2.4 to production?\",\"source\":\"Agent\",\"options\":[{\"id\":\"ship\",\"title\":\"Ship\"},{\"id\":\"hold\",\"title\":\"Hold\"}]}"}
wait_for_answer {"slug": "agent-release-ask-1791150000", "timeout_seconds": 600}
```

The answer is `answer.option`. If you set a deadline with `end_date` and `on_expire`, check
`answer.by` too: `user` for a real tap, `expired` for the default. The server ends an answered approval card by itself shortly
after the tap. If you give up waiting, end the card yourself so a stale question does not sit
on the Lock Screen.

Set `"authentication_required": true` on a risky option (Deploy, Run) and the phone asks for
an unlock before it fires, on app versions that support it; older Android ones fire it with one tap.
A locked iPhone asks for Face ID or the passcode before any button on the card anyway.

A few questions in a row can share one card: send `step` and `step_count` with the first one,
and after each answer patch in the next question with the step after it. An answer before the
last step keeps the card up, for 10 minutes at most if no next step arrives; the last answer
ends it as above. Moving to another step clears the old answer, so wait again after every
patch. The card's `name` stays the same throughout, so keep it general.

```
update_activity {"slug": "agent-release-ask-1791150000", "state": "ongoing",
  "content_json": "{\"template\":\"approval\",\"state\":\"Run the migrations first?\",\"source\":\"Agent\",\"step\":1,\"step_count\":2,\"options\":[{\"id\":\"migrate\",\"title\":\"Migrate\"},{\"id\":\"skip\",\"title\":\"Skip\"}]}"}
wait_for_answer {"slug": "agent-release-ask-1791150000", "timeout_seconds": 600}
update_activity {"slug": "agent-release-ask-1791150000",
  "content_json": "{\"state\":\"Ship 2.4 to production?\",\"step\":2,\"options\":[{\"id\":\"ship\",\"title\":\"Ship\"},{\"id\":\"hold\",\"title\":\"Hold\"}]}"}
wait_for_answer {"slug": "agent-release-ask-1791150000", "timeout_seconds": 600}
```

When the user has a few things to do by hand before you go on (sign the build, check the
staging page), put them on a checklist card: 1 to 8 items, each with an `id` and a short
`label`. Every tap is recorded on the server, and the card ends itself a few seconds after the
last item is ticked. It needs PushWard iOS 1.30.0; older builds show the count ("0 of 2") on a
generic card with nothing to tap, so a wait there runs to its timeout.

```
create_activity {"slug": "agent-release-checks", "name": "Release checks", "ended_ttl": 900}
update_activity {"slug": "agent-release-checks", "state": "ongoing",
  "content_json": "{\"template\":\"checklist\",\"items\":[{\"id\":\"sign\",\"label\":\"Sign the build\"},{\"id\":\"staging\",\"label\":\"Check staging\"}]}"}
wait_for_answer {"slug": "agent-release-checks", "seen_checked": [], "timeout_seconds": 600}
wait_for_answer {"slug": "agent-release-checks", "seen_checked": ["sign"], "timeout_seconds": 600}
```

Each wait returns on the next tick or untick, with every item and its `checked`. Call it again
with the ids that were checked as `seen_checked`: a tick that landed in between then returns
at once instead of being missed. Stop when `state` is `ended`. If you patch the list, leave
`checked` out of the items you are not ticking yourself: one sent as `false` loses the user's
tick. With
`"auto_end": false` a fully ticked card stays up until you end it.

## Alerts that repeat until acknowledged

Sending `create_notification` with an `acknowledge` object (for example
`{"repeat_seconds": 300, "expire_seconds": 7200}`; every field is optional, but pass at least
one, since an empty object is dropped) makes the push come back every minute by default until
someone taps an action without a url that does not open the app, or until it expires after an hour. Without such an action
the server adds an Acknowledge button. Keep it for problems that must not be missed: a failed
backup, a production outage, a decision blocking a release. A finished task is not one. It
cannot be `passive` or sent with `push: false`.

The create response carries a `receipt`. Wait on it, or stop it once the problem clears:

```
create_notification {"title": "Backup failed", "body": "nas-1 nightly job exited 1", "level": "time-sensitive", "acknowledge": {"repeat_seconds": 300}, "tags": ["nas-1"], "collapse_id": "nas-1-backup"}
wait_for_ack {"notification_id": 1234, "timeout_seconds": 600}
cancel_notification_receipt {"notification_id": 1234}
cancel_notification_receipts_by_tag {"tag": "nas-1"}
get_notification_receipt {"notification_id": 1234}
```

`wait_for_ack` returns `acknowledged: true` with the receipt (its `action_id` says which action
was tapped), or `acknowledged: false` with a reason when the alert expired, was canceled, or the
wait ran out while it kept repeating. Send it with `tags` to cancel a group by tag later. An
account can have 25 repeating at once, an organization's sends counting against the
organization; a new one with the same `collapse_id` replaces the older one's repeats. With an
integration key, the cancels and reads reach only what that key sent. A callback URL on the
send gets a signed POST when the alert is acknowledged or expires; that is for the user's own
webhook receivers, so only set one when asked.

## Progress on the Lock Screen

`create_activity` only registers the slug: nothing shows until an `update_activity` sets
content and `state: "ongoing"`.

```
create_activity {"slug": "agent-auth-refactor", "name": "Auth refactor", "stale_ttl": 7200, "ended_ttl": 1800}
update_activity {"slug": "agent-auth-refactor", "state": "ongoing",
  "content_json": "{\"template\":\"steps\",\"current_step\":1,\"total_steps\":4,\"step_labels\":[\"Plan\",\"Edit\",\"Test\",\"Commit\"],\"state\":\"Planning\"}"}
update_activity {"slug": "agent-auth-refactor", "content_json": "{\"current_step\":3,\"state\":\"Running 412 tests\"}"}
end_activity {"slug": "agent-auth-refactor",
  "content_json": "{\"current_step\":4,\"progress\":1,\"state\":\"Merged as 3f2c1a9\",\"icon\":\"checkmark.circle.fill\",\"accent_color\":\"green\"}"}
```

On failure:

```
end_activity {"slug": "agent-auth-refactor",
  "content_json": "{\"state\":\"Tests failed: 3 of 412\",\"icon\":\"xmark.circle.fill\",\"accent_color\":\"red\"}"}
```

`end_activity` merges `content_json` onto the stored content and ignores `reason` when
`content_json` is given, so put the final text in its `state`. `reason` alone only replaces the
status text, and not on `checklist`, `queue` or `code` cards: there the server writes the final
state itself.

- Make the slug from the task (`agent-<repo>-<task>`) so a retry updates the same card instead
  of starting a second one.
- Always end what you start, including when you fail or the user stops you. `stale_ttl` ends
  a forgotten one eventually; do not rely on it.
- Set `ended_ttl` on every `create_activity` (15 to 60 minutes is plenty). An account holds 50
  activities and an ended one counts for 30 days unless `ended_ttl` deletes it sooner; one card
  per task fills that up in a few weeks, and then every integration on the account gets `409`.
- `update_activity` is a merge patch: send only what changed, `null` clears a field, arrays are
  replaced whole. `content_json` is a JSON string, not an object.
- Update on milestones, not on every log line. Each update is a push and free accounts have a
  monthly allowance; `get_me` shows usage.
- `generic` with `progress` (0 to 1) suits one long job; `steps` suits a sequence. The
  description of the `content_json` argument of `update_activity` lists every template's fields, and
  `get_pushward_docs {"kind": "full", "section": "Gauge Template"}` has the details for one
  template. A `gauge` takes up to 4 `thresholds`; a single one inside the range is drawn as the
  target next to the value, so leave it out of `state`. Builds before iOS 1.34.0 and Android
  1.8.0 ignore `thresholds` and show no target.

Jobs that run side by side (a CI matrix, a download queue) fit one `queue` card: 1 to 8
`rows`, each a `label` with a `status` (`active`, `pending`, `done` or `failed`) and an
optional `progress` and short `value`. Send every row on each update. The card ends itself a
few seconds after the last row is `done`, but a `failed` row never is, so end it yourself after
a failure. `"order": "status"` puts failed rows on top.

```
update_activity {"slug": "agent-ci-matrix", "state": "ongoing",
  "content_json": "{\"template\":\"queue\",\"order\":\"status\",\"rows\":[{\"label\":\"lint\",\"status\":\"done\"},{\"label\":\"test linux\",\"progress\":0.6,\"value\":\"3m\"},{\"label\":\"test macos\",\"status\":\"pending\"}]}"}
```

A code the user types in somewhere else goes on a `code` card: `code` is up to 16 characters,
`qr` adds a QR code on the Lock Screen, and with an `end_date` the card counts down and the
server ends it at that time. With `"sensitive": true` only the PushWard app and the Mac notch
show the code: the Lock Screen shows dots, the Dynamic Island never shows it, Android hides the
whole card while the phone is locked, and it never reaches the watch or any alert. It is not
encryption: the code still passes through the server and Apple, so a password does not belong
there. Send `sensitive` with every update of a private code: a card that was deleted and
created again, or moved to another template and back, starts without it. A new `code` drops
the stored `qr` and `end_date` unless the same update sends them, so send both with every new
code that has them. Neither card records an answer, so there is nothing to `wait_for_answer`
on. Both need PushWard iOS 1.34.0 or Android 1.8.0; older builds show a plain card instead:
the code (the subtitle when it is sensitive), or the queue's "3 of 7".

```
update_activity {"slug": "agent-locker-pickup", "state": "ongoing",
  "content_json": "{\"template\":\"code\",\"code\":\"482 913\",\"subtitle\":\"Locker WAW123M\",\"sensitive\":true}"}
```

## Widgets, schedules, email

```
create_widget {"slug": "agent-coverage", "name": "Coverage", "content_json": "{\"template\":\"progress\",\"value\":0.81,\"label\":\"api\"}"}
update_widget {"slug": "agent-coverage", "content_json": "{\"value\":0.84}"}
create_scheduled_notification {"title": "Check the canary", "body": "Error rate after the 14:00 deploy", "send_at": "<RFC 3339 time, in the future>"}
create_scheduled_notification {"title": "Standup", "body": "In 5 minutes", "recurrence": {"cron": "55 8 * * 1-5", "timezone": "Europe/Warsaw"}}
send_email {"to": "ops@example.com", "subject": "Nightly report", "text_body": "..."}
```

For a count with a daily rhythm (builds per day, a streak), the `heatmap` template draws one
square per day from `cells`: 7 to 154 values, oldest first, the last one today, `null` for a
day with no data. It needs PushWard iOS 1.30.0.

```
create_widget {"slug": "agent-builds", "name": "Builds", "content_json": "{\"template\":\"heatmap\",\"label\":\"builds\",\"cells\":[3,0,5,null,2,8,4]}"}
```

`segments` (2 to 10) cuts a `progress` bar or a `gauge` ring into that many parts. A `status`
widget can carry `checks`, up to 20 `{label, severity}` pairs drawn as one mark each; the
labels are read aloud and listed in the app. Keep sending the top-level `label` and the worst
`severity` next to them: app builds from before `checks` draw only those. Give it a
`stale_after`, so a source that stops reporting shows as stale rather than green. Both keys
are refused on other templates, and
moving a widget to another template means sending them as `null` in the same update.

```
create_widget {"slug": "agent-services", "name": "Services", "stale_after": 3600, "content_json": "{\"template\":\"status\",\"severity\":\"warning\",\"label\":\"1 degraded\",\"checks\":[{\"label\":\"api\",\"severity\":\"success\"},{\"label\":\"db\",\"severity\":\"warning\"}]}"}
```

Leave `style` out of widget content unless the user asks for a particular look. Every template
draws as `standard`, `bold` or `classic`. Without a style the user picks one per widget in the
app (`standard` until they do); a style sent here overrides that pick. `style_by_size` sets the
look for one size (`{"large": "bold"}`; keys small, medium, large and lock_screen), and
`density` / `density_by_size` (`auto`, `compact`, `comfortable`) do the same for the row
density of a stat_list widget. To hand the choice back, send
`update_widget {"slug": "agent-coverage", "content_json": "{\"style\":null}"}`. `create_widget`
replaces the whole content, so re-creating a widget without `style` clears it too.

Scheduled notifications are held by the server, so nothing has to keep running. Repeats must be
at least 15 minutes apart and an account can have 25 pending; keep the returned `id` for
`cancel_scheduled_notification` (`purge: true` leaves no canceled record).

## Organization keys

With a key that belongs to a PushWard organization (a team account), everything goes to the
members' devices, filtered by the organization's routing rules. `create_notification`,
`create_scheduled_notification`, `create_activity`, `update_activity`, `create_widget` and
`update_widget` take an optional `target` that narrows it further, by group name, device tag
name or member user id:

```
create_notification {"title": "db-1 disk at 95%", "body": "Paging on-call", "level": "time-sensitive", "target": {"groups": ["oncall"]}}
create_activity {"slug": "agent-deploy-api", "name": "Deploy api", "ended_ttl": 1800, "target": {"tags": ["wall"]}}
update_activity {"slug": "agent-deploy-api", "content_json": "{}", "target": {"groups": ["oncall", "sre"]}}
update_activity {"slug": "agent-deploy-api", "content_json": "{}", "clear_target": true}
create_widget {"slug": "agent-queue", "name": "Queue", "content_json": "{\"template\":\"value\",\"value\":42,\"label\":\"jobs\"}", "target": {"groups": ["oncall"]}}
update_widget {"slug": "agent-queue", "content_json": "{}", "clear_target": true}
```

On `update_activity` a new `target` replaces the stored one and `clear_target` sends the
activity back to everyone the rules allow; devices that lose it end it, devices that gain it
start it. A key the admins limited to some groups and tags must stay inside them (403
otherwise, and for `clear_target` too) and only sees activities and widgets sent inside them:
anything else answers 404, as if it did not exist. A personal key gets 422 for a target. The
API cannot list group or tag names or member user ids: they live in the organization's
console, so ask the user for them.

`update_widget` replaces or clears a widget's target the same way. Organization widgets show
on members' home screens (and Apple Watch from PushWard 1.18.0), and all of an organization's
widgets share one push window of at least 60 seconds: `push_throttle` is ignored, and updates
closer together than that reach the devices as one reload, so more than one a minute buys
nothing.

`send_email` with an organization key only reaches addresses the organization registered and
the recipient confirmed. No tool here adds one; if the user needs a new recipient, point them
to https://pushward.app/docs/teams.

## Encrypted notifications

A local stdio or single-user server started with `PUSHWARD_E2E_KEY` encrypts the title,
subtitle, body and url of `create_notification` and `create_scheduled_notification` before they
leave the process; the hosted server never does. The response then has an `encrypted` envelope
and placeholder text, and only the user's devices holding the key can read the real text. Every
other field stays readable to the server and to Apple: level, actions with their descriptions,
metadata, thread, source, target, `tags`, `collapse_id` and a form's `step_group`, so keep
secrets out of those. Live Activities, widgets, emails and the relay tools are never encrypted,
so a secret belongs in a notification, not on the Lock Screen card. Encrypted text has room for
about 2,200 bytes in total. With an organization key the key this server seals with is the
organization's, and members read the text once they add it in PushWard 1.18 or later.
`notification.encryption_unavailable` means PushWard has not enabled encryption for
organizations: tell the user, only they can unset the key. Never ask for the key itself.

## Writing code against the API

When the task is building an integration rather than notifying the user, ground it first:
`get_pushward_docs {"kind": "index"}` for the map, then `kind: "full"` with a `section`, or
`kind: "api_openapi"` for exact schemas, and `get_pushward_best_practices` (topics
`integration`, `live-activity`, `relay-provider`, `email`). `run_self_test` checks the setup
against the real API in one call, with `kind` set to `notification`, `activity` (a throwaway
Live Activity, created, run and deleted) or `email`; `get_health` says whether the API is up.
Neither is a way to send real content. A local stdio
server also has `relay_<provider>` tools and `relay_universal` for replaying webhooks through
the relay; the hosted server does not. Both take the relay's URL overrides as optional
arguments (`channels`, `priority`, `level`, `ack`, `ack_repeat`, `ack_expire`, `retract`), plus
`template` (`queue`, iOS 1.34.0 or Android 1.8.0) on `relay_gitea` and `relay_proxmox` and
`widget` (a status widget slug) on `relay_uptimekuma`, `relay_gatus` and `relay_argocd`. For
shell scripts and CI, point the user at the `pushward` CLI instead of hand-written HTTP.

## Be careful with

- `create_integration_key`, `update_integration_key`, `roll_integration_key` and
  `revoke_integration_key` only on an explicit request. A key you create outlives this session
  and the MCP connection; a revoke or roll breaks whatever uses that key.
- `bulk_end_activities` previews by default; show the user the preview before calling it again
  with `confirm: true`.
- `create_mute` only when the user asks for quiet. A mute on `*` silences everything but
  critical alerts on all their devices, including what you send next; give it an `until`
  unless they said to keep it. It replaces the mute of the same kind (all-day or daily
  window) on that target and `applies_to`, so read `list_mutes` first: an hour's pause over
  a standing mute ends that mute in an hour, and a second window drops the first.
- `delete_activity` and `delete_widget` remove things from the user's devices. End an activity
  instead unless they asked for a delete.
