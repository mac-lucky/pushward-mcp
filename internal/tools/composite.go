package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"

	"github.com/mac-lucky/pushward-mcp/internal/client"
)

const truncationNote = "\n\nNote: result truncated at the pagination cap (" +
	"~2000 activities). Narrow your filter or list in smaller batches to " +
	"see the rest."

const (
	stateOngoing   = "ongoing"
	stateEnded     = "ended"
	statePreempted = "preempted"
)

// Activity content template names. defaultTemplate is the lifecycle tool's
// fallback when the caller gives none.
const (
	tmplGeneric   = "generic"
	tmplCountdown = "countdown"
	tmplSteps     = "steps"
	tmplAlert     = "alert"
	tmplGauge     = "gauge"
	tmplTimeline  = "timeline"
	tmplBoard     = "board"
	tmplLog       = "log"
	tmplMedia     = "media"
	tmplApproval  = "approval"
	tmplChecklist = "checklist"
	tmplCode      = "code"
	tmplQueue     = "queue"

	defaultTemplate = tmplGeneric
)

// placeholderToggleURL is the play_pause target the media lifecycle falls back to
// when the caller gave no tap_action_url. An http(s) control URL is a silent
// webhook, so the button needs somewhere to point even in a test.
const placeholderToggleURL = "https://example.com/pw/toggle"

// lifecycleTemplates is the set of content templates run_self_test's activity
// kind advertises. It is the builder keys rather than a second list, so the enum
// cannot offer a template buildTestContent has no fields for. Sorted, so the
// order an agent sees does not move between builds.
var lifecycleTemplates = slices.Sorted(maps.Keys(testContentBuilders))

// The run_self_test kinds, in the order the enum lists them.
const (
	selfTestNotification = "notification"
	selfTestActivity     = "activity"
	selfTestEmail        = "email"
)

var selfTestKinds = []string{selfTestNotification, selfTestActivity, selfTestEmail}

// relayTestProviders is the set of providers accepted by the test_relay_provider
// tool's enum. Every entry must have a fixture in testPayloads - enforced by
// TestTestPayloads_AllProvidersPresent so the two lists can never drift.
var relayTestProviders = []string{
	"argocd", "backrest", "bazarr", "changedetection", "gatus",
	"grafana", "jellyfin", "overseerr", "paperless", "prowlarr",
	"proxmox", "radarr", "sonarr", "unmanic", "uptimekuma",
}

// isJSONObject reports whether s is a syntactically valid JSON object (not a bare
// scalar or array). The content_json/payload_json tool params all document a "JSON
// object", so a scalar/array should fail at the boundary with a clear message
// rather than reaching the upstream API as a confusing 4xx.
func isJSONObject(s string) bool {
	t := strings.TrimSpace(s)
	return len(t) > 0 && t[0] == '{' && json.Valid([]byte(s))
}

// optionalString is a generated tool's optional string param: "" when left out
// or null, an error for any other type. GetString would read a number as left
// out, and a dropped until turns a one-hour mute into one that never ends.
func optionalString(req mcp.CallToolRequest, name string) (string, error) {
	v, ok := req.GetArguments()[name]
	if !ok || v == nil {
		return "", nil
	}
	s, isString := v.(string)
	if !isString {
		return "", fmt.Errorf("%s must be a string", name)
	}
	return s, nil
}

func registerCompositeTools(s *mcpserver.MCPServer, api *client.APIClient, relay *client.RelayClient) {
	// relay is nil in http/remote mode; derive the gate from it so the enable
	// state has a single source (the presence of a relay client).
	relayEnabled := relay != nil

	// list_scheduled_notifications - hand-written for its status/limit/cursor
	// query parameters, which the generator does not emit.
	s.AddTool(
		mcp.NewTool("list_scheduled_notifications",
			mcp.WithDescription("List the account's scheduled notifications, one page at a time. status=scheduled (default) lists pending ones, soonest first, including repeating (cron) schedules; sent and failed (kept 7 days), canceled (kept 24 hours) or all list history, latest first. Pass next_cursor from a previous page as cursor to page on. An integration key sees only the schedules it created, unless its schedules permission is read: then it sees every one of the account, those of other keys and the app without actions and callback_url. get_scheduled_notification reads one by id, and cancel_scheduled_notification stops one (only the key's own)."),
			mcp.WithReadOnlyHintAnnotation(true),
			mcp.WithDestructiveHintAnnotation(false),
			mcp.WithIdempotentHintAnnotation(true),
			mcp.WithOpenWorldHintAnnotation(true),
			mcp.WithString("status", mcp.Enum("scheduled", "sent", "failed", "canceled", "all"), mcp.Description("Which schedules to list (default scheduled)")),
			mcp.WithNumber("limit", mcp.Description("Maximum results (default 50) (min: 1, max: 100)"), mcp.Min(1), mcp.Max(100)),
			mcp.WithString("cursor", mcp.Description("next_cursor from a previous page with the same status")),
		),
		func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			raw, err := api.ListScheduledNotifications(ctx, req.GetString("status", ""), req.GetString("cursor", ""), req.GetInt("limit", 0))
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			return mcp.NewToolResultText(string(raw)), nil
		},
	)

	// cancel_scheduled_notification - hand-written for its ?purge= query
	// parameter, which the generator does not emit.
	s.AddTool(
		mcp.NewTool("cancel_scheduled_notification",
			mcp.WithDescription("Cancel a scheduled notification, or stop a repeating one. It is kept as status canceled for 24 hours, then deleted; canceling it again changes nothing. One being sent right now is canceled too unless its send has already gone out. Canceling a sent or failed one only removes its record. purge=true deletes it outright with no canceled record: use it when replacing a schedule with a new one."),
			mcp.WithDestructiveHintAnnotation(true),
			mcp.WithIdempotentHintAnnotation(true),
			mcp.WithOpenWorldHintAnnotation(true),
			mcp.WithString("id", mcp.Required(), mcp.Description("Scheduled notification id")),
			mcp.WithBoolean("purge", mcp.Description("Delete outright instead of keeping it as canceled (default false)")),
		),
		func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			id, err := req.RequireString("id")
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			purge := req.GetBool("purge", false)
			if err := api.CancelScheduledNotification(ctx, id, purge); err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			if purge {
				return mcp.NewToolResultText("deleted"), nil
			}
			return mcp.NewToolResultText("canceled"), nil
		},
	)

	// get_notification_answer - a single read (optionally long-polled) of
	// the answer the server recorded for a notification's url-less actions.
	s.AddTool(
		mcp.NewTool("get_notification_answer",
			mcp.WithDescription("Read the answer to a notification sent with at least one action without a url (create_notification returned answerable=true): {notification_id, status pending|answered, action_id, text (typed reply of a text_input action), answered_at}. wait_seconds holds the request until the answer arrives; for longer waits use wait_for_answer with notification_id."),
			mcp.WithReadOnlyHintAnnotation(true),
			mcp.WithDestructiveHintAnnotation(false),
			mcp.WithIdempotentHintAnnotation(true),
			mcp.WithOpenWorldHintAnnotation(true),
			mcp.WithNumber("notification_id", mcp.Required(), mcp.Description("Notification id from create_notification, or notification_id of a sent scheduled notification")),
			mcp.WithNumber("wait_seconds", mcp.Description("Seconds to wait for a pending answer (default 0) (min: 0, max: 25)"), mcp.Min(0), mcp.Max(25)),
		),
		func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			id, err := notificationIDArg(req)
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			raw, _, err := api.GetNotificationAnswer(ctx, id, min(req.GetInt("wait_seconds", 0), answerLongPollMax))
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			return mcp.NewToolResultText(string(raw)), nil
		},
	)

	// wait_for_answer - blocks on a human tap, so it sits apart from the
	// generated single-shot activity tools.
	s.AddTool(
		mcp.NewTool("wait_for_answer",
			mcp.WithDescription("Wait for a human answer, given exactly one of slug or notification_id. slug: an approval Live Activity, until content.answer appears (a server-recorded option was tapped, or on_expire fired at the deadline); rides out preempted stretches (only ended is final) and returns {state, answered, answer {option, at, by}}. slug can also name a checklist Live Activity: then it waits until an item is ticked or unticked, or the activity ends, and returns {state, changed, checked, total, items [{id, label, checked}]}; ticks can land between two calls, so pass the ids you last saw checked as seen_checked and it returns at once when the list has moved on from them. A list sent with auto_end: false never returns ended by itself: once every item is checked, only an untick or your own end moves it. notification_id: a notification sent with url-less actions, until one is tapped; returns {state, answered, answer {notification_id, status, action_id, text, answered_at}}, where text is the typed reply of a text_input action. A timeout, or an activity that ended unanswered, comes back as answered=false (changed=false on a checklist) with a reason, not an error. Actions and options carrying their own url never record an answer - only url-less (server-recorded) ones and deadline expiry resolve. To react to the answers of many notifications, follow list_notification_answers rather than one wait per notification."),
			mcp.WithReadOnlyHintAnnotation(true),
			mcp.WithDestructiveHintAnnotation(false),
			mcp.WithIdempotentHintAnnotation(true),
			mcp.WithOpenWorldHintAnnotation(true),
			mcp.WithString("slug", mcp.Description("Slug of the approval or checklist activity to watch")),
			mcp.WithNumber("notification_id", mcp.Description("Id of the notification to watch")),
			mcp.WithArray("seen_checked", mcp.WithStringItems(), mcp.Description("Checklist only: ids of the items you last saw checked ([] for none), compared as a set. Returns at once when the checked items differ, so a tick between two calls is not missed.")),
			mcp.WithNumber("timeout_seconds",
				mcp.Description("Seconds to wait before giving up (default 120) (min: 1, max: 600)"),
				mcp.Min(1), mcp.Max(answerWaitMax),
			),
		),
		func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return handleWaitForAnswer(ctx, req, api)
		},
	)

	// run_self_test - one setup check per kind. Each kind's arguments are
	// optional in the schema and required by its handler, which is what the
	// kind's own tool used to enforce.
	s.AddTool(
		mcp.NewTool("run_self_test",
			mcp.WithDescription("Check the PushWard setup with real requests, one kind at a time. kind notification sends one test notification (title and body required) that is only stored in the app's inbox unless push is true. kind activity runs a throwaway Live Activity through create, ongoing, a state check, ended, a second check and delete (slug and name required; template picks the card, generic by default; cleanup=false keeps it; tap_action_url adds a tap target): it starts a real Live Activity on the user's devices and, by default, deletes it at the end, which takes the card off the Lock Screen at once (cleanup=false leaves the ended card there until its dismissal time), so use a slug no real activity has. kind email sends one plain-text test email to a verified recipient (to required; subject and body have defaults). It is a setup check, not the way to send real content: use create_notification, create_activity with update_activity, or send_email for that. Each run spends quota like the real call. kind activity returns one line per step and is a tool error when any step fails; the other kinds return the API response."),
			// The activity kind deletes the activity it made (and whatever
			// activity already had that slug), and every run sends again.
			mcp.WithReadOnlyHintAnnotation(false),
			mcp.WithDestructiveHintAnnotation(true),
			mcp.WithIdempotentHintAnnotation(false),
			mcp.WithOpenWorldHintAnnotation(true),
			mcp.WithString("kind",
				mcp.Required(),
				mcp.Description("Which check to run: notification, activity or email"),
				mcp.Enum(selfTestKinds...),
			),
			mcp.WithString("title",
				mcp.Description("kind notification: notification title (required for that kind)"),
			),
			mcp.WithString("body",
				mcp.Description("kind notification: notification body text (required for that kind). kind email: plain-text body (default: \"This is a test email from the PushWard MCP server.\")"),
			),
			mcp.WithBoolean("push",
				mcp.Description("kind notification: also push it to the devices (default: false, stored in the inbox only)"),
			),
			mcp.WithString("slug",
				mcp.Description("kind activity: slug of the throwaway activity (required for that kind). The run updates it and, with cleanup, deletes it, so pick one no real activity has."),
			),
			mcp.WithString("name",
				mcp.Description("kind activity: activity name shown on the card (required for that kind)"),
			),
			mcp.WithString("template",
				mcp.Description("kind activity: content template (default: generic). media runs the player card through the same lifecycle: playing at the halfway mark, then stopped, with a play_pause control pointing at tap_action_url or a placeholder https URL."),
				mcp.Enum(lifecycleTemplates...),
			),
			mcp.WithBoolean("cleanup",
				mcp.Description("kind activity: delete the activity after the run (default: true)"),
			),
			mcp.WithString("tap_action_url",
				mcp.Description("kind activity: optional. If set, the test content includes tap_action: {url: ...} so the run exercises Live Activity tap routing (foreground HTTPS URLs open in-app; custom schemes route cross-app)."),
			),
			mcp.WithString("to",
				mcp.Description("kind email: recipient address (required for that kind). Must be a verified, non-unsubscribed recipient of the calling account."),
			),
			mcp.WithString("subject",
				mcp.Description("kind email: email subject (default: \"PushWard MCP test email\")"),
			),
		),
		func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return handleRunSelfTest(ctx, req, api)
		},
	)

	// test_relay_provider and relay_universal - only registered when relay
	// tools are enabled.
	if relayEnabled {
		s.AddTool(
			mcp.NewTool("test_relay_provider",
				mcp.WithDescription("Post a fixed sample webhook for one provider to the relay and return the relay's answer, to check that provider's route end to end. The relay turns it into whatever that provider's real webhook makes (a notification or a Live Activity on the user's devices), so it is a real send; relay_<provider> takes your own payload instead."),
				mcp.WithDestructiveHintAnnotation(false),
				mcp.WithOpenWorldHintAnnotation(true),
				mcp.WithString("provider",
					mcp.Required(),
					mcp.Description("Relay provider name"),
					mcp.Enum(relayTestProviders...),
				),
			),
			func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				return handleTestRelayProvider(ctx, req, relay)
			},
		)

		// relay_universal - hand-written: the relay's spec documents POST /
		// with no provider name to build a tool from, so buildRelayTools skips
		// it.
		s.AddTool(
			// The root's generated overrides first: the hand-written source,
			// channels, priority and level below replace theirs with stricter schemas.
			mcp.NewTool("relay_universal", append(relayRootQueryOptions(),
				mcp.WithDescription("POST any JSON webhook payload to the relay root URL (https://relay.pushward.app/ in production), the one URL any service can be pointed at. Use it for a service with no relay_<provider> tool. A payload the relay recognises as one of its providers' is handled by that provider's route; detection sees only the body here, because this tool cannot send the Radarr, Sonarr or Prowlarr User-Agent or the Gitea and Forgejo event headers, so use relay_<provider> for those. Anything else goes to the universal webhook: a payload one of its presets knows (Alertmanager, PagerDuty, Opsgenie, GitHub, GitLab, Sentry and more) is mapped the way the preset says, some opening an alert or progress Live Activity that resolves or ends with a later event, and any other JSON becomes one plain notification with a title, body and link picked from its fields. Returns the relay's {status, detail}; a 404 means the relay has the universal webhook turned off, a 400 names a bad override value."),
				mcp.WithDestructiveHintAnnotation(false),
				mcp.WithOpenWorldHintAnnotation(true),
				mcp.WithString("payload_json",
					mcp.Required(),
					mcp.Description("Full webhook JSON payload as a JSON object, any shape (the relay takes up to 1 MB)"),
				),
				mcp.WithString("source",
					mcp.Description("Names the sender, sent as ?source= (lowercase letters, digits and -, up to 32). Only the universal webhook reads it: the sender's notifications get their own thread, it titles a payload that has no title, and some presets apply only when it names their service (betterstack, newrelic, watchtower, and a few lidarr, readarr, whisparr and netdata payloads)."),
					mcp.MaxLength(32),
					mcp.Pattern("^[a-z0-9-]*$"),
				),
				mcp.WithString("channels",
					mcp.Description("Deliver on one surface only: notification never creates or updates a Live Activity, activity drops every push notification and keeps the Live Activity. A route with nothing for that surface sends nothing. Omit for both."),
					mcp.Enum("activity", "notification"),
				),
				mcp.WithNumber("priority",
					mcp.Description("Priority of the Live Activity the request opens, an integer (min: 0, max: 10)"),
					mcp.Min(0), mcp.Max(10),
				),
				mcp.WithString("level",
					mcp.Description("Interruption level of every notification the request sends"),
					mcp.Enum("passive", "active", "time-sensitive", "critical"),
				),
			)...),
			func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				return handleRelayUniversal(ctx, req, relay)
			},
		)
	}

	// end_activity
	s.AddTool(
		mcp.NewTool("end_activity",
			mcp.WithDescription("End a running Live Activity by slug, with reason as its final state text. It reads the stored content, keeps it with the new state text and sets state ended, which pushes the end to every device; the ended card stays on the Lock Screen until its dismissal_ttl or ended_ttl runs out, 4 hours at most. Prefer it over update_activity with state ended: it carries over the stored template and content and leaves out what a checklist or code card must not get back (the items, live_progress). Use delete_activity instead to remove the card at once. An activity that already ended is left as it is. content_json sends your own final content (template included) instead of the stored one. The activity stays stored, so update_activity with state ongoing can start it again. Returns a one-line confirmation."),
			// A state transition, not a data deletion; re-ending an ended activity
			// is a no-op, so this is non-destructive and idempotent.
			mcp.WithDestructiveHintAnnotation(false),
			mcp.WithIdempotentHintAnnotation(true),
			mcp.WithOpenWorldHintAnnotation(true),
			mcp.WithString("slug",
				mcp.Required(),
				mcp.Description("Activity slug to end"),
			),
			mcp.WithString("reason",
				mcp.Description("Short reason shown as the activity's final state text (default: \"Ended manually\"). On checklist, queue and code cards the server writes the final state itself and replaces it"),
			),
			mcp.WithString("content_json",
				mcp.Description("Optional full content JSON override. If omitted, the activity's existing content is preserved with only the state text updated."),
			),
		),
		func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return handleEndActivity(ctx, req, api)
		},
	)

	// get_activity (enhanced, replaces generated version) - adds
	// include_log_backlog, which the generator can't express because it ignores
	// OpenAPI query parameters.
	s.AddTool(
		mcp.NewTool("get_activity",
			mcp.WithDescription("Read one Live Activity by slug: name, state, priority, TTLs, timestamps and the full stored content, including what the server fills in, such as an approval's answer or a checklist's ticks. state is ongoing, ended, or preempted (moved off the devices to make room for a higher-priority one, or swiped away by the user; update_activity with state ongoing brings it back). Read it before an update_activity merge patch to see what is stored, or once to check an answer; to block until an answer or tick lands use wait_for_answer, and to find slugs list_activities. include_log_backlog=true also returns the rolling log history the server keeps for a log-template activity (up to 1000 lines, newest first). Sends nothing to the devices."),
			mcp.WithReadOnlyHintAnnotation(true),
			mcp.WithDestructiveHintAnnotation(false),
			mcp.WithIdempotentHintAnnotation(true),
			mcp.WithOpenWorldHintAnnotation(true),
			mcp.WithString("slug",
				mcp.Required(),
				mcp.Description("Activity slug"),
			),
			mcp.WithBoolean("include_log_backlog",
				mcp.Description("Include the server-owned rolling log_backlog (newest-first, up to 1000 lines) for log-template activities. Omitted by default."),
			),
		),
		func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return handleGetActivity(ctx, req, api)
		},
	)

	// list_activities (enhanced, replaces generated version)
	s.AddTool(
		mcp.NewTool("list_activities",
			mcp.WithDescription("List the account's Live Activities, optionally filtered by state (ongoing, ended, preempted) or source (a slug prefix: grafana matches grafana-... and grafana_... slugs). summary=true returns one compact row per activity (slug, name, state, priority, age, template), the cheap way to find a slug; without it each activity comes back as its full stored JSON. Use get_activity for one activity's full content, and bulk_end_activities to end everything a filter matches. It walks every page itself, up to about 2000 activities (a note says when it stopped there), and limit caps the rows returned. Sends nothing to the devices."),
			mcp.WithReadOnlyHintAnnotation(true),
			mcp.WithDestructiveHintAnnotation(false),
			mcp.WithIdempotentHintAnnotation(true),
			mcp.WithOpenWorldHintAnnotation(true),
			mcp.WithString("state",
				mcp.Description("Filter by activity state"),
				mcp.Enum(stateOngoing, stateEnded, statePreempted),
			),
			mcp.WithString("source",
				mcp.Description("Filter by source (matches slug prefix, e.g. \"grafana\" matches slugs starting with \"grafana-\" or \"grafana_\")"),
			),
			mcp.WithBoolean("summary",
				mcp.Description("Return compact summary instead of full JSON (slug, name, state, priority, age, template)"),
			),
			mcp.WithNumber("limit",
				mcp.Description("Maximum number of activities to return"),
			),
		),
		func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return handleListActivities(ctx, req, api)
		},
	)

	// bulk_end_activities
	s.AddTool(
		mcp.NewTool("bulk_end_activities",
			mcp.WithDescription("End every activity that matches the filters, for example the cards a crashed job left running. At least one filter is required: state (ongoing or preempted), source (a slug prefix before - or _) or slug_prefix. Without confirm=true it is a dry run that changes nothing and returns how many would end and up to 10 of their slugs; show that to the user, then call again with confirm=true. Each match is ended the way end_activity does it (stored content kept, reason as the final state text, the end pushed to every device); activities already ended are skipped and nothing is deleted. For one known slug use end_activity. Returns the slugs ended and any that failed."),
			// Ends Live Activities across sources in one call, so clients
			// should ask first; a repeat ends whatever matches by then.
			mcp.WithDestructiveHintAnnotation(true),
			mcp.WithIdempotentHintAnnotation(false),
			mcp.WithOpenWorldHintAnnotation(true),
			mcp.WithString("state",
				mcp.Description("Filter by current state. \"ended\" is omitted because already-ended activities are skipped, making it a no-op filter."),
				mcp.Enum(stateOngoing, statePreempted),
			),
			mcp.WithString("source",
				mcp.Description("Filter by source (slug prefix match, e.g. \"grafana\")"),
			),
			mcp.WithString("slug_prefix",
				mcp.Description("Filter by explicit slug prefix"),
			),
			mcp.WithString("reason",
				mcp.Description("Reason text for all ended activities (default: \"Ended in bulk\"); checklist, queue and code cards get the server's own final state instead"),
			),
			mcp.WithBoolean("confirm",
				mcp.Description("Must be true to actually end matching activities. When false (default), returns a dry-run preview of how many activities would be ended."),
			),
		),
		func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return handleBulkEndActivities(ctx, req, api)
		},
	)
}

// wait_for_answer's minimum spacing between polls and its wait bounds,
// mirrored in the tool's timeout_seconds description. Each poll is a server
// long-poll (?wait=), so it normally returns only when the answer lands or its
// hold runs out; the spacing applies when one comes back pending early (a
// server that predates ?wait=, a 429 over the concurrent-wait cap, or a read
// without ?wait= because this process holds all its long-polls). Every
// poll spends the caller's API rate budget, so a tighter interval buys
// nothing. A variable only so tests can shrink it; nothing writes it at runtime.
var answerPollInterval = 2 * time.Second

const (
	answerWaitDefault = 120
	answerWaitMax     = 600

	// answerLongPollMax is the server-side hold asked for per poll. The server
	// allows 25s; 20 leaves margin under the 30s client and gateway timeouts.
	answerLongPollMax = client.MaxWaitSeconds

	// answerKeepaliveInterval spaces the logging-notification keepalives sent
	// for clients that asked for no progress. Cloudflare cuts a byteless origin
	// response at about 100s, so 30s fits three keepalives inside that window
	// without flooding the client's log.
	answerKeepaliveInterval = 30 * time.Second

	// answerPollFailureBudget is how many consecutive transient poll failures
	// (no response, 429, 5xx) the wait rides out before giving up. A hard miss
	// (404, 401) aborts on the spot - retrying cannot change it.
	answerPollFailureBudget = 3
)

// waitOutcome is wait_for_answer's result. Answered is false when the wait
// finished without a recorded answer - the timeout passed, or the activity
// ended first - and Reason then says which. Both are normal outcomes of a
// waiting tool, not tool errors.
type waitOutcome struct {
	State    string          `json:"state,omitempty"`
	Answered bool            `json:"answered"`
	Answer   json.RawMessage `json:"answer,omitempty"`
	Reason   string          `json:"reason,omitempty"`
}

// checklistItem is one checklist row as wait_for_answer reports it.
type checklistItem struct {
	ID      string `json:"id"`
	Label   string `json:"label"`
	Checked bool   `json:"checked"`
}

// checklistOutcome is wait_for_answer's result on a checklist. Changed is
// false when the wait ran out, or the activity ended, with the items as the
// first read (or seen_checked) had them.
type checklistOutcome struct {
	State   string          `json:"state"`
	Changed bool            `json:"changed"`
	Checked int             `json:"checked"`
	Total   int             `json:"total"`
	Items   []checklistItem `json:"items"`
	Reason  string          `json:"reason,omitempty"`
}

func newChecklistOutcome(state string, changed bool, items []checklistItem) checklistOutcome {
	return checklistOutcome{State: state, Changed: changed, Checked: len(checkedIDs(items)), Total: len(items), Items: items}
}

// checkedIDs returns the ids of the checked items, sorted.
func checkedIDs(items []checklistItem) []string {
	var ids []string
	for _, it := range items {
		if it.Checked {
			ids = append(ids, it.ID)
		}
	}
	slices.Sort(ids)
	return ids
}

// waitResult wraps a waitOutcome or checklistOutcome as a successful tool result.
func waitResult(o any) *mcp.CallToolResult {
	data, err := json.Marshal(o)
	if err != nil {
		return mcp.NewToolResultError(fmt.Sprintf("encoding wait outcome: %v", err))
	}
	return mcp.NewToolResultText(string(data))
}

// transientPollFailure reports whether a failed poll is worth retrying: no
// response at all (status 0), a 429, or a 5xx can clear on the next tick,
// while any other status stays wrong however long the wait.
func transientPollFailure(status int) bool {
	return status == 0 || status == http.StatusTooManyRequests || status >= http.StatusInternalServerError
}

// answerProgress returns a per-tick reporter for the poll loop. Nothing else
// streams while a wait tool sleeps between polls, and both the gateway and
// Cloudflare cut a response that stays byteless for too long, so something has
// to flow - mcp-go upgrades the streamable-HTTP response to SSE as soon as the
// server sends any notification. With a progressToken in the request the
// reporter sends a progress frame every tick; without one it sends an
// info-level notifications/message keepalive on entry and then every 30s or
// so. The keepalive goes through the generic notification path on purpose:
// SendLogMessageToClient drops anything below the session's minimum level,
// which defaults to error, and a dropped keepalive keeps nothing alive. Send
// failures never abort the wait, and without a server in ctx (tests, direct
// calls) the reporter is a no-op.
func answerProgress(ctx context.Context, req mcp.CallToolRequest, tool, waitingFor, target string, total float64) func(elapsed float64) {
	srv := mcpserver.ServerFromContext(ctx)
	if srv == nil {
		return func(float64) {}
	}
	if req.Params.Meta != nil && req.Params.Meta.ProgressToken != nil {
		token := req.Params.Meta.ProgressToken
		return func(elapsed float64) {
			_ = srv.SendNotificationToClient(ctx, string(mcp.MethodNotificationProgress), map[string]any{
				"progressToken": token,
				"progress":      elapsed,
				"total":         total,
				"message":       fmt.Sprintf("waiting for %s on %s (%.0fs of %.0fs)", waitingFor, target, elapsed, total),
			})
		}
	}
	keepalive := func(elapsed float64) {
		_ = srv.SendNotificationToClient(ctx, string(mcp.MethodNotificationMessage), map[string]any{
			"level":  "info",
			"logger": tool,
			"data":   fmt.Sprintf("still waiting for %s on %s (%.0fs of %.0fs)", waitingFor, target, elapsed, total),
		})
	}
	keepalive(0)
	last := time.Now()
	// Only the poll loop's goroutine calls the reporter, so the plain last
	// variable needs no lock.
	return func(elapsed float64) {
		if time.Since(last) < answerKeepaliveInterval {
			return
		}
		last = time.Now()
		keepalive(elapsed)
	}
}

// notificationIDArg reads a positive notification_id argument. JSON numbers
// arrive as float64, so a fractional or out-of-range value is rejected rather
// than truncated into a different id.
func notificationIDArg(req mcp.CallToolRequest) (int64, error) {
	v := req.GetFloat("notification_id", 0)
	if v < 1 || v != math.Trunc(v) || v > 1<<53 {
		return 0, fmt.Errorf("notification_id must be a positive integer")
	}
	return int64(v), nil
}

// longPollSeconds is the server-side hold for the next poll: the rest of the
// wait, capped at answerLongPollMax, and at least 1.
func longPollSeconds(deadline time.Time) int {
	return max(1, min(answerLongPollMax, int(time.Until(deadline)/time.Second)))
}

// waitJudge decodes one poll of wait_for_answer. A non-nil result ends the
// wait; state is kept for the timeout result.
type waitJudge func(raw json.RawMessage) (state string, result *mcp.CallToolResult)

// judgeNotificationAnswer ends the wait once the notification is answered.
func judgeNotificationAnswer(target string) waitJudge {
	return func(raw json.RawMessage) (string, *mcp.CallToolResult) {
		var out struct {
			Status string `json:"status"`
		}
		if err := json.Unmarshal(raw, &out); err != nil {
			return "", mcp.NewToolResultError(fmt.Sprintf("decode answer of %s: %v", target, err))
		}
		if out.Status == "answered" {
			return out.Status, waitResult(waitOutcome{State: out.Status, Answered: true, Answer: raw})
		}
		return out.Status, nil
	}
}

// judgeApprovalAnswer ends the wait once the approval activity records an
// answer, or ends without one.
func judgeApprovalAnswer(slug string) waitJudge {
	return func(raw json.RawMessage) (string, *mcp.CallToolResult) {
		var out struct {
			State   string `json:"state"`
			Content struct {
				Template string          `json:"template"`
				Answer   json.RawMessage `json:"answer"`
			} `json:"content"`
		}
		if err := json.Unmarshal(raw, &out); err != nil {
			return "", mcp.NewToolResultError(fmt.Sprintf("decode activity %s: %v", slug, err))
		}
		// No template means the activity was created without content and
		// can never record an answer - fail now, like a non-approval
		// template, instead of polling out the timeout.
		if out.Content.Template == "" {
			return "", mcp.NewToolResultError(fmt.Sprintf("activity %s has no content yet - it needs approval or checklist content before there is anything to wait for", slug))
		}
		if out.Content.Template != tmplApproval {
			return "", mcp.NewToolResultError(fmt.Sprintf("activity %s is template %q, not approval or checklist", slug, out.Content.Template))
		}
		if answer := string(out.Content.Answer); answer != "" && answer != "null" {
			return out.State, waitResult(waitOutcome{State: out.State, Answered: true, Answer: out.Content.Answer})
		}
		// Ended without an answer is final: a producer-webhook option was
		// tapped (invisible here) or something ended the activity
		// externally. Preempted is not - the server promotes preempted
		// activities back to ongoing and answers only land while ongoing -
		// so the wait rides it out.
		if out.State == stateEnded {
			return out.State, waitResult(waitOutcome{State: out.State, Answered: false,
				Reason: "the activity ended with no recorded answer (a producer-webhook option was tapped, or it was ended externally)"})
		}
		return out.State, nil
	}
}

// judgeActivityAnswer ends the wait on an approval's answer
// (judgeApprovalAnswer) or on a checklist that moved: its first read is the
// baseline, and the wait ends once the items differ from it, once the
// activity ends, or at once when seen (the checked ids the caller last saw,
// nil when not given) differs from the first read's. The first read's
// template fixes the result shape: a slug restarted mid-wait as the other
// kind is an error, not a switch. timedOut reports the last checklist read,
// or the approval's no-answer result.
func judgeActivityAnswer(slug string, seen []string) (judge waitJudge, timedOut func(state string, timeout float64) *mcp.CallToolResult) {
	approval := judgeApprovalAnswer(slug)
	var base []checklistItem
	haveBase := false
	first, haveFirst := "", false
	judge = func(raw json.RawMessage) (string, *mcp.CallToolResult) {
		var head struct {
			Content struct {
				Template string `json:"template"`
			} `json:"content"`
		}
		decodeErr := json.Unmarshal(raw, &head)
		if !haveFirst {
			first, haveFirst = head.Content.Template, true
		}
		if decodeErr == nil && (head.Content.Template == tmplChecklist) != (first == tmplChecklist) {
			return "", mcp.NewToolResultError(fmt.Sprintf("activity %s changed from template %q to %q while waiting", slug, first, head.Content.Template))
		}
		// Anything but a checklist, including a body that does not decode,
		// takes the approval path unchanged.
		if decodeErr != nil || head.Content.Template != tmplChecklist {
			if seen != nil && head.Content.Template == tmplApproval {
				return "", mcp.NewToolResultError("seen_checked only applies to a checklist")
			}
			return approval(raw)
		}
		var out struct {
			State   string `json:"state"`
			Content struct {
				Items []checklistItem `json:"items"`
			} `json:"content"`
		}
		if err := json.Unmarshal(raw, &out); err != nil {
			return "", mcp.NewToolResultError(fmt.Sprintf("decode activity %s: %v", slug, err))
		}
		items := out.Content.Items
		var changed bool
		if !haveBase {
			haveBase, base = true, items
			changed = seen != nil && !slices.Equal(checkedIDs(items), seen)
		} else {
			changed = !slices.Equal(items, base)
		}
		// A fully checked list is still open: the server ends it a few
		// seconds later, and that end is what the next poll returns on.
		// With auto_end false no end comes; the wait runs to an untick,
		// the producer's end or timeout_seconds.
		if !changed && out.State != stateEnded {
			return out.State, nil
		}
		o := newChecklistOutcome(out.State, changed, items)
		if !changed {
			o.Reason = "the checklist ended with its items unchanged"
		}
		return out.State, waitResult(o)
	}
	timedOut = func(state string, timeout float64) *mcp.CallToolResult {
		if !haveBase {
			return noAnswerResult(state, timeout)
		}
		o := newChecklistOutcome(state, false, base)
		o.Reason = fmt.Sprintf("no change within %.0fs", timeout)
		return waitResult(o)
	}
	return judge, timedOut
}

// noAnswerResult is the timeout result of an approval or notification wait.
func noAnswerResult(state string, timeout float64) *mcp.CallToolResult {
	return waitResult(waitOutcome{State: state, Answered: false,
		Reason: fmt.Sprintf("no answer within %.0fs", timeout)})
}

// seenCheckedArg reads seen_checked: nil when omitted, otherwise the ids
// trimmed, without blanks and duplicates, sorted, so they compare as a set.
func seenCheckedArg(req mcp.CallToolRequest) ([]string, error) {
	if _, ok := req.GetArguments()["seen_checked"]; !ok {
		return nil, nil
	}
	ids, err := req.RequireStringSlice("seen_checked")
	if err != nil {
		return nil, fmt.Errorf("seen_checked must be an array of item ids ([] when none were checked): %w", err)
	}
	seen := make([]string, 0, len(ids))
	for _, id := range ids {
		if id = strings.TrimSpace(id); id != "" {
			seen = append(seen, id)
		}
	}
	slices.Sort(seen)
	return slices.Compact(seen), nil
}

// handleWaitForAnswer long-polls until the server records the answer: the
// tapped option in an approval activity's content.answer (slug), or the
// tapped action of a notification (notification_id). Url-less options and
// actions carry a server-signed answer URL, so for a producer with no webhook
// endpoint of its own this loop is the whole outcome API. On a checklist
// (slug) it waits for the next tick instead.
func handleWaitForAnswer(ctx context.Context, req mcp.CallToolRequest, api *client.APIClient) (*mcp.CallToolResult, error) {
	slug := req.GetString("slug", "")
	_, hasNotification := req.GetArguments()["notification_id"]
	if (slug == "") == !hasNotification {
		return mcp.NewToolResultError("pass exactly one of slug or notification_id"), nil
	}
	seen, err := seenCheckedArg(req)
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	var (
		target     string
		fetch      func(wait int) (json.RawMessage, int, error)
		judge      waitJudge
		timedOut   = noAnswerResult
		plainFirst bool
	)
	if hasNotification {
		if seen != nil {
			return mcp.NewToolResultError("seen_checked only applies to a checklist"), nil
		}
		id, err := notificationIDArg(req)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		target = fmt.Sprintf("notification %d", id)
		fetch = func(wait int) (json.RawMessage, int, error) { return api.GetNotificationAnswer(ctx, id, wait) }
		judge = judgeNotificationAnswer(target)
	} else {
		// A malformed slug can never fetch anything - reject it here instead
		// of letting the client-side check surface as status 0 and eat the
		// transient-failure budget.
		if err := client.ValidateSlug(slug); err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		target = "activity " + slug
		fetch = func(wait int) (json.RawMessage, int, error) { return api.WaitActivity(ctx, slug, wait) }
		judge, timedOut = judgeActivityAnswer(slug, seen)
		// A long-poll on an open checklist returns only after a tick, which
		// would then become the baseline the wait compares against. The
		// template is unknown before the first read, so an unanswered
		// approval pays this one plain GET too.
		plainFirst = true
	}
	return runWait(ctx, req, "wait_for_answer", "an answer", target, plainFirst, fetch, judge, timedOut), nil
}

// runWait is the poll loop behind the wait tools: fetch long-polls the
// target until judge ends the wait, timeout_seconds passes (timedOut builds
// that result from the last state seen), or the context is canceled.
// waitingFor names what it waits for in progress and cancel messages. With
// plainFirst the reads are plain GETs until one succeeds, and the first
// long-poll follows that one without the poll spacing.
func runWait(ctx context.Context, req mcp.CallToolRequest, tool, waitingFor, target string, plainFirst bool,
	fetch func(wait int) (json.RawMessage, int, error), judge waitJudge,
	timedOut func(state string, timeout float64) *mcp.CallToolResult,
) *mcp.CallToolResult {
	timeout := req.GetFloat("timeout_seconds", answerWaitDefault)
	if timeout <= 0 {
		timeout = answerWaitDefault
	}
	timeout = min(timeout, answerWaitMax)
	start := time.Now()
	deadline := start.Add(time.Duration(timeout * float64(time.Second)))
	report := answerProgress(ctx, req, tool, waitingFor, target, timeout)

	failures := 0
	lastState := ""
	for {
		pollStart := time.Now()
		hold := longPollSeconds(deadline)
		if plainFirst {
			hold = 0
		}
		raw, status, err := fetch(hold)
		switch {
		case err != nil && ctx.Err() != nil:
			return mcp.NewToolResultError("cancelled while waiting for " + waitingFor)
		case err != nil:
			failures++
			if !transientPollFailure(status) || failures >= answerPollFailureBudget {
				return mcp.NewToolResultError(fmt.Sprintf("get %s: %v", target, err))
			}
		default:
			failures = 0
			state, result := judge(raw)
			if result != nil {
				return result
			}
			lastState = state
		}
		elapsed := time.Since(start)
		if time.Now().After(deadline) {
			return timedOut(lastState, timeout)
		}
		report(elapsed.Seconds())
		if plainFirst && err == nil {
			plainFirst = false
			continue
		}
		// A long-poll that held its full hold goes straight into the next one;
		// only an early pending reply waits out the rest of the poll interval.
		select {
		case <-ctx.Done():
			return mcp.NewToolResultError("cancelled while waiting for " + waitingFor)
		case <-time.After(answerPollInterval - time.Since(pollStart)):
		}
	}
}

// handleRunSelfTest runs the check kind names. An unknown kind sends nothing.
func handleRunSelfTest(ctx context.Context, req mcp.CallToolRequest, api *client.APIClient) (*mcp.CallToolResult, error) {
	kind, err := req.RequireString("kind")
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	switch kind {
	case selfTestNotification:
		return selfTestSendNotification(ctx, req, api)
	case selfTestActivity:
		return selfTestActivityLifecycle(ctx, req, api)
	case selfTestEmail:
		return selfTestSendEmail(ctx, req, api)
	}
	return mcp.NewToolResultError(fmt.Sprintf("unknown kind %q: use one of %s", kind, strings.Join(selfTestKinds, ", "))), nil
}

// selfTestActivityLifecycle runs a throwaway activity through create, ongoing,
// a state check, ended, a second check and (with cleanup) delete.
func selfTestActivityLifecycle(ctx context.Context, req mcp.CallToolRequest, api *client.APIClient) (*mcp.CallToolResult, error) {
	slug, err := req.RequireString("slug")
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	name, err := req.RequireString("name")
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}

	tmpl := req.GetString("template", defaultTemplate)
	cleanup := req.GetBool("cleanup", true)
	tapURL := req.GetString("tap_action_url", "")

	var steps []string
	failed := false

	// Step 1: Create activity
	_, err = api.CreateActivity(ctx, client.CreateActivityInput{
		Slug: slug,
		Name: name,
	})
	if err != nil {
		return mcp.NewToolResultError(fmt.Sprintf("Step 1 (create): %v", err)), nil
	}
	steps = append(steps, "1. Created activity: OK")

	// Step 2: Update to ongoing
	ongoingContent := buildTestContent(tmpl, 0.5, "Testing...", tapURL)
	if _, err = api.UpdateActivity(ctx, slug, client.UpdateActivityInput{
		State:   stateOngoing,
		Content: ongoingContent,
	}); err != nil {
		steps = append(steps, fmt.Sprintf("2. Update %s: FAIL (%v)", stateOngoing, err))
		steps = append(steps, cleanupAfterFailure(ctx, api, slug, cleanup))
		return mcp.NewToolResultError(strings.Join(steps, "\n")), nil
	}
	steps = append(steps, fmt.Sprintf("2. Updated to %s: OK", stateOngoing))

	// Step 3: Verify ongoing
	line, ok := verifyActivityState(ctx, api, slug, stateOngoing, 3)
	steps = append(steps, line)
	failed = failed || !ok

	// Step 4: Update to ended
	endedContent := buildTestContent(tmpl, 1.0, "Done", tapURL)
	if _, err = api.UpdateActivity(ctx, slug, client.UpdateActivityInput{
		State:   stateEnded,
		Content: endedContent,
	}); err != nil {
		steps = append(steps, fmt.Sprintf("4. Update %s: FAIL (%v)", stateEnded, err))
		steps = append(steps, cleanupAfterFailure(ctx, api, slug, cleanup))
		return mcp.NewToolResultError(strings.Join(steps, "\n")), nil
	}
	steps = append(steps, fmt.Sprintf("4. Updated to %s: OK", stateEnded))

	// Step 5: Verify ended
	line, ok = verifyActivityState(ctx, api, slug, stateEnded, 5)
	steps = append(steps, line)
	failed = failed || !ok

	// Step 6: Cleanup
	if cleanup {
		if err = api.DeleteActivity(ctx, slug); err != nil {
			steps = append(steps, fmt.Sprintf("6. Cleanup: FAIL (%v)", err))
			failed = true
		} else {
			steps = append(steps, "6. Cleanup (deleted): OK")
		}
	} else {
		steps = append(steps, "6. Cleanup: skipped (cleanup=false)")
	}

	out := strings.Join(steps, "\n")
	if failed {
		return mcp.NewToolResultError(out), nil
	}
	return mcp.NewToolResultText(out), nil
}

// cleanupAfterFailure best-effort-deletes the activity the lifecycle test created
// when a mid-run update fails, so a transient PATCH error doesn't orphan the
// activity (which would also block re-running the test with the same unique slug).
// Returns a step line describing what it did. No-op when cleanup is disabled.
func cleanupAfterFailure(ctx context.Context, api *client.APIClient, slug string, cleanup bool) string {
	if !cleanup {
		return "   Cleanup: skipped (cleanup=false); activity left in place"
	}
	if err := api.DeleteActivity(ctx, slug); err != nil {
		return fmt.Sprintf("   Cleanup: FAIL (%v); activity may be orphaned", err)
	}
	return "   Cleanup: deleted the created activity"
}

// verifyActivityState fetches the activity and confirms its state equals want,
// returning a numbered step line and whether the check passed. A false result
// (fetch error, parse error, or state mismatch) tells the caller to report the
// lifecycle as an MCP error rather than burying a failure in a success result.
func verifyActivityState(ctx context.Context, api *client.APIClient, slug, want string, step int) (string, bool) {
	raw, _, err := api.GetActivity(ctx, slug)
	if err != nil {
		return fmt.Sprintf("%d. Verify %s: FAIL (%v)", step, want, err), false
	}
	var activity map[string]any
	if err := json.Unmarshal(raw, &activity); err != nil {
		return fmt.Sprintf("%d. Verify %s: FAIL (parsing activity: %v)", step, want, err), false
	}
	got, _ := activity["state"].(string)
	if got == want {
		return fmt.Sprintf("%d. Verified state=%s: OK", step, want), true
	}
	return fmt.Sprintf("%d. Verify %s: expected %s, got %s", step, want, want, got), false
}

// testContentBuilder fills in the template-specific half of a lifecycle test
// content object. The shared fields are already set when it runs.
type testContentBuilder func(content map[string]any, progress float64, state, tapURL string)

// testContentBuilders is the one place a lifecycle template is defined: what it
// sends, and (through lifecycleTemplates) that the tool offers it at all.
var testContentBuilders = map[string]testContentBuilder{
	// generic needs nothing past the shared fields; the entry is what puts it
	// in the enum.
	tmplGeneric: func(map[string]any, float64, string, string) {},
	tmplSteps: func(content map[string]any, _ float64, _, _ string) {
		content["current_step"] = 1
		content["total_steps"] = 2
	},
	tmplAlert: func(content map[string]any, _ float64, _, _ string) {
		content["severity"] = "info"
	},
	tmplGauge: func(content map[string]any, progress float64, _, _ string) {
		content["value"] = progress * 100
		content["min_value"] = 0
		content["max_value"] = 100
		content["unit"] = "%"
	},
	// countdown requires an end_date; the server resolves a duration string
	// into start/end dates, so this satisfies validation on both PATCHes.
	tmplCountdown: func(content map[string]any, _ float64, _, _ string) {
		content["duration"] = "5m"
	},
	// timeline value must be a labeled map ({key: number}), not a scalar -
	// the server rejects a bare number for this template.
	tmplTimeline: func(content map[string]any, progress float64, _, _ string) {
		content["value"] = map[string]any{"Value": progress * 100}
	},
	// board requires 1-4 tiles; tile values are strings (not numeric),
	// replaced wholesale on every update.
	tmplBoard: func(content map[string]any, progress float64, state, _ string) {
		content["tiles"] = []map[string]any{
			{"label": "Progress", "value": fmt.Sprintf("%d%%", int(progress*100)), "trend": "up"},
			{"label": "Status", "value": state, "icon": "checkmark.circle"},
		}
	},
	// log requires 1-20 lines, newest-first; each line needs text, replaced
	// wholesale on every update.
	tmplLog: func(content map[string]any, _ float64, state, _ string) {
		content["lines"] = []map[string]any{
			{"text": state, "level": "info"},
			{"text": "Lifecycle test started", "level": "info"},
		}
	},
	// media ticks on device only while playing; the ended frame is stopped
	// so the card freezes at the end of the track. The playhead follows the
	// lifecycle progress against a fixed duration, and the one control is
	// the play_pause toggle: http(s) control URLs are silent webhooks with
	// no foreground option, so the tap URL doubles as the toggle target
	// when the caller gave one.
	tmplMedia: func(content map[string]any, progress float64, _, tapURL string) {
		const duration = 240
		playback := "playing"
		if progress >= 1 {
			playback = "stopped"
		}
		toggle := tapURL
		if toggle == "" {
			toggle = placeholderToggleURL
		}
		content["media_title"] = "Lifecycle test track"
		content["subtitle"] = "pushward-mcp"
		content["playback_state"] = playback
		content["position_seconds"] = progress * duration
		content["duration_seconds"] = duration
		content["controls"] = map[string]any{
			"play_pause": map[string]any{"url": toggle},
		}
	},
	// approval requires 2-4 options. The tap URL (when given) makes both
	// options producer webhooks; without one the options are sent url-less,
	// which exercises the server's signed answer-URL fill - the tap is then
	// recorded in content.answer (see wait_for_answer).
	tmplApproval: func(content map[string]any, _ float64, _, tapURL string) {
		options := []map[string]any{
			{"id": "approve", "title": "Approve", "style": "primary"},
			{"id": "deny", "title": "Deny"},
		}
		if tapURL != "" {
			for _, opt := range options {
				opt["url"] = tapURL
			}
		}
		content["options"] = options
		content["source"] = "pushward-mcp"
	},
	// checklist requires 1-8 items. The ongoing frame leaves one unticked:
	// a fully ticked list ends itself a few seconds later, which would race
	// the ongoing check. The server fills progress and state from the ticks.
	tmplChecklist: func(content map[string]any, progress float64, _, _ string) {
		content["items"] = []map[string]any{
			{"id": "started", "label": "Lifecycle test started", "checked": true},
			{"id": "ended", "label": "Lifecycle test ended", "checked": progress >= 1},
		}
	},
	// code requires the code itself; the server fills progress and state
	// (the code) and replaces the shared ones sent here.
	tmplCode: func(content map[string]any, _ float64, _, _ string) {
		content["code"] = "PW-4821"
	},
	// queue requires 1-8 rows. Like the checklist, the ongoing frame keeps a
	// row open: an all-done queue ends itself a few seconds later, which would
	// race the ongoing check. The server fills progress and state from the rows.
	tmplQueue: func(content map[string]any, progress float64, _, _ string) {
		last := map[string]any{"label": "Lifecycle test ended", "status": "active", "progress": progress}
		if progress >= 1 {
			last = map[string]any{"label": "Lifecycle test ended", "status": "done"}
		}
		content["rows"] = []map[string]any{
			{"label": "Lifecycle test started", "status": "done"},
			last,
		}
	},
}

func buildTestContent(tmpl string, progress float64, state, tapURL string) json.RawMessage {
	content := map[string]any{
		"template":     tmpl,
		"progress":     progress,
		"state":        state,
		"icon":         "checkmark.circle",
		"accent_color": "blue",
	}

	// An unknown template still produces the shared fields and lets the server
	// reject it, which is what the switch this replaced did.
	if build, ok := testContentBuilders[tmpl]; ok {
		build(content, progress, state, tapURL)
	}

	if tapURL != "" {
		content["tap_action"] = map[string]any{"url": tapURL}
	}

	data, _ := json.Marshal(content)
	return data
}

// selfTestSendNotification sends one test notification, inbox only unless
// push is true.
func selfTestSendNotification(ctx context.Context, req mcp.CallToolRequest, api *client.APIClient) (*mcp.CallToolResult, error) {
	title, err := req.RequireString("title")
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	body, err := req.RequireString("body")
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	push := req.GetBool("push", false)

	raw, err := api.CreateNotification(ctx, client.CreateNotificationInput{
		Title:  title,
		Body:   body,
		Source: "pushward-mcp",
		Push:   &push,
	})
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	return mcp.NewToolResultText(string(raw)), nil
}

// selfTestSendEmail sends one plain-text test email.
func selfTestSendEmail(ctx context.Context, req mcp.CallToolRequest, api *client.APIClient) (*mcp.CallToolResult, error) {
	to, err := req.RequireString("to")
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	subject := req.GetString("subject", "PushWard MCP test email")
	body := req.GetString("body", "This is a test email from the PushWard MCP server.")

	raw, err := api.SendEmail(ctx, client.SendEmailInput{
		To:       to,
		Subject:  subject,
		TextBody: body,
	})
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	return mcp.NewToolResultText(string(raw)), nil
}

func handleTestRelayProvider(ctx context.Context, req mcp.CallToolRequest, relay *client.RelayClient) (*mcp.CallToolResult, error) {
	provider, err := req.RequireString("provider")
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}

	payload, ok := testPayloads[provider]
	if !ok {
		return mcp.NewToolResultError(fmt.Sprintf("no test payload defined for provider: %s", provider)), nil
	}

	raw, err := relay.PostWebhook(ctx, provider, payload, nil)
	if err != nil {
		return mcp.NewToolResultError(fmt.Sprintf("relay %s: %v", provider, err)), nil
	}
	return mcp.NewToolResultText(fmt.Sprintf("relay %s: %s", provider, string(raw))), nil
}

func handleRelayUniversal(ctx context.Context, req mcp.CallToolRequest, relay *client.RelayClient) (*mcp.CallToolResult, error) {
	payloadStr, err := req.RequireString("payload_json")
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	if !isJSONObject(payloadStr) {
		return mcp.NewToolResultError("payload_json must be a JSON object"), nil
	}
	raw, err := relay.PostRoot(ctx, json.RawMessage(payloadStr), relayRootQuery(req))
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	return mcp.NewToolResultText(string(raw)), nil
}

// ---------- end_activity ----------

func handleEndActivity(ctx context.Context, req mcp.CallToolRequest, api *client.APIClient) (*mcp.CallToolResult, error) {
	slug, err := req.RequireString("slug")
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}

	reason := req.GetString("reason", "Ended manually")
	contentOverride := req.GetString("content_json", "")

	// Fetch current activity
	raw, _, err := api.GetActivity(ctx, slug)
	if err != nil {
		return mcp.NewToolResultError(fmt.Sprintf("fetching activity %q: %v", slug, err)), nil
	}

	var activity map[string]any
	if err := json.Unmarshal(raw, &activity); err != nil {
		return mcp.NewToolResultError(fmt.Sprintf("parsing activity: %v", err)), nil
	}

	// Check if already ended
	if state, _ := activity["state"].(string); state == stateEnded {
		return mcp.NewToolResultText(fmt.Sprintf("Activity %q is already %s", slug, stateEnded)), nil
	}

	// Build content
	var content json.RawMessage
	if contentOverride != "" {
		if !isJSONObject(contentOverride) {
			return mcp.NewToolResultError("content_json must be a JSON object"), nil
		}
		content = json.RawMessage(contentOverride)
	} else {
		content = buildEndContent(activity, reason)
	}

	// End the activity
	_, err = api.UpdateActivity(ctx, slug, client.UpdateActivityInput{
		State:   stateEnded,
		Content: content,
	})
	if err != nil {
		return mcp.NewToolResultError(fmt.Sprintf("ending activity %q: %v", slug, err)), nil
	}

	return mcp.NewToolResultText(fmt.Sprintf("Ended activity %q: %s", slug, reason)), nil
}

// buildEndContent preserves the activity's existing content and sets the state
// text to the given reason. Returns a shallow-cloned content map to avoid
// mutating the source data.
func buildEndContent(activity map[string]any, reason string) json.RawMessage {
	orig, _ := activity["content"].(map[string]any)
	contentMap := make(map[string]any, len(orig)+1)
	for k, v := range orig {
		contentMap[k] = v
	}
	if _, ok := contentMap["template"]; !ok {
		contentMap["template"] = defaultTemplate
	}
	// Re-sent items would set every checked from this read and undo a tick
	// that lands before the PATCH; left out, the server keeps the stored ones.
	switch contentMap["template"] {
	case tmplChecklist:
		delete(contentMap, "items")
	case tmplCode:
		// live_progress is the server's fill on a code card; sent back, it
		// reads as the caller's and the end is a 422.
		delete(contentMap, "live_progress")
	}
	contentMap["state"] = reason
	data, _ := json.Marshal(contentMap)
	return data
}

// ---------- get_activity (enhanced) ----------

func handleGetActivity(ctx context.Context, req mcp.CallToolRequest, api *client.APIClient) (*mcp.CallToolResult, error) {
	slug, err := req.RequireString("slug")
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}

	var includes []string
	if req.GetBool("include_log_backlog", false) {
		includes = append(includes, "log_backlog")
	}

	raw, _, err := api.GetActivity(ctx, slug, includes...)
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	return mcp.NewToolResultText(string(raw)), nil
}

// ---------- list_activities (enhanced) ----------

func handleListActivities(ctx context.Context, req mcp.CallToolRequest, api *client.APIClient) (*mcp.CallToolResult, error) {
	raw, err := api.ListAllActivities(ctx)
	truncated := errors.Is(err, client.ErrListActivitiesTruncated)
	if err != nil && !truncated {
		return mcp.NewToolResultError(err.Error()), nil
	}

	stateFilter := req.GetString("state", "")
	sourceFilter := req.GetString("source", "")
	summary := req.GetBool("summary", false)
	limit := max(int(req.GetFloat("limit", 0)), 0)

	// No filters and no summary - return raw response (backwards compat)
	if stateFilter == "" && sourceFilter == "" && !summary && limit == 0 {
		return mcp.NewToolResultText(withTruncationNote(string(raw), truncated)), nil
	}

	var activities []map[string]any
	if err := json.Unmarshal(raw, &activities); err != nil {
		return mcp.NewToolResultError(fmt.Sprintf("parsing activities: %v", err)), nil
	}

	filtered := filterActivities(activities, stateFilter, sourceFilter, "")
	if limit > 0 && len(filtered) > limit {
		filtered = filtered[:limit]
	}

	if summary {
		return mcp.NewToolResultText(withTruncationNote(formatSummary(filtered), truncated)), nil
	}

	// Marshal a non-nil empty slice as "[]" rather than the literal "null" a nil
	// slice produces, so a no-match filter reads as an empty list, not missing data.
	if filtered == nil {
		filtered = []map[string]any{}
	}
	out, _ := json.MarshalIndent(filtered, "", "  ")
	return mcp.NewToolResultText(withTruncationNote(string(out), truncated)), nil
}

func withTruncationNote(body string, truncated bool) string {
	if truncated {
		return body + truncationNote
	}
	return body
}

func matchesSource(slug, source string) bool {
	prefix := source + "-"
	prefixUnderscore := source + "_"
	return strings.HasPrefix(slug, prefix) || strings.HasPrefix(slug, prefixUnderscore) || slug == source
}

func filterActivities(activities []map[string]any, state, source, slugPrefix string) []map[string]any {
	var result []map[string]any
	for _, a := range activities {
		if state != "" {
			if s, _ := a["state"].(string); s != state {
				continue
			}
		}
		slug, _ := a["slug"].(string)
		if source != "" && !matchesSource(slug, source) {
			continue
		}
		if slugPrefix != "" && !strings.HasPrefix(slug, slugPrefix) {
			continue
		}
		result = append(result, a)
	}
	return result
}

func formatSummary(activities []map[string]any) string {
	if len(activities) == 0 {
		return "No activities found"
	}

	type summaryEntry struct {
		Slug     string `json:"slug"`
		Name     string `json:"name"`
		State    string `json:"state"`
		Priority int    `json:"priority"`
		Age      string `json:"age"`
		Template string `json:"template"`
	}

	entries := make([]summaryEntry, 0, len(activities))
	for _, a := range activities {
		slug, _ := a["slug"].(string)
		name, _ := a["name"].(string)
		state, _ := a["state"].(string)
		priority, _ := a["priority"].(float64)

		tmpl := defaultTemplate
		if content, ok := a["content"].(map[string]any); ok {
			if t, ok := content["template"].(string); ok {
				tmpl = t
			}
		}

		age := "unknown"
		if createdStr, ok := a["created_at"].(string); ok {
			if created, err := time.Parse(time.RFC3339, createdStr); err == nil {
				age = formatDuration(time.Since(created))
			}
		}

		entries = append(entries, summaryEntry{
			Slug:     slug,
			Name:     name,
			State:    state,
			Priority: int(priority),
			Age:      age,
			Template: tmpl,
		})
	}

	out, _ := json.MarshalIndent(entries, "", "  ")
	return string(out)
}

func formatDuration(d time.Duration) string {
	// A future created_at (clock skew between client and server) yields a
	// negative age; clamp it so it renders as "0m" rather than "-1h -3m".
	if d < 0 {
		d = 0
	}
	d = d.Round(time.Second)
	days := int(d.Hours()) / 24
	hours := int(d.Hours()) % 24
	minutes := int(d.Minutes()) % 60

	switch {
	case days > 0:
		return fmt.Sprintf("%dd %dh", days, hours)
	case hours > 0:
		return fmt.Sprintf("%dh %dm", hours, minutes)
	default:
		return fmt.Sprintf("%dm", minutes)
	}
}

// ---------- bulk_end_activities ----------

func handleBulkEndActivities(ctx context.Context, req mcp.CallToolRequest, api *client.APIClient) (*mcp.CallToolResult, error) {
	stateFilter := req.GetString("state", "")
	sourceFilter := req.GetString("source", "")
	slugPrefix := req.GetString("slug_prefix", "")
	reason := req.GetString("reason", "Ended in bulk")
	confirm := req.GetBool("confirm", false)

	if stateFilter == "" && sourceFilter == "" && slugPrefix == "" {
		return mcp.NewToolResultError("at least one filter (state, source, or slug_prefix) is required"), nil
	}

	// Fetch all activities (walks pagination cursor internally)
	raw, err := api.ListAllActivities(ctx)
	truncated := errors.Is(err, client.ErrListActivitiesTruncated)
	if err != nil && !truncated {
		return mcp.NewToolResultError(fmt.Sprintf("listing activities: %v", err)), nil
	}

	var activities []map[string]any
	if err := json.Unmarshal(raw, &activities); err != nil {
		return mcp.NewToolResultError(fmt.Sprintf("parsing activities: %v", err)), nil
	}

	// Filter to matching non-ENDED activities
	candidates := filterActivities(activities, stateFilter, sourceFilter, slugPrefix)

	// Only end activities that aren't already ENDED
	var toEnd []map[string]any
	for _, a := range candidates {
		if s, _ := a["state"].(string); s != stateEnded {
			toEnd = append(toEnd, a)
		}
	}

	if len(toEnd) == 0 {
		return mcp.NewToolResultText(withTruncationNote("No matching activities to end", truncated)), nil
	}

	// Dry-run gate: refuse to act unless caller explicitly confirms.
	if !confirm {
		const sampleLimit = 10
		sample := make([]string, 0, sampleLimit)
		for i, a := range toEnd {
			if i >= sampleLimit {
				break
			}
			slug, _ := a["slug"].(string)
			sample = append(sample, slug)
		}
		more := ""
		if len(toEnd) > sampleLimit {
			more = fmt.Sprintf(" (+%d more)", len(toEnd)-sampleLimit)
		}
		body := fmt.Sprintf(
			"Dry run: %d activities match and would be ended.\nSample: %s%s\nRe-call with confirm=true to actually end them.",
			len(toEnd), strings.Join(sample, ", "), more,
		)
		return mcp.NewToolResultText(withTruncationNote(body, truncated)), nil
	}

	var ended []string
	var failed []string
	for _, a := range toEnd {
		// Stop early if the caller cancelled - don't keep firing PATCHes.
		if err := ctx.Err(); err != nil {
			failed = append(failed, fmt.Sprintf("(aborted after %d: %v)", len(ended), err))
			break
		}
		slug, _ := a["slug"].(string)
		content := buildEndContent(a, reason)

		_, err := api.UpdateActivity(ctx, slug, client.UpdateActivityInput{
			State:   stateEnded,
			Content: content,
		})
		if err != nil {
			failed = append(failed, fmt.Sprintf("%s (%v)", slug, err))
		} else {
			ended = append(ended, slug)
		}
	}

	var parts []string
	if len(ended) > 0 {
		parts = append(parts, fmt.Sprintf("Ended %d activities: %s", len(ended), strings.Join(ended, ", ")))
	}
	if len(failed) > 0 {
		parts = append(parts, fmt.Sprintf("Failed %d: %s", len(failed), strings.Join(failed, "; ")))
	}

	out := withTruncationNote(strings.Join(parts, "\n"), truncated)
	// Nothing ended but failures occurred (every PATCH failed or the caller
	// cancelled before the first success) - surface it as an MCP error so the
	// agent can detect total failure via IsError, mirroring the lifecycle tool,
	// instead of having to parse the text.
	if len(ended) == 0 && len(failed) > 0 {
		return mcp.NewToolResultError(out), nil
	}
	return mcp.NewToolResultText(out), nil
}

// testPayloads contains standard test payloads for each relay provider.
// Derived from relay's internal/selftest fixtures and justfile showcase recipes.
var testPayloads = map[string]any{
	"argocd": map[string]any{
		"app": "mcp-test-app", "event": "sync-running",
		"revision": "abc1234", "repo_url": "https://github.com/test/repo",
	},
	"grafana": map[string]any{
		"alerts": []map[string]any{{
			"status":      "firing",
			"labels":      map[string]string{"alertname": "MCP Test Alert", "severity": "warning"},
			"annotations": map[string]string{"summary": "Test alert from PushWard MCP"},
			"fingerprint": "mcp-test-001",
			"startsAt":    "2024-01-01T00:00:00Z",
		}},
	},
	"radarr": map[string]any{
		"eventType": "Grab",
		"movie":     map[string]any{"title": "MCP Test Movie", "year": 2024},
		"release":   map[string]any{"quality": "Bluray-1080p", "releaseTitle": "MCP.Test.2024.1080p"},
	},
	"sonarr": map[string]any{
		"eventType": "Grab",
		"series":    map[string]any{"title": "MCP Test Show"},
		"episodes":  []map[string]any{{"seasonNumber": 1, "episodeNumber": 1, "title": "Pilot"}},
		"release":   map[string]any{"quality": "HDTV-720p"},
	},
	"prowlarr": map[string]any{
		"eventType":      "Health",
		"level":          "warning",
		"message":        "MCP test health check",
		"type":           "IndexerStatusCheck",
		"wikiUrl":        "https://wiki.servarr.com",
		"applicationUrl": "",
	},
	"bazarr": map[string]any{
		"version": "1", "title": "MCP Test", "message": "Test subtitle download", "type": "info",
	},
	"unmanic": map[string]any{
		"version": "1", "title": "MCP Test", "message": "Test transcoding complete", "type": "info",
	},
	"jellyfin": map[string]any{
		"NotificationType":     "PlaybackStart",
		"Name":                 "MCP Test Movie",
		"DeviceName":           "MCP Test Device",
		"NotificationUsername": "testuser",
	},
	"paperless": map[string]any{
		"event": "document_consumption_started", "title": "MCP Test Document",
		"correspondent": "Test Corp", "document_type": "Invoice",
	},
	"changedetection": map[string]any{
		"url": "https://example.com", "title": "MCP Test Watch",
		"tag": "test", "triggered_text": "Page content changed",
	},
	"proxmox": map[string]any{
		"type": "vzdump", "title": "MCP Test Backup",
		"message": "Backup started for VM 100", "severity": "info", "hostname": "pve-test",
	},
	"overseerr": map[string]any{
		"notification_type": "MEDIA_PENDING", "event": "media.pending",
		"subject": "MCP Test Movie Requested", "message": "A new movie was requested",
		"media":   map[string]any{"media_type": "movie", "tmdbId": "12345", "status": "PENDING"},
		"request": map[string]any{"request_id": "1", "requestedBy_username": "testuser"},
	},
	"uptimekuma": map[string]any{
		"monitor":   map[string]any{"id": 1, "name": "MCP Test Monitor", "url": "https://example.com", "type": "http"},
		"heartbeat": map[string]any{"status": 0, "msg": "Connection failed", "time": "2024-01-01 00:00:00"},
		"msg":       "MCP Test Monitor is DOWN",
	},
	"gatus": map[string]any{
		"endpoint_name": "mcp-test", "endpoint_group": "test",
		"endpoint_url": "https://example.com", "alert_description": "MCP test endpoint down",
		"status": "TRIGGERED", "result_errors": "connection refused",
	},
	"backrest": map[string]any{
		"event": "snapshot_start", "plan": "mcp-test-backup",
		"repo": "local", "snapshot_id": "abc123",
	},
}
