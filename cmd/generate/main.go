// Command generate reads both OpenAPI specs and emits typed MCP tool
// definitions into internal/tools/api_gen.go and internal/tools/relay_gen.go.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"go/format"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"text/template"
	"time"
	"unicode"

	"gopkg.in/yaml.v3"
)

// ---------- minimal OpenAPI 3.1 AST ----------

type openAPISpec struct {
	Paths      map[string]pathItem `json:"paths" yaml:"paths"`
	Components struct {
		Schemas map[string]schemaObj `json:"schemas" yaml:"schemas"`
	} `json:"components" yaml:"components"`
}

type pathItem map[string]operation // "get", "post", etc.

type operation struct {
	OperationID string       `json:"operationId" yaml:"operationId"`
	Summary     string       `json:"summary" yaml:"summary"`
	Description string       `json:"description" yaml:"description"`
	Parameters  []parameter  `json:"parameters" yaml:"parameters"`
	RequestBody *requestBody `json:"requestBody" yaml:"requestBody"`
	Security    []any        `json:"security" yaml:"security"`
}

type parameter struct {
	Name   string    `json:"name" yaml:"name"`
	In     string    `json:"in" yaml:"in"`
	Desc   string    `json:"description" yaml:"description"`
	Schema schemaObj `json:"schema" yaml:"schema"`
}

type requestBody struct {
	Required bool                       `json:"required" yaml:"required"`
	Content  map[string]mediaTypeObject `json:"content" yaml:"content"`
}

type mediaTypeObject struct {
	Schema schemaObj `json:"schema" yaml:"schema"`
}

type schemaObj struct {
	Type                 any                  `json:"type" yaml:"type"` // string or []string
	Ref                  string               `json:"$ref" yaml:"$ref"`
	Properties           map[string]schemaObj `json:"properties" yaml:"properties"`
	Required             []string             `json:"required" yaml:"required"`
	Items                *schemaObj           `json:"items" yaml:"items"`
	Enum                 []string             `json:"enum" yaml:"enum"`
	Format               string               `json:"format" yaml:"format"`
	Maximum              *float64             `json:"maximum" yaml:"maximum"`
	Minimum              *float64             `json:"minimum" yaml:"minimum"`
	MaxLength            *int                 `json:"maxLength" yaml:"maxLength"`
	MaxItems             *int                 `json:"maxItems" yaml:"maxItems"`
	MinLength            *int                 `json:"minLength" yaml:"minLength"`
	Pattern              string               `json:"pattern" yaml:"pattern"`
	ReadOnly             bool                 `json:"readOnly" yaml:"readOnly"`
	Desc                 string               `json:"description" yaml:"description"`
	Examples             []any                `json:"examples" yaml:"examples"`
	AdditionalProperties any                  `json:"additionalProperties" yaml:"additionalProperties"`
	Discriminator        *discriminator       `json:"discriminator" yaml:"discriminator"`
	OneOf                []schemaObj          `json:"oneOf" yaml:"oneOf"`
}

// discriminator carries the template -> content-schema mapping the activity
// `content` field declares. Tool generation forwards content as opaque JSON and
// never branches on it, but the mapping is the only machine-readable statement
// of which template accepts which fields, so the parity tests read it.
type discriminator struct {
	PropertyName string            `json:"propertyName" yaml:"propertyName"`
	Mapping      map[string]string `json:"mapping" yaml:"mapping"`
}

// ---------- code generation models ----------

type toolDef struct {
	Name        string // MCP tool name (snake_case)
	FuncName    string // Go function name
	Description string
	Method      string
	Path        string
	PathParams  []paramDef
	Params      []paramDef
	HasBody     bool
	ContentJSON bool      // true if body is passed as a single content_json string
	ContentDesc string    // description for the content_json param (widget vs activity, POST vs PATCH)
	Hints       toolHints // API tools: the MCP annotations the tool declares
	IsRelay     bool
	Provider    string     // relay provider name
	PayloadJSON bool       // relay: entire body as payload_json
	QueryParams []paramDef // relay: the operation's query parameters, sent on the URL
}

// toolHints are the four MCP tool annotations. mcp-go starts every tool at
// readOnly false, destructive true, idempotent false, openWorld true, so a hint
// a generated tool leaves unset reads as destructive even on a GET. Every
// generated tool therefore states all four.
type toolHints struct {
	ReadOnly, Destructive, Idempotent, OpenWorld bool
}

// upsertOperations are POSTs that write the record their slug (or target and
// applies_to) names again instead of adding one: POST /activities and POST
// /widgets are upserts by slug, and a mute replaces the one of its kind in
// place. A repeat with the same body changes nothing more, so they are
// idempotent although they are not PATCHes. They are destructive too: on an
// existing record they replace the stored fields with what the call sends, and
// a field it leaves out goes back to its default (a widget's style, a mute
// that lasted until removed), so data the caller never mentioned is lost.
var upsertOperations = map[string]bool{
	"createActivity": true,
	"createWidget":   true,
	"createMute":     true,
}

// repeatingPatches are PATCHes whose repeat is not a no-op: the server pushes
// an activity update to every device and spends a Live Activity update on
// every call, even one that matches what is stored. A widget PATCH that
// changes nothing pushes nothing and costs no quota, so it stays idempotent.
var repeatingPatches = map[string]bool{
	"updateActivity": true,
}

// hintsFor derives a generated tool's annotations from its method. Every API
// tool calls the PushWard API, an external system, so openWorld is always set.
// A PATCH rewrites only the fields it sends, and re-sending the same patch
// leaves the record as it was; marking it destructive would make clients ask
// before every update. A POST adds something (a notification, an email, a
// schedule) and a repeat adds it again, unless upsertOperations says otherwise.
func hintsFor(method, operationID string) toolHints {
	h := toolHints{OpenWorld: true}
	switch method {
	case http.MethodGet:
		h.ReadOnly, h.Idempotent = true, true
	case http.MethodDelete:
		h.Destructive, h.Idempotent = true, true
	case http.MethodPatch, http.MethodPut:
		h.Idempotent = !repeatingPatches[operationID]
	case http.MethodPost:
		h.Destructive = upsertOperations[operationID]
		h.Idempotent = upsertOperations[operationID]
	}
	return h
}

type paramDef struct {
	Name      string
	GoName    string
	MCPType   string // "String", "Number", "Boolean", "Object", "Array"
	Desc      string
	Required  bool
	Enum      []string
	GoType    string // Go type used in client struct for Object/Array params (e.g. "*client.MediaAttachment", "[]client.NotificationAction", "[]string", "[]int")
	ItemsType string // JSON Schema type of an Array param's items ("object", "string" or "integer")
	// Items is an object array's item schema (type, properties, required),
	// so the model sees what each item takes; nil for a primitive array, whose
	// items are only ItemsType. Opaque arrays get it too: forwarding raw JSON
	// is about not dropping fields, not about hiding them.
	Items  map[string]any
	Opaque bool // forward as json.RawMessage instead of typed unmarshal - for fields whose schema drifts faster than the MCP rebuilds
	// Nullable forwards an explicit null (a merge-patch clear) instead of
	// dropping it. Only opaque params can carry it: a typed pointer cannot.
	Nullable bool
	// Props is an object param's properties as a JSON Schema map, so the model
	// sees the fields instead of a bare "object".
	Props map[string]any
}

// opaqueFields lists request-body field names that must be forwarded as raw
// JSON instead of unmarshalled into a typed value. The server is the source of
// truth for these schemas - typed parsing silently dropped unknown fields the
// server had added since the last MCP rebuild (see commit 33912d9) - and
// validates them itself.
var opaqueFields = map[string]bool{
	"actions":     true,
	"target":      true,
	"acknowledge": true,
	// A mute schedule: typed ints would send a left-out end_minute as 0
	// (midnight, a valid value) instead of letting the server refuse it.
	"schedule": true,
}

// toolDescriptions replaces the spec summary of an operation whose summary is
// too terse for an agent to pick the tool from what a user says: what it does,
// when to use it rather than its siblings, what it changes on the user's
// devices, and what it returns. The long per-template content clauses live on
// the content_json parameter, so these point there instead of repeating them.
// The hosted server withholds the 403 detail naming the missing permission, so
// each one names it.
var toolDescriptions = map[string]string{
	"createActivity":              "Register a Live Activity by slug, the step before update_activity starts and drives it on the user's devices. Creating it sends nothing: a new activity is stored in state ended without content, and the first update_activity with state ongoing and content_json starts the card on every device. It is an upsert: re-sending an existing slug replaces its name, priority and TTLs with what the call sends (a left-out one goes back to its default) and its target when sent, without touching content or state, so calling it with the same arguments at the start of every run is safe. Use update_activity to change a running card, end_activity to finish it with a final state, delete_activity to remove it. priority (0-10, higher wins) decides which activities stay on the devices when more are ongoing than the limit allows: the server preempts the lowest. stale_ttl auto-ends an ongoing activity that stops getting updates, ended_ttl auto-deletes it once it has ended, and dismissal_ttl sets how long the ended card stays on the Lock Screen. An account holds up to 50 activities (409 activity.limit_exceeded). Needs the key's activities permission at manage (403 integration_key.permission_denied otherwise). Returns the stored activity.",
	"updateActivity":              "Change a Live Activity's content or state by slug: the call that starts, drives and can end the card on the user's devices. content_json is a JSON merge patch on the stored content: send template plus the fields that change, null clears a field, a left-out field keeps its value, and arrays are replaced whole; its parameter description lists every template's fields. state ongoing starts the card on every device (or keeps it running), ended ends it, and leaving state out keeps the stored one (a preempted activity needs one of the two). Every call pushes to every device, a repeat of the same patch included, and where the plan has a quota counts as a Live Activity update (429 quota.exceeded; get_me shows usage), so update when something changed, not on a timer. Each move to ongoing from ended or preempted is a push-to-start, which iOS rations per phone and past its limit drops silently while the API still answers 2xx, so keep one activity running rather than restarting it. The slug must exist (404): create_activity registers it. To finish a card end_activity is simpler (it carries over the stored content and sets the final state text), delete_activity removes it at once, and get_activity reads what is stored. Also sets priority, an alert sound, the TTLs and, on organization keys, target or clear_target. Needs the key's activities permission at update or above. Returns the updated activity.",
	"deleteActivity":              "Delete a Live Activity by slug, permanently. Its card leaves every device at once in any state, ended included, so a final state that end_activity put on the Lock Screen disappears with it. To finish a job so the user sees the outcome use end_activity and let ended_ttl (or the server's own cleanup of ended activities) remove it later; delete an activity that is no longer wanted, or to free one of the account's 50 activity slots once the user no longer needs its card. An unknown slug is a 404 and changes nothing. Needs the key's activities permission at manage. Returns \"deleted successfully\".",
	"createNotification":          "Send a push notification to the user's devices and keep it in the PushWard app's inbox. Use it when something happened that the user should hear about (a job finished or failed, an alert fired, a decision is needed); for progress they watch over minutes use a Live Activity (create_activity, then update_activity), for a later or repeating send create_scheduled_notification, and to check the setup run_self_test. Each call is a new notification, so a retry after an unclear failure can deliver it twice; collapse_id makes a later notification replace this one on the devices and lets retract_notifications take it back. push=false only stores it in the inbox, and level sets how hard it interrupts (passive, active, time-sensitive, critical). Actions without a url turn it into a question and the response has answerable=true: read the tap with wait_for_answer or get_notification_answer, or many answers with list_notification_answers. acknowledge repeats it until someone taps; the response then has a receipt to follow with wait_for_ack or get_notification_receipt. Counts against the monthly notification quota where the plan has one (429 quota.exceeded). Needs the key's notifications permission at send or above. Returns the stored notification with its id.",
	"createScheduledNotification": "Schedule a notification for later: once at send_at (RFC 3339, in the future and at most 365 days ahead), or repeating with recurrence ({cron, timezone}; sends at least 15 minutes apart; until or count ends the series). It takes the same fields as create_notification and validates them now, but nothing reaches the devices until a send time comes. Use it instead of keeping a timer in your own process; for an immediate send use create_notification. Up to 25 can be pending per account. Each send counts against the notification quota when it goes out, not when scheduled: a one-off send that finds the quota used up is marked failed, and a repeating schedule skips that send. A repeating schedule keeps one id for the whole series. Keep the returned id: get_scheduled_notification shows the status and, once sent, the notification_id to read answers or receipts with, and cancel_scheduled_notification stops it (purge=true when you replace it with a new one). Revoking the key that scheduled it cancels it. Needs the key's notifications permission at schedule. Returns the schedule with its id.",
	"getScheduledNotification":    "Read one scheduled notification by the id create_scheduled_notification returned: its status (scheduled, sending, sent, failed or canceled), send_at, the recurrence of a repeating one, the notification fields and, once sent, notification_id (for get_notification_answer, get_notification_receipt or wait_for_answer) with the delivery outcome, or failure_reason when it failed. Use list_scheduled_notifications to find ids or browse by status; this reads one. Sent and failed schedules stay readable for 7 days, canceled ones for 24 hours. An integration key reads only the schedules it created, unless its schedules permission is read: then it reads any of the account, and one another key or the app created comes back without actions and callback_url. Sends nothing to the devices.",
	"createWidget":                "Create a home screen widget by slug, to set it up once; every later change goes through update_widget. On a slug that already exists it is an upsert that replaces name, content, push_throttle and stale_after with what the call sends, so a left-out field (a content style, stale_after) is cleared, and it pushes nothing (unless it moves an organization widget to a new target): devices keep showing the old value until the system next reloads the widget on its own. Use a widget for a value the user glances at (a gauge, a status, a count, a battery list); use create_notification for an event and a Live Activity for progress. content_json is the full content and must include template; its parameter description lists the templates and their fields. Nothing shows until the user adds a PushWard widget on their device and picks this one by name. An account holds up to 50 widgets (429 widget.limit_exceeded). Widget slugs are separate from activity slugs. Needs the key's widgets permission at write. Returns the stored widget.",
	"updateWidget":                "Change part of an existing widget by slug: the call that refreshes what the user's devices show. content_json is a JSON merge patch on the stored content: send only the fields that change, null clears a field, a left-out field keeps its value, and arrays are replaced whole; its parameter description lists the templates and their fields. To switch template, send the new template with the fields it requires in the same patch (422 otherwise). name, stale_after, push_throttle and, on organization keys, target or clear_target change too when given. A call that changes something pushes a reload to the devices that show the widget, no more often than push_throttle allows (an organization's widgets share one window of at least 60 seconds), and counts as a widget update where the plan has a quota (429 quota.exceeded). A call that changes nothing pushes nothing and costs no quota but still marks the widget fresh, so a poller sends the current value on every poll even when it has not changed: with stale_after set, skipping those calls lets the widget dim as stale. The slug must exist (404): create_widget makes it, but a re-sent create_widget does not refresh the devices, so send changes here. Needs the key's widgets permission at write. Returns the updated widget.",
	"getWidget":                   "Read one widget by slug: its name, the full stored content (template and fields), stale_after, push_throttle, created_at and updated_at. Read it before an update_widget patch to see what is stored, or to check what the user's widget shows; list_widgets lists every widget with its slug. Sends nothing to the devices. An unknown slug is a 404. Needs the key's widgets permission at read or above.",
	"listWidgets":                 "List every widget on the account, each with its slug, name, full content, stale_after, push_throttle and timestamps. Use it to find a widget's slug or to see what each one shows before update_widget or delete_widget; get_widget reads a single one. Sends nothing to the devices. Needs the key's widgets permission at read or above.",
	"deleteWidget":                "Delete a widget by slug, permanently. Widgets the user placed on their devices for it stop updating and go inert at their next refresh, so delete only one nobody needs: to change what it shows use update_widget. Frees one of the account's 50 widget slots. An unknown slug is a 404 and changes nothing. Needs the key's widgets permission at write. Returns \"deleted successfully\".",
	"getHealth":                   "Check that the PushWard API answers (a liveness check). It returns {\"status\": \"ok\"} whenever the API process is running and reachable from this server; an error or a timeout means it is down or cannot be reached. It checks neither the key nor the database, so ok does not prove that sends will go through: call get_me to confirm the key works and to see its permissions and quota usage. Sends nothing to the devices.",
	"getMe":                       "Read the account and key this connection acts as: user id and nickname, this month's usage against each quota (notifications, Live Activity updates, widget updates, emails; a limit left out means uncapped) with when the quotas reset, and the integration key's name, whether it is the account's default key, its permission level per resource and its slug limits. Call it to check that the connection works, to explain a 403 (a permission the key lacks) or a 429 quota.exceeded, or before the integration key tools, which only the default key may use. Sends nothing to the devices.",
	"sendEmail":                   "Send a transactional email to one recipient the account has verified, for something to read at a desk such as a report or a digest. The address must be a verified recipient that has not unsubscribed (403 otherwise): the owner adds and verifies recipients in the PushWard app, and an organization key reaches only the organization's own recipients. Use create_notification for anything that needs attention now, and run_self_test with kind email only to check the setup. The email goes out at once and cannot be recalled, and each send counts against the monthly email quota (429 quota.exceeded). Give html_body, text_body or both. The response is the email log record: check status (sent, bounced, complained, failed or suppressed) and delivery (all, or none with a reason) rather than trusting the 2xx, since a suppressed address comes back as delivery none instead of an error. Needs the key's emails permission at send.",

	"listMutes":  "List what is muted or paused on the account's devices, oldest first. Each mute has an id (pass it to delete_mute), target (a notification source or activity slug, or * for everything except critical alerts), applies_to (notifications, activities or both), mode (silent or off), until (RFC 3339, absent when it lasts until removed) and schedule (a daily window, absent when it is all day). Timed mutes that already ended are left out. Needs the key's account permission at read or above: every key starts without it, the default key included, and the user grants it in the PushWard app (403 integration_key.permission_denied otherwise).",
	"createMute": "Mute or pause PushWard on every device of the account, e.g. \"pause PushWard for an hour\" (target *, applies_to both, until an hour from now) or \"mute sonarr until tomorrow\" (target sonarr). target is a notification source or activity slug, matched exactly, or * for everything except critical alerts; a mute on one specific source silences its critical alerts too. mode silent (the default) still delivers notifications, without sound, banner or screen wake; off sends no push. Either way the notification is kept in the app's list. While muted no new Live Activity starts for the target and running ones update without sound. until is an RFC 3339 time in the future, computed from the current time; leave it out to mute until delete_mute removes it. schedule mutes a daily window instead, e.g. {\"start_minute\": 1320, \"end_minute\": 420, \"time_zone\": \"Europe/Warsaw\"} for 22:00-07:00; critical alerts get through a * schedule, not a schedule on one source. Each target and applies_to holds one all-day mute (timed or until removed) and one daily window, and a new mute replaces the one of its kind with exactly what it sends: a second window replaces the first, \"mute sonarr for an hour\" turns a sonarr mute that lasted until removed into one that ends in an hour, and a left-out mode goes back to silent. Call list_mutes first and carry over what the user wants to keep. 422 mute.invalid for a bad field (an until not in the future, a schedule that starts where it ends), mute.time_zone_invalid for an unknown time zone, mute.limit_exceeded past 100 mutes. Needs the key's account permission at manage: every key starts without it, the default key included, and the user grants it in the PushWard app (403 integration_key.permission_denied otherwise).",
	"deleteMute": "Unmute: remove one mute by its id from list_mutes, e.g. to resume PushWard before a pause ends. 404 mute.not_found when the id is not one of this account's mutes. Needs the key's account permission at manage (403 integration_key.permission_denied otherwise).",
}

// paramDescSuffix adds MCP-side behaviour to a body param's spec description,
// for what the tool does differently from the API.
var paramDescSuffix = map[string]string{
	// The tools drop an empty opaque object (see objectField), but the API
	// reads acknowledge: {} as "all defaults".
	"acknowledge": `An empty object is ignored here: set at least one field, e.g. {"repeat_seconds": 60}.`,
}

// Live OpenAPI spec URLs.
const (
	apiSpecURL   = "https://api.pushward.app/openapi.json"
	relaySpecURL = "https://relay.pushward.app/openapi.json"
)

// Published reference docs embedded into the binary and served by the
// get_pushward_docs tool. Fetched at generate time (see refreshAsset). The API
// spec is fetched as YAML here - distinct from apiSpecURL's JSON used for tool
// generation - so the embedded copy matches what api.pushward.app serves, less
// what trimDocsSpec drops.
const (
	llmsIndexURL     = "https://pushward.app/llms.txt"
	llmsFullURL      = "https://pushward.app/llms-full.txt"
	apiSpecYAMLURL   = "https://api.pushward.app/openapi.yaml"
	relaySpecJSONURL = "https://relay.pushward.app/openapi.json"
)

// ---------- main ----------

func main() {
	rootDir := findRootDir()
	outDir := filepath.Join(rootDir, "internal", "tools")
	// Any non-empty value opts in (so PUSHWARD_USE_LOCAL_SPEC=0 still means
	// "use local"). Skip the network entirely when set - useful for testing
	// spec changes that haven't been deployed yet.
	useLocal := os.Getenv("PUSHWARD_USE_LOCAL_SPEC") != ""

	apiData := loadSpec(useLocal, apiSpecURL, filepath.Join(rootDir, "openapi.yaml"))
	apiSpec := parseSpecJSON(apiData, "api")
	if dropped := unhandledQueryParams(apiSpec); len(dropped) > 0 {
		fmt.Fprintf(os.Stderr, "generated tools would silently drop query parameters %v: hand-write the operation (skipOperations) or list the parameter in ignoredQueryParams\n", dropped)
		os.Exit(1)
	}
	apiTools := buildAPITools(apiSpec)

	relayData := loadSpec(useLocal, relaySpecURL, filepath.Join(rootDir, "relay-openapi.json"))
	relaySpec := parseSpecJSON(relayData, "relay")
	relay := buildRelayGen(relaySpec)
	relayTools := relay.Tools
	if clash := relayArgCollisions(relayTools); len(clash) > 0 {
		fmt.Fprintf(os.Stderr, "relay query parameters %v share a name with a body field of the same tool\n", clash)
		os.Exit(1)
	}

	// Generate files
	writeGenFile(filepath.Join(outDir, "api_gen.go"), apiToolsTemplate, apiTools)
	writeGenFile(filepath.Join(outDir, "relay_gen.go"), relayToolsTemplate, relay)

	// Refresh the reference docs embedded into the binary and served by the
	// get_pushward_docs tool. Additive to tool generation. best-practices.md is
	// hand-authored and intentionally absent here, so it is never overwritten.
	assetsDir := filepath.Join(rootDir, "internal", "docs", "assets")
	if err := os.MkdirAll(assetsDir, 0o750); err != nil {
		fmt.Fprintf(os.Stderr, "creating %s: %v\n", assetsDir, err)
		os.Exit(1)
	}
	refreshAsset(useLocal, llmsIndexURL, filepath.Join(assetsDir, "llms.txt"))
	refreshAsset(useLocal, llmsFullURL, filepath.Join(assetsDir, "llms-full.txt"))
	refreshAsset(useLocal, apiSpecYAMLURL, filepath.Join(assetsDir, "api-openapi.yaml"))
	refreshAsset(useLocal, relaySpecJSONURL, filepath.Join(assetsDir, "relay-openapi.json"))

	// Upstream serves the specs and llms docs with Unicode punctuation (em
	// dashes, arrows, the degree sign) in their text. Fold the committed copies to
	// ASCII so the public repo stays grep-clean, regardless of whether the content
	// came from the network or the local fallback. asciiReplacer only touches that
	// punctuation, so the llms docs keep their intentional middot separators,
	// callout symbols, and box-drawing diagrams.
	for _, p := range []string{
		filepath.Join(rootDir, "openapi.yaml"),
		filepath.Join(rootDir, "relay-openapi.json"),
		filepath.Join(assetsDir, "api-openapi.yaml"),
		filepath.Join(assetsDir, "relay-openapi.json"),
		filepath.Join(assetsDir, "llms.txt"),
		filepath.Join(assetsDir, "llms-full.txt"),
	} {
		foldSpecASCII(p)
	}
	// After the fold, so the encoder quotes the folded text. The root
	// openapi.yaml stays the server's spec: it is the generator's input.
	trimDocsSpecFile(filepath.Join(assetsDir, "api-openapi.yaml"))

	fmt.Printf("Generated %d API tools and %d relay tools\n", len(apiTools), len(relayTools))
}

// foldSpecASCII rewrites a committed spec file in place through asciiReplacer,
// matching the folding the generator already applies to tool descriptions. The
// upstream spec (refreshed from prod) may carry Unicode; the public repo copy
// should not. Idempotent: a no-op when the file is already ASCII.
func foldSpecASCII(path string) {
	data, err := os.ReadFile(path) // #nosec G304 -- build-time constant paths
	if err != nil {
		fmt.Fprintf(os.Stderr, "fold %s: %v\n", path, err)
		os.Exit(1)
	}
	folded := asciiReplacer.Replace(string(data))
	if folded == string(data) {
		return
	}
	// #nosec G703 -- path is a build-time constant joined to the repo root, not runtime input.
	if err := os.WriteFile(path, []byte(folded), 0o600); err != nil {
		fmt.Fprintf(os.Stderr, "writing %s: %v\n", path, err)
		os.Exit(1)
	}
	fmt.Fprintf(os.Stderr, "ascii-folded %s\n", path)
}

// refreshAsset fetches url and overwrites destPath with the response, refreshing
// a reference doc embedded into the binary. On fetch failure - or when useLocal
// is set - it logs and leaves the committed asset in place (offline-safe: the
// embedded copy is the fallback). A write failure is fatal: it means a broken
// source tree.
func refreshAsset(useLocal bool, url, destPath string) {
	if useLocal {
		fmt.Fprintf(os.Stderr, "PUSHWARD_USE_LOCAL_SPEC set, keeping %s\n", destPath)
		return
	}
	data, err := fetchURL(url)
	if err != nil {
		fmt.Fprintf(os.Stderr, "refresh %s failed (%v); keeping committed %s\n", url, err, destPath)
		return
	}
	if err := os.WriteFile(destPath, data, 0o600); err != nil {
		fmt.Fprintf(os.Stderr, "writing %s: %v\n", destPath, err)
		os.Exit(1)
	}
	fmt.Fprintf(os.Stderr, "refreshed %s (%d bytes)\n", destPath, len(data))
}

func findRootDir() string {
	// Walk up from cmd/generate to find go.mod
	dir, _ := os.Getwd()
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			fmt.Fprintln(os.Stderr, "cannot find go.mod")
			os.Exit(1)
		}
		dir = parent
	}
}

// loadSpec returns spec bytes from either the live URL (with on-failure
// fallback to fallbackPath) or directly from fallbackPath when useLocal is
// set. Exits the process if the local read fails.
func loadSpec(useLocal bool, url, fallbackPath string) []byte {
	if !useLocal {
		if data, err := fetchURL(url); err == nil {
			return data
		}
		fmt.Fprintf(os.Stderr, "fetch %s failed, falling back to %s\n", url, fallbackPath)
	} else {
		fmt.Fprintf(os.Stderr, "PUSHWARD_USE_LOCAL_SPEC set, reading %s\n", fallbackPath)
	}
	// fallbackPath is a build-time constant (the vendored OpenAPI spec), not user
	// input - this is a code generator, not a runtime path.
	data, err := os.ReadFile(fallbackPath) // #nosec G304
	if err != nil {
		fmt.Fprintf(os.Stderr, "reading %s: %v\n", fallbackPath, err)
		os.Exit(1)
	}
	return data
}

func fetchURL(url string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := (&http.Client{}).Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 10<<20))
	if err != nil {
		return nil, err
	}
	fmt.Fprintf(os.Stderr, "fetched %s (%d bytes)\n", url, len(data))
	return data, nil
}

// parseSpecJSON parses JSON or YAML OpenAPI spec data.
func parseSpecJSON(data []byte, name string) *openAPISpec {
	var spec openAPISpec
	// Try JSON first
	if err := json.Unmarshal(data, &spec); err != nil {
		// Fall back to YAML
		if yamlErr := yaml.Unmarshal(data, &spec); yamlErr != nil {
			fmt.Fprintf(os.Stderr, "parsing %s spec: json: %v, yaml: %v\n", name, err, yamlErr)
			os.Exit(1)
		}
	}
	return &spec
}

// ---------- API tool building ----------

// skipOperations lists operationIDs that get no generated tool: operations
// re-implemented by hand (composites in composite.go and the hand-written
// tools named below), deprecated endpoints still in the live spec, and
// operations that are not agent tasks. Org administration and personal
// settings are skipped through notForAgents, so none of them needs an entry
// here.
var skipOperations = map[string]bool{
	"listActivities":     true, // enhanced with state/source filtering and summary mode
	"getActivity":        true, // superseded by a composite that adds include_log_backlog (?include=log_backlog)
	"setActivityAlarm":   true, // removed from public surface - alarm is now a merge-patch field
	"clearActivityAlarm": true, // same
	// iOS widget extension plumbing: the token minted for the WidgetKit
	// process and its push token registration. Needs an app session, and an
	// agent has no use for minting a credential.
	"createWidgetToken":         true,
	"registerWidgetPushToken":   true,
	"unregisterWidgetPushToken": true,
	// These take query parameters the generator does not emit: status/limit/cursor
	// paging, the ?wait= long-poll and the ?purge= cancel.
	"listScheduledNotifications":  true,
	"getNotificationAnswer":       true,
	"cancelScheduledNotification": true,
	// Acknowledged-alert receipts, hand-written in receipts.go: the read
	// takes ?wait=, one cancel is a POST without a body, and a generated
	// POST would be annotated as non-destructive.
	"getNotificationReceipt":          true,
	"cancelNotificationReceipt":       true,
	"cancelNotificationReceiptsByTag": true,
	// The answer feed and retract, hand-written in notifications.go: the feed
	// takes ?after=, ?wait= and ?limit=, and a generated retract would be
	// annotated as non-destructive although it removes notifications from
	// the devices.
	"listNotificationAnswers": true,
	"retractNotifications":    true,
	// Integration key management, hand-written in integration_keys.go: the
	// generator would drop the activity_slugs string array, cannot send the
	// bodyless roll POST, and would mark roll as non-destructive.
	"createIntegrationKey": true,
	"listIntegrationKeys":  true,
	"revokeIntegrationKey": true,
	"updateIntegrationKey": true,
	"rollIntegrationKey":   true,
}

// personalSettingsOps are the device, follow, sharing and account settings
// operations. They are not agent tasks and are managed with the CLI, so they
// get no tool and are left out of the embedded API spec (trimDocsSpec).
var personalSettingsOps = map[string]bool{
	"listDevices":             true,
	"getDevice":               true,
	"updateDevice":            true,
	"deleteDevice":            true,
	"listSubscriptions":       true,
	"getDeviceSubscription":   true,
	"subscribeDevice":         true,
	"unsubscribeDevice":       true,
	"listPermissions":         true,
	"listActivityPermissions": true,
	"grantActivityPermission": true,
	"grantPatternPermission":  true,
	"updatePermission":        true,
	"deletePermission":        true,
	"updateMe":                true,
	"getOnboarding":           true,
	"updateOnboarding":        true,
	"listEmailRecipients":     true,
	"addEmailRecipient":       true,
	"deleteEmailRecipient":    true,
	"resendEmailVerification": true,
}

// isOrgPath reports whether path is org administration (/orgs and below),
// managed with the CLI and Terraform, not through MCP.
func isOrgPath(path string) bool {
	return path == "/orgs" || strings.HasPrefix(path, "/orgs/")
}

// notForAgents reports whether an operation is org administration or a
// personal setting: no tool, and not in the embedded API spec.
func notForAgents(path, operationID string) bool {
	return isOrgPath(path) || personalSettingsOps[operationID]
}

// skipOperation reports whether an operation gets no generated tool.
func skipOperation(path string, op operation) bool {
	return op.OperationID == "" || skipOperations[op.OperationID] || notForAgents(path, op.OperationID)
}

// ignoredQueryParams lists query parameters a generated tool deliberately
// does not expose. The generator emits no query parameters at all, so any
// other one on a generated operation fails generation instead of vanishing.
var ignoredQueryParams = map[string]map[string]bool{
	"updateActivity": {"upsert": true}, // the tool only patches; create_activity creates
}

// unhandledQueryParams returns "operationId?param" for every query parameter
// of a generated operation that ignoredQueryParams does not account for.
func unhandledQueryParams(spec *openAPISpec) []string {
	var out []string
	for path, item := range spec.Paths {
		for _, op := range item {
			if skipOperation(path, op) {
				continue
			}
			for _, p := range op.Parameters {
				if p.In == "query" && !ignoredQueryParams[op.OperationID][p.Name] {
					out = append(out, op.OperationID+"?"+p.Name)
				}
			}
		}
	}
	sort.Strings(out)
	return out
}

func buildAPITools(spec *openAPISpec) []toolDef {
	var tools []toolDef

	for path, item := range spec.Paths {
		for method, op := range item {
			if skipOperation(path, op) {
				continue
			}
			t := toolDef{
				Name:        toSnakeCase(op.OperationID),
				FuncName:    toPascalCase(op.OperationID),
				Description: firstNonEmpty(toolDescriptions[op.OperationID], op.Summary, op.Description),
				Method:      strings.ToUpper(method),
				Path:        path,
				Hints:       hintsFor(strings.ToUpper(method), op.OperationID),
			}

			// Extract path parameters
			t.PathParams = extractPathParams(path)

			// Extract request body parameters. Huma serves PATCH endpoints
			// with `application/merge-patch+json` (RFC 7396) - accept both so
			// PATCH operations don't lose their body params.
			if op.RequestBody != nil {
				ct, ok := op.RequestBody.Content["application/json"]
				if !ok {
					ct, ok = op.RequestBody.Content["application/merge-patch+json"]
				}
				if ok {
					schema := resolveRef(spec, ct.Schema)
					t.HasBody = true
					t.Params = schemaToParams(spec, schema, op.RequestBody.Required)
					// A merge patch clears a field with null. An object param's
					// schema type cannot say "or null" for every client, so a
					// clear_<name> boolean sends the null (a literal null is
					// taken too).
					if t.Method == "PATCH" {
						for i := range t.Params {
							p := &t.Params[i]
							if p.MCPType == "Object" && p.Opaque {
								p.Nullable = true
								p.Desc = strings.Replace(p.Desc, "null to clear", "clear_"+p.Name+": true to clear", 1)
							}
						}
					}

					// If the schema has a "content" field that is a complex object,
					// use content_json approach. The description differs by content
					// type (WidgetContent vs the activity discriminated oneOf) and by
					// method (PATCH uses merge-patch semantics; POST requires the full
					// object), so resolve it per-tool rather than hardcoding one string.
					if cp, hasContent := schema.Properties["content"]; hasContent {
						t.ContentJSON = true
						t.ContentDesc = contentJSONDesc(refTypeName(cp.Ref) == widgetContentSchema, t.Method)
						// The content_json handler reads optional numbers and
						// booleans only; anything else would be advertised and
						// silently dropped.
						for _, p := range t.Params {
							if p.Required && (p.MCPType == "Number" || p.MCPType == "Boolean") {
								panic(fmt.Sprintf("%s: the content_json handler cannot read required %s param %q", t.Name, p.MCPType, p.Name))
							}
						}
					}
				}
			}

			tools = append(tools, t)
		}
	}

	sort.Slice(tools, func(i, j int) bool { return tools[i].Name < tools[j].Name })
	return tools
}

func extractPathParams(path string) []paramDef {
	re := regexp.MustCompile(`\{(\w+)\}`)
	matches := re.FindAllStringSubmatch(path, -1)
	var params []paramDef
	for _, m := range matches {
		params = append(params, paramDef{
			Name:     m[1],
			GoName:   toPascalCase(m[1]),
			MCPType:  "String",
			Desc:     m[1] + " path parameter",
			Required: true,
		})
	}
	return params
}

func schemaToParams(spec *openAPISpec, schema schemaObj, bodyRequired bool) []paramDef {
	var params []paramDef
	requiredSet := make(map[string]bool)
	for _, r := range schema.Required {
		requiredSet[r] = true
	}

	// Sorted property names for deterministic output
	propNames := make([]string, 0, len(schema.Properties))
	for name := range schema.Properties {
		propNames = append(propNames, name)
	}
	sort.Strings(propNames)

	for _, name := range propNames {
		raw := schema.Properties[name]
		if raw.ReadOnly {
			continue
		}

		// Skip $schema meta fields
		if name == "$schema" {
			continue
		}

		// Capture ref info before resolving so we can name nested types.
		propRef := raw.Ref
		var itemsRef string
		if raw.Items != nil {
			itemsRef = raw.Items.Ref
		}
		prop := stringBranch(resolveRef(spec, raw))

		// Skip the `content` field - it's always emitted via the content_json
		// string path (see buildAPITools). This applies whether the schema is a
		// nested object, a $ref, or a discriminator/oneOf - the fallback
		// `schemaType` would otherwise mislabel oneOf as "string" and emit a
		// duplicate `Content` field in the input struct literal.
		if name == "content" {
			continue
		}

		// Skip free-form object fields (e.g., metadata: map[string]string) without a typed schema -
		// not representable as a typed MCP object param.
		if propRef == "" && schemaType(prop) == "object" && len(prop.Properties) == 0 {
			continue
		}

		// Property-level description wins over the resolved schema's description
		// (a $ref'd schema's description is generic, the property-level one is contextual).
		desc := raw.Desc
		if desc == "" {
			desc = prop.Desc
		}

		p := paramDef{
			Name:     name,
			GoName:   toPascalCase(name),
			Desc:     desc,
			Required: requiredSet[name] && bodyRequired,
			Enum:     prop.Enum,
		}
		if sfx := paramDescSuffix[name]; sfx != "" {
			p.Desc = strings.TrimSpace(p.Desc + " " + sfx)
		}

		// Handle ref'd object schemas as MCP object params, mapped to a hand-defined Go struct.
		if propRef != "" && schemaType(prop) == "object" {
			p.MCPType = "Object"
			p.GoType = "*client." + refTypeName(propRef)
			if opaqueFields[name] {
				p.Opaque = true
				p.GoType = "json.RawMessage"
			}
			p.Props = objectProps(spec, prop)
			if p.Desc == "" {
				p.Desc = name
			}
			params = append(params, p)
			continue
		}

		// Handle array-of-ref'd-object schemas as MCP array params.
		if schemaType(prop) == "array" && itemsRef != "" {
			p.MCPType = "Array"
			if opaqueFields[name] {
				p.Opaque = true
				p.GoType = "json.RawMessage"
			} else {
				p.GoType = "[]client." + refTypeName(itemsRef)
			}
			p.ItemsType = "object"
			p.Items = objectItems(spec, resolveRef(spec, schemaObj{Ref: itemsRef}))
			if p.Desc == "" {
				p.Desc = name
			}
			params = append(params, p)
			continue
		}

		// A string array is a []string on the client struct (tags on a
		// notification), an integer array a []int (snooze minutes). Arrays of
		// other primitives have no use yet and stay skipped below.
		if schemaType(prop) == "array" && prop.Items != nil {
			itemType := schemaType(resolveRef(spec, *prop.Items))
			if goType, ok := primitiveArrayTypes[itemType]; ok {
				p.MCPType = "Array"
				p.GoType = goType
				p.ItemsType = itemType
				if p.Desc == "" {
					p.Desc = name
				}
				params = append(params, p)
				continue
			}
		}

		// Skip remaining object-typed fields (free-form maps with additionalProperties).
		if schemaType(prop) == "object" || (prop.AdditionalProperties != nil && len(prop.Properties) == 0) {
			continue
		}

		// Skip array fields whose items are not ref'd schemas - no typed Go target available.
		if schemaType(prop) == "array" {
			continue
		}

		switch schemaType(prop) {
		case "integer", "number":
			p.MCPType = "Number"
			if p.Desc == "" {
				p.Desc = name
			}
			p.Desc = dropNullClearClause(p.Desc)
			// Add range info to description
			if prop.Minimum != nil || prop.Maximum != nil {
				rangeStr := ""
				if prop.Minimum != nil {
					rangeStr += "min: " + formatBound(*prop.Minimum)
				}
				if prop.Maximum != nil {
					if rangeStr != "" {
						rangeStr += ", "
					}
					rangeStr += "max: " + formatBound(*prop.Maximum)
				}
				p.Desc += " (" + rangeStr + ")"
			}
		case "boolean":
			p.MCPType = "Boolean"
		default:
			p.MCPType = "String"
		}

		if p.Desc == "" {
			p.Desc = name
		}

		params = append(params, p)
	}
	return params
}

// primitiveArrayTypes maps the item type of a primitive array body param to
// its field type on the client struct.
var primitiveArrayTypes = map[string]string{
	"string":  "[]string",
	"integer": "[]int",
}

// widgetContentSchema is the OpenAPI schema name whose `content` field carries
// widget (not activity) shape; named so a server-side rename surfaces here rather
// than silently flipping every widget tool to the activity description.
const widgetContentSchema = "WidgetContent"

// mergePatchNote is the shared wording for PATCH endpoints, kept in one place so
// the activity and widget descriptions can't drift apart.
const mergePatchNote = "PATCH applies RFC 7396 JSON Merge Patch semantics - only send the fields you want to change, null clears a field, absent preserves. "

// Template names, enum values and the image length caps are joined into the
// clauses below rather than spelled out inside them, so a parity test compares
// the list against the spec instead of parsing it back out of the finished
// sentence. Order is the order an agent reads.
var (
	// A widget created with a template the installed build cannot decode blanks
	// that build's entire widget list, so the five 1.6 additions were held back
	// until iOS 1.6.0 shipped.
	widgetTemplateNames = []string{
		"value", "progress", "status", "gauge", "stat_list",
		"trend", "countdown", "battery", "schedule", "flow", "heatmap",
	}
	// timer and countdown are one template: timer is the name the docs use,
	// countdown the one stored rows and responses still report, and the spec
	// maps both to the same schema.
	activityTemplateNames = []string{
		"generic", "timer", "countdown", "steps", "alert", "gauge",
		"timeline", "board", "log", "media", "approval", "checklist",
		"code", "queue",
	}
	countdownDirections = []string{"down", "up"}
	// The image trio is rejected outright on the wrong template (422, not a
	// silent drop), so the restriction leads the clause that carries it.
	imageTemplates      = []string{"generic", "media", "steps"}
	imageShapes         = []string{"poster", "square", "circle"}
	mediaPlaybackStates = []string{"playing", "paused", "stopped", "buffering"}
)

// A cap stated higher than the server enforces is a request the agent builds and
// the server rejects, so these are pinned to the spec by
// TestActivityImageFieldParity and TestActivityMediaFieldParity.
const (
	imageURLMaxLength       = 2048
	imageThumbhashMaxLength = 64

	// The 7-day ceiling ContentMedia puts on both position_seconds and
	// duration_seconds.
	mediaSecondsMax = 604800
)

// The widget clauses. Every WidgetContent property has to appear in one of them,
// which TestWidgetContentFieldParity enforces: this is prose rather than text
// generated from the schema, so refreshing openapi.yaml alone leaves a new server
// field undocumented - that is how device_sort reached agents invisible.
var (
	widgetTemplateEnumClause = "Fields: template (" + strings.Join(widgetTemplateNames, "|") + " - selects the layout), "
	widgetSharedFieldsClause = "value (number), label, unit, trend (up|down|flat arrow, annotates value and gauge), severity, min_value, max_value, icon, subtitle, subtitle_timer ({date [RFC 3339], style: timer|relative} - renders the subtitle slot as a self-updating timer, on any template), accent_color, background_color, text_color, tap_action ({url}), url_action, secondary_url_action. Template-specific: "

	widgetProgressClause  = "progress (value 0.0-1.0, or start_date + end_date to advance the bar on device between pushes; send both when you have them, older builds render value; segments 2-10 cuts the bar into that many equal pieces), "
	widgetStatusClause    = "status (checks: 1-20 {label (max 32, required), severity (info|warning|critical|success, lowercase, required)}, kept in the order sent and drawn as one mark per check with no label; VoiceOver, TalkBack and the app's detail screen read the labels. Set the tool's stale_after argument (not a content_json key) with checks, so a source that stops reporting shows as stale rather than as its last state. Keep sending the top-level label and severity (the worst check's) with checks: app builds released before checks draw only those, so a widget with checks alone is empty there), "
	widgetGaugeClause     = "gauge (value, min_value and max_value all required; segments 2-10 cuts the ring into that many parts instead of its four quarters), "
	widgetStatListClause  = "stat_list (stat_rows: 1-6 {label, value, unit, timer {date, style}, progress 0.0-1.0 draws a bar under the row; value stays the text shown}), "
	widgetTrendClause     = "trend (value plus points: 2-48 numbers oldest first; min_value/max_value fix the chart bounds, otherwise it auto-scales), "
	widgetCountdownClause = "countdown (end_date required, start_date fills a progress bar alongside it, expired_text replaces the counter once end_date passes), "
	widgetBatteryClause   = "battery (devices: 1-8 {name, level 0-100, charging, icon, color}; device_sort: up to 2 keys of {field: level|name, direction: asc|desc}, applied in order and reordering devices on write so the ones that matter land in the 2 a small widget shows), "
	widgetScheduleClause  = "schedule (periods: 1-48 {start [RFC 3339], value, level: low|medium|high}, strictly increasing by start), "
	widgetFlowClause      = "flow (flow: {inputs [up to 3], storage, output, exchange}, each a node of {rate, total, level, name, icon, color}; at least one node required), "
	widgetHeatmapClause   = "heatmap (needs iOS 1.30.0; cells: 7-154 daily values oldest first, the last one today, or the day of end_date when set; null for a day without data, at least one number; min_value/max_value fix the scale, otherwise 0 to the largest cell, and clients draw five intensity bands across it)."
	// Older builds ignore both keys, so the gate is the server's 422 alone.
	widgetGatedClause = " segments (progress and gauge only) and checks (status only) are a 422 widget.content_invalid on any other template, and an update_widget that moves a widget holding either to another template is refused unless the same call clears it with null; on update_widget null clears them and a key left out keeps them."
	// The spec types style and density as plain strings and names their values
	// only in prose, so there is no enum to hold this to. The hosted server
	// withholds the 422 detail, so the allowed values have to be here.
	widgetStyleClause = " style (standard|bold|classic, any template): the look the device draws. Leave it out unless the user asks for a look: without it the user's own pick in the app applies (standard when there is none), and a style sent here overrides that pick. style_by_size ({small|medium|large|lock_screen: look}) overrides style at those sizes, and density (auto|compact|comfortable) with density_by_size (same keys) sets the stat_list row density the same way. Any other value or size key, or density on another template, is a 422 widget.content_invalid. On update_widget null clears any of them (\"\" also clears style and density), a by-size object replaces the whole stored map, and a template change away from stat_list is refused while density or density_by_size is stored unless the same call clears them; create_widget replaces the whole content, so re-sending it without these fields clears them too."
)

// The activity clauses. The media fields are template-gated the same way the
// image trio is (422 elsewhere), which the media clause says in prose;
// TestActivityMediaFieldParity checks every ContentMedia-only property is named
// in activityMediaClause, and every control slot in activityMediaControlsClause.
// The two are separate because favorite and volume appear on both sides, so one
// combined clause let the top-level documentation be deleted and still match.
var (
	activityTemplateEnumClause = "Fields: template (" + strings.Join(activityTemplateNames, "|") + "), "
	activitySharedFieldsClause = "progress (0.0-1.0), state, icon, subtitle, compact_label (up to 4 characters shown on the left of the compact Dynamic Island in place of the icon, steps ring or timeline stack; trimmed server-side; needs app 1.14.0), compact_trailing_label (up to 4 characters) and compact_trailing_icon (SF Symbol or mdi: name, max 128, letters, digits and . - _ : only) (shown on the right of the compact Dynamic Island in place of the template's own value there, e.g. step count or name, ETA, timer clock; the label wins in the Dynamic Island when both are set; the Mac notch draws the icon either way; the minimal presentation ignores both; trimmed server-side; needs app 1.19.1), remaining_time (seconds), accent_color, background_color, text_color, plus three tap targets every template takes: tap_action {url, foreground, method, headers, body} makes the whole card tappable, url_action and secondary_url_action take that shape plus title and icon and draw buttons, and the legacy url / secondary_url strings still work but lose to them. "

	activityTimingClause        = "Timing (generic, steps, and timer counting down): end_date [unix timestamp], start_date, duration as integer seconds (60) or string (\"60s\", \"1h30m\") which sets both from now; end_date wins when both are sent. live_progress (generic, steps) animates the bar and ETA on device between pushes instead of a static fill, needs end_date, and has to be re-anchored on each step change. Template-specific: "
	activityCountdownClause     = "timer (also sent as countdown, the name responses report; direction: " + strings.Join(countdownDirections, "|") + ", default down. Down counts to end_date and takes warning_threshold, completion_message, alarm, snooze_seconds (60-3600, default 300; how far the /snooze action and iOS AlarmKit snooze extend the timer, only with alarm). Up counts up from start_date [defaults to now, may be in the past] and 422s on any of those and on end_date or duration; nothing has to be pushed while it runs, and ending it freezes the clock. goal [up only, integer seconds or a string like \"2h\"] fills the ruler, then the card turns orange and keeps counting as overtime. show_ruler [bool, default true]. paused [write-only, either direction: true pauses, false resumes; re-sending the current state changes nothing unless end_date or duration comes with it: counting down, those set a new window, which drops the earlier pause; sent to an ended timer it changes nothing, and neither does a re-sent end_date there; a countdown that ran out but has not ended yet cannot be paused (422); the clock state comes back as the server-kept paused_at and, counting up, paused_seconds]. Counting up and pausing need iOS app 1.19.0 or later and older builds show neither, so always set state), "
	activityStepsClause         = "steps (current_step, total_steps, step_labels, step_rows [per-step row index, 1-10, for multi-row layouts], step_weights [relative widths, one positive number per step], step_colors [named or hex, empty entries fall back to accent_color]), "
	activityAlertClause         = "alert (severity: critical|warning|info, fired_at, severity_label), "
	activityGaugeClause         = "gauge (value, min_value, max_value, unit, decimals, thresholds [up to 4 {value (required), color, label (max 12)}: exactly one inside min_value..max_value is drawn as the target next to the value, e.g. \"-> 21 degC\", so leave the target out of state; two or more are drawn as zone marks only; one outside the range is accepted and not drawn; thresholds need iOS 1.34.0 or Android 1.8.0, older builds ignore them and show no target]), "
	activityTimelineClause      = "timeline (value as {key:number}, history as {key:[{timestamp,value}]}, unit, units [per series, keyed to value keys], primary_series [the series driving the headline number], scale, decimals, smoothing, thresholds), "
	activityBoardClause         = "board (tiles: 1-4 labeled tiles, each {label, value [string], unit, icon, color, trend [up|down|flat], url_action [button shape above]}, replaced wholesale per update), "
	activityLogClause           = "log (lines: 1-20 newest-first entries, each {text, at [unix seconds], level [info|warn|error]}, replaced wholesale per update; the server also keeps a read-only rolling log_backlog, fetch it via get_activity include_log_backlog), "
	activityMediaClause         = "media (remote player card, needs iOS 1.9.0, older builds show the generic card; these fields are 422 on any other template: media_title [track/episode, the big line; subtitle is the artist/show, the activity name the source device], playback_state [" + strings.Join(mediaPlaybackStates, "|") + ", default paused; only playing ticks the scrubber on device], position_seconds [0-" + strconv.Itoa(mediaSecondsMax) + " (7 days), playhead at position_at, which defaults to the receive time and has to fall within the last 12h and at most 5min ahead; a patch carrying only position is a low-priority coalescable update], duration_seconds [0-" + strconv.Itoa(mediaSecondsMax) + ", omit for live streams and radio: indeterminate bar, elapsed still ticks], volume [0-1, thin bar between the volume buttons], favorite [bool, filled heart], "
	activityMediaControlsClause = "controls [{previous, play_pause, play, pause, next, stop, favorite, volume_down, volume_up: each {url, method, headers, body}, plus extra: up to 3 {url, icon (required), title}}; http(s) control URLs are always silent webhooks (method defaults to POST, foreground is rejected), custom schemes open that app; on PATCH controls deep-merges, a null slot removes that button, extra is replaced wholesale]). "
	activityApprovalClause      = "approval (a question card, the question rides state; these fields are 422 on any other template: options [required, 2-4 answer buttons, each {id (unique slug, max 64), title (max 24, required), style (primary|secondary|destructive, default first-primary-rest-secondary), icon (required at 3+ options), authentication_required (bool, default false: the phone asks for a device unlock before the option fires; app builds that predate it stay one-tap), url, method, headers, body}; an http(s) option is always a silent webhook, foreground rejected, empty method filled with POST; OMIT url for the server-recorded form - the server fills a signed answer URL, records the first tap in the read-only answer {option, at, by} field, pushes it to every device and, on a single question or the last step, ends the activity shortly after (dismissal_ttl sets how long the answered card lingers); poll get_activity or use wait_for_answer to read the outcome], source [producer badge, max 24], details [max 2 rows {label (max 24), value (max 64)}], on_expire [an option id or none, needs end_date; recorded as the answer with by=expired when the deadline passes, and the card ends], step and step_count [both or neither, 1 <= step <= step_count <= 10: one card asks several questions in turn behind a 2/3 counter. Wait for the answer, then PATCH step+1 with the next question in state and its options. An answer before the last step keeps the card ongoing; when no next step comes within 10 minutes, or end_date passes first, the server ends it with that answer. end_date and on_expire are one deadline for the whole walk. Keep the activity name generic (iOS cannot change it in place) and give url options a different url or body per step, since only url-less options get fresh answer URLs]; options and details replace wholesale on PATCH; a changed option set or a changed step starts a new round and clears the stored answer, an identical re-send on the same step keeps it; url_action, secondary_url_action, alarm and snooze_seconds are rejected on this template). "
	activityChecklistClause     = "checklist (a short list the user ticks off from the card, needs iOS 1.30.0, older builds show the generic card with nothing to tick; items is 422 on any other template: items [required, 1-8 {id (unique, 1-16 of A-Z a-z 0-9 _ -), label (max 40, required), checked (bool, default false)}, replaced wholesale on PATCH (send the full list); an item whose id is already stored keeps its stored tick when checked is omitted (except on an update that restarts an ended checklist, which starts unticked), true or false sets it]. The server records each tap in the item's checked and pushes it to every device; once every item is checked it ends the activity a few seconds later (unticking first keeps it open). auto_end (bool, checklist and queue only, default true): false keeps a fully ticked list ongoing, the card reading \"All done\", until you end it; omitting it on an update keeps the stored value, null resets it to true, and switching it back to true on a fully ticked list ends it after the same delay. Read ticks with get_activity, or wait_for_answer to block until one lands. Do not send progress or state: the server fills them (checked/total and \"3 of 8\", what older app builds show on the generic card) and replaces any value sent; url, secondary_url, url_action, secondary_url_action, alarm and other templates' own fields are rejected, and tick_url is a read-only, server-owned signed URL the devices tick through). "
	activityCodeClause          = "code (a one-line code to type in or show, e.g. a locker pickup, a door or a login code; needs iOS 1.34.0 or Android 1.8.0, older builds show the generic card with the code as its state line; code, qr and sensitive are 422 on any other template: code [required, 1-16 characters, one line, drawn exactly as sent, spaces and dashes included], qr [optional, at most 84 bytes, drawn as a QR code beside the code on the Lock Screen only], end_date [unix timestamp the card counts down to; the server ends the activity by itself when it passes, so there is nothing to send then; dismissal_ttl, else ended_ttl, sets how long the expired card stays], sensitive [bool, default false: only the PushWard app and the Mac notch show the code; the Lock Screen shows dots, the Dynamic Island never shows it, Android hides the whole card while the phone is locked, and it never reaches the watch or any alert; it is not encryption]. An update whose code differs from the stored one is the exception to absent preserves: it drops the stored qr and end_date unless it sends them, so send both with every new code that has them (the same code keeps them). sensitive stays across a new code, but a card deleted and created again, or moved to another template and back, starts with it false, so a private code carries sensitive: true on every send. The card has no buttons: url, secondary_url, url_action, secondary_url_action, alarm and live_progress are rejected, tap_action works; get_activity shows a live_progress true on a card with end_date, the server's own fill for older builds, so leave it out of content you send back. Do not send progress, state or start_date: the server fills them (0; the code, or when sensitive the subtitle, else the activity name; when the code was first sent) and replaces any value sent. Every code change is a high-priority push, so update only when the code does). "
	activityQueueClause         = "queue (1-8 rows that each move on their own, e.g. downloads or parallel CI jobs; needs iOS 1.34.0 or Android 1.8.0, older builds show the generic card; rows, row_progress and order are 422 on any other template: rows [required, 1-8 {label (max 40, required), status (active|pending|done|failed, default active), progress (0.0-1.0, drawn on active and failed rows), value (max 16, short text at the row's end such as a speed or a size)}, replaced wholesale on PATCH (send the full list)], row_progress (bar|ring, default bar: a bar under each row, three rows on the Lock Screen; a ring beside each row fits four), order (sender|status, default sender keeps your order; status puts failed rows first, then active, pending and done, your order inside each group). A PATCH that changes only rows' progress or value is a low-priority, coalescable push; a status, label or row-count change goes out at once. Once every row is done the server ends the activity a few seconds later (a failed row never counts as done); auto_end false keeps it open, the card reading \"All done\", until you end it. url_action draws one button under the rows, which then fit fewer; tiles, lines, items, live_progress, alarm and the image fields are rejected. Do not send progress or state: the server fills them (the mean over the rows, done 1 and pending 0, and \"3 of 7\", the done count) and replaces any value sent. A queue records no answer, so wait_for_answer refuses it). "
	activityImageClause         = "Images (" + strings.Join(imageTemplates, "|") + " only, 422 elsewhere; each works alone): image_url (https, " + "max " + strconv.Itoa(imageURLMaxLength) + ", host required, no user:pass@; fetched by the device, not the server, so it must be publicly reachable), image_shape (" + strings.Join(imageShapes, "|") + ", default square), image_thumbhash (padded standard-alphabet base64 ThumbHash, ~28 chars, " + "max " + strconv.Itoa(imageThumbhashMaxLength) + "; the blur until the image loads)."
)

// contentJSONDesc returns the description for a tool's content_json parameter.
// The activity and widget content schemas are disjoint (different template enums),
// so a single shared string misleads agents into sending the wrong shape - which
// the server then rejects. Only WidgetContent is additionalProperties:false; the
// activity Content* schemas take anything and lean on server-side validation
// instead, which is why a field on the wrong activity template comes back as a
// 422 rather than a schema error. POST create endpoints require the full content
// object; PATCH endpoints apply RFC 7396 merge-patch.
func contentJSONDesc(isWidget bool, method string) string {
	patch := method == http.MethodPatch
	if isWidget {
		lead := "Widget content as a JSON object. "
		if patch {
			lead += mergePatchNote
		} else {
			lead += "Send the full content object (template is required). "
		}
		return lead + widgetTemplateEnumClause + widgetSharedFieldsClause +
			widgetProgressClause + widgetStatusClause + widgetGaugeClause + widgetStatListClause +
			widgetTrendClause + widgetCountdownClause + widgetBatteryClause +
			widgetScheduleClause + widgetFlowClause + widgetHeatmapClause + widgetGatedClause + widgetStyleClause
	}
	lead := "Activity content as JSON object. "
	if patch {
		lead += mergePatchNote
	}
	return lead + activityTemplateEnumClause + activitySharedFieldsClause +
		activityTimingClause + activityCountdownClause + activityStepsClause + activityAlertClause +
		activityGaugeClause + activityTimelineClause + activityBoardClause +
		activityLogClause + activityMediaClause + activityMediaControlsClause +
		activityApprovalClause + activityChecklistClause + activityCodeClause + activityQueueClause +
		activityImageClause
}

// objectItems is the item schema of an array of objects for mcp.Items: the
// properties objectProps gives an object param, plus the ones every item must
// carry (an action without id or title is refused).
func objectItems(spec *openAPISpec, s schemaObj) map[string]any {
	items := map[string]any{"type": "object"}
	if props := objectProps(spec, s); props != nil {
		items["properties"] = props
	}
	if len(s.Required) > 0 {
		items["required"] = slices.Clone(s.Required)
	}
	return items
}

// objectProps is an object schema's properties as a JSON Schema map for
// mcp.Properties: each property's type, array item type, item and length
// caps and description. One level deep; nested objects stay a bare "object".
func objectProps(spec *openAPISpec, s schemaObj) map[string]any {
	if len(s.Properties) == 0 {
		return nil
	}
	props := make(map[string]any, len(s.Properties))
	for name, raw := range s.Properties {
		if raw.ReadOnly || name == "$schema" {
			continue
		}
		prop := resolveRef(spec, raw)
		def := map[string]any{"type": schemaType(prop)}
		if prop.Items != nil {
			def["items"] = map[string]any{"type": schemaType(resolveRef(spec, *prop.Items))}
		}
		if prop.MaxItems != nil {
			def["maxItems"] = *prop.MaxItems
		}
		// The prose often leaves the cap out (an action's description says
		// nothing of its 256), and the hosted server withholds the 422 detail.
		if prop.MaxLength != nil {
			def["maxLength"] = *prop.MaxLength
		}
		if desc := raw.Desc; desc != "" {
			def["description"] = asciiReplacer.Replace(desc)
		} else if prop.Desc != "" {
			def["description"] = asciiReplacer.Replace(prop.Desc)
		}
		if len(prop.Enum) > 0 {
			def["enum"] = prop.Enum
		}
		props[name] = def
	}
	return props
}

// goLiteral renders v (the maps, slices, strings and ints objectProps builds)
// as Go source with sorted map keys, so the generated file is deterministic.
func goLiteral(v any) string {
	switch v := v.(type) {
	case map[string]any:
		keys := make([]string, 0, len(v))
		for k := range v {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		parts := make([]string, 0, len(keys))
		for _, k := range keys {
			parts = append(parts, fmt.Sprintf("%q: %s", k, goLiteral(v[k])))
		}
		return "map[string]any{" + strings.Join(parts, ", ") + "}"
	case []string:
		parts := make([]string, len(v))
		for i, e := range v {
			parts[i] = fmt.Sprintf("%q", e)
		}
		return "[]string{" + strings.Join(parts, ", ") + "}"
	case string:
		return fmt.Sprintf("%q", v)
	case int:
		return strconv.Itoa(v)
	default:
		panic(fmt.Sprintf("goLiteral: unsupported %T", v))
	}
}

func resolveRef(spec *openAPISpec, s schemaObj) schemaObj {
	if s.Ref == "" {
		return s
	}
	// Parse #/components/schemas/Foo
	parts := strings.Split(s.Ref, "/")
	if len(parts) < 4 {
		return s
	}
	name := parts[len(parts)-1]
	if resolved, ok := spec.Components.Schemas[name]; ok {
		return resolved
	}
	return s
}

// refTypeName extracts the schema name from a #/components/schemas/Foo $ref.
func refTypeName(ref string) string {
	parts := strings.Split(ref, "/")
	if len(parts) == 0 {
		return ""
	}
	return parts[len(parts)-1]
}

// The REST API takes a tri-state on some fields (omit / null / number), but a number
// param can't carry null: the JSON Schema type rejects it, and GetFloat can't tell a null
// argument from an omitted one, so the field stays nil and the server keeps the old value.
// Rewrite the clause rather than advertise a clear that this tool can't deliver. The spec
// spells it two ways - the activity TTLs say "Tri-state", stale_after tacks it onto the
// sentence - so both spellings get matched.
var (
	nullClearClauseRe = regexp.MustCompile(`Tri-state: omit to keep, null to clear, number to set\.`)
	nullClearsItRe    = regexp.MustCompile(`;\s*null clears it\.`)
)

func dropNullClearClause(desc string) string {
	desc = nullClearClauseRe.ReplaceAllString(desc, "Omit to keep the current value.")
	return nullClearsItRe.ReplaceAllString(desc, ". Omit to keep the current value.")
}

// formatBound renders a numeric min/max bound without scientific notation, so a
// max of 2592000 reads as "2592000" rather than "2.592e+06". Integral values lose
// their trailing ".0"; fractional values keep their digits.
func formatBound(v float64) string {
	return strconv.FormatFloat(v, 'f', -1, 64)
}

// stringBranch turns a string-or-integer oneOf (notification level) into a
// string enum. Its string branch lists every value the API takes, numbers
// included, and the tools read these params with GetString, so a tool that
// advertised anything looser would lose a bare number without an error.
func stringBranch(s schemaObj) schemaObj {
	for _, b := range s.OneOf {
		if s.Type == nil && b.Type == "string" && len(b.Enum) > 0 {
			s.Type, s.Enum = b.Type, b.Enum
		}
	}
	return s
}

func schemaType(s schemaObj) string {
	switch v := s.Type.(type) {
	case string:
		return v
	case []any:
		for _, t := range v {
			if ts, ok := t.(string); ok && ts != "null" {
				return ts
			}
		}
	}
	if s.Format == "int64" || s.Format == "int32" || s.Format == "float" || s.Format == "double" {
		return "number"
	}
	return "string"
}

// ---------- Relay tool building ----------

// Providers where the OpenAPI spec uses flat JSON properties (no $ref nesting).
// These get individual typed parameters.
func isFlat(spec *openAPISpec, schema schemaObj) bool {
	schema = resolveRef(spec, schema)
	if len(schema.Properties) == 0 {
		return false
	}
	// Count non-meta properties and check for $ref
	count := 0
	for name, prop := range schema.Properties {
		if name == "$schema" {
			continue
		}
		if prop.Ref != "" {
			return false // nested object
		}
		if prop.Items != nil && prop.Items.Ref != "" {
			return false // array of nested objects
		}
		count++
	}
	return count <= 12
}

// handwrittenRelayRoutes are relay path segments whose tool name a hand-written
// tool in internal/tools/composite.go already takes. /universal is hidden from
// the relay's spec; if it ever appears, relay_universal must not be generated.
var handwrittenRelayRoutes = map[string]bool{
	"universal": true,
}

func buildRelayTools(spec *openAPISpec) []toolDef {
	var tools []toolDef

	for path, item := range spec.Paths {
		for _, op := range item {
			if op.OperationID == "" {
				continue
			}

			provider := strings.TrimPrefix(path, "/")
			// Multi-segment routes (e.g. the OpsGenie-shaped /truenas/v2/alerts
			// and its /{id} DELETE) carry path params the flat tool template
			// cannot express, and their paths do not form valid Go identifiers.
			// Providers are single-segment by convention; skip everything else.
			// The root route (POST /) is no provider: it hands a payload to the
			// route of the provider that sent it, or to the universal route, and
			// the hand-written relay_universal posts there.
			if provider == "" || strings.ContainsAny(provider, "/{") || handwrittenRelayRoutes[provider] {
				continue
			}
			t := toolDef{
				Name:        "relay_" + provider,
				FuncName:    "Relay" + toPascalCase(provider),
				Description: firstNonEmpty(op.Summary, op.Description),
				IsRelay:     true,
				Provider:    provider,
			}

			if op.RequestBody != nil {
				if ct, ok := op.RequestBody.Content["application/json"]; ok {
					schema := resolveRef(spec, ct.Schema)
					if isFlat(spec, schema) {
						// The relay handler builds its body from strings,
						// numbers and booleans only; an array param would be
						// advertised and then dropped.
						t.Params = slices.DeleteFunc(schemaToParams(spec, schema, false), func(p paramDef) bool { return p.MCPType == "Array" })
					} else {
						t.PayloadJSON = true
						// Build a description hint from schema
						t.Description += ". Pass the full JSON payload."
					}
				} else {
					// octet-stream (Radarr, Sonarr, Prowlarr)
					t.PayloadJSON = true
					t.Description += ". Pass the full JSON payload (eventType determines the shape)."
				}
			}

			t.QueryParams = queryParamDefs(spec, op)

			tools = append(tools, t)
		}
	}

	sort.Slice(tools, func(i, j int) bool { return tools[i].Name < tools[j].Name })
	return tools
}

// queryParamDefs turns an operation's query parameters (the relay's URL
// overrides: channels, priority, ack, template, widget, ...) into tool args, by
// way of a flat schema so they map the way flat body fields do.
func queryParamDefs(spec *openAPISpec, op operation) []paramDef {
	query := schemaObj{Properties: map[string]schemaObj{}}
	for _, p := range op.Parameters {
		if p.In != "query" {
			continue
		}
		s := p.Schema
		s.Desc = firstNonEmpty(p.Desc, s.Desc)
		query.Properties[p.Name] = s
	}
	return schemaToParams(spec, query, false)
}

// relayGen is the relay template's input: the provider tools, and the query
// args of the root route (POST /) that the hand-written relay_universal takes.
type relayGen struct {
	Tools []toolDef
	Root  []paramDef
}

func buildRelayGen(spec *openAPISpec) relayGen {
	return relayGen{Tools: buildRelayTools(spec), Root: queryParamDefs(spec, spec.Paths["/"]["post"])}
}

// relayArgCollisions returns "tool.arg" for every query parameter whose name a
// body field or payload_json already takes as a tool arg: one arg cannot feed
// both the body and the URL.
func relayArgCollisions(tools []toolDef) []string {
	var out []string
	for _, t := range tools {
		taken := map[string]bool{"payload_json": t.PayloadJSON}
		for _, p := range t.Params {
			taken[p.Name] = true
		}
		for _, p := range t.QueryParams {
			if taken[p.Name] {
				out = append(out, t.Name+"."+p.Name)
			}
		}
	}
	return out
}

// ---------- template rendering ----------

// asciiReplacer rewrites the Unicode "tells" that ride in on upstream OpenAPI
// descriptions (em/en dashes, arrows, math symbols, smart quotes, invisible
// whitespace) into plain ASCII, so the generated tool descriptions read like
// hand-written text and stay grep-clean.
var asciiReplacer = strings.NewReplacer(
	"\u2014", "-", // em dash
	"\u2013", "-", // en dash
	"\u2192", "->", // rightwards arrow
	"\u2026", "...", // ellipsis
	"\u2264", "<=", // less-than or equal
	"\u2265", ">=", // greater-than or equal
	"\u00d7", "x", // multiplication sign
	"\u00b0", "deg", // degree sign
	"\u00a7", "section ", // section sign
	"\u2018", "'", "\u2019", "'", // single curly quotes
	"\u201c", "\"", "\u201d", "\"", // double curly quotes
	"\u00a0", " ", // non-breaking space
	"\u200b", "", "\u200c", "", "\u200d", "", // zero-width space/joiner
	"\ufeff", "", // BOM / zero-width no-break
	"\u00ad", "", // soft hyphen
)

var funcMap = template.FuncMap{
	"quote":     func(s string) string { return fmt.Sprintf("%q", asciiReplacer.Replace(s)) },
	"hasEnum":   func(p paramDef) bool { return len(p.Enum) > 0 },
	"goLiteral": func(v map[string]any) string { return goLiteral(v) },
	"enumList": func(p paramDef) string {
		quoted := make([]string, len(p.Enum))
		for i, e := range p.Enum {
			quoted[i] = fmt.Sprintf("%q", e)
		}
		return strings.Join(quoted, ", ")
	},
	// A spec without numeric or boolean query params must not import strconv unused.
	"needsStrconv": func(g relayGen) bool {
		lists := [][]paramDef{g.Root}
		for _, t := range g.Tools {
			lists = append(lists, t.QueryParams)
		}
		for _, l := range lists {
			for _, p := range l {
				if p.MCPType != "String" {
					return true
				}
			}
		}
		return false
	},
	"allParams": func(t toolDef) []paramDef {
		return append(slices.Clone(t.PathParams), t.Params...)
	},
	"pathWithParams": func(t toolDef) string {
		if len(t.PathParams) == 0 {
			return fmt.Sprintf("%q", t.Path)
		}
		// Convert /activities/{slug} to fmt.Sprintf("/activities/%s", slug)
		result := t.Path
		var args []string
		for _, p := range t.PathParams {
			result = strings.ReplaceAll(result, "{"+p.Name+"}", "%s")
			args = append(args, "param"+p.GoName)
		}
		return fmt.Sprintf("fmt.Sprintf(%q, %s)", result, strings.Join(args, ", "))
	},
}

var apiToolsTemplate = template.Must(template.New("api").Funcs(funcMap).Parse(`// Code generated by cmd/generate. DO NOT EDIT.

package tools

import (
	"context"
	"encoding/json"
	"math"

	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"

	"github.com/mac-lucky/pushward-mcp/internal/client"
)
{{ define "objectField" -}}
{{- if .Required }}
	if _, ok := req.GetArguments()[{{ quote .Name }}]; !ok {
		return mcp.NewToolResultError("missing required parameter: {{ .Name }}"), nil
	}
{{- end }}
	if v, ok := req.GetArguments()[{{ quote .Name }}]; ok && v != nil {
{{- if .Opaque }}
		// An empty object is skipped like an omitted one: some clients fill
		// every optional object param, and an empty one would not mean what the caller asked for.
		if m, isMap := v.(map[string]any); !isMap || len(m) > 0 {
			buf, err := json.Marshal(v)
			if err != nil {
				return mcp.NewToolResultError("encoding {{ .Name }}: " + err.Error()), nil
			}
			// Forward opaque JSON - server is the source of truth for the
			// {{ .Name }} schema, so new fields don't require an MCP rebuild.
			input.{{ .GoName }} = json.RawMessage(buf)
		}
{{- else }}
		buf, err := json.Marshal(v)
		if err != nil {
			return mcp.NewToolResultError("encoding {{ .Name }}: " + err.Error()), nil
		}
		var parsed {{ .GoType }}
		if err := json.Unmarshal(buf, &parsed); err != nil {
			return mcp.NewToolResultError("parsing {{ .Name }}: " + err.Error()), nil
		}
		input.{{ .GoName }} = parsed
{{- end }}
	}
{{- if .Nullable }}
	{
		// clear_{{ .Name }} (or a literal null) sends null, which clears the
		// field in the merge patch; omitted keeps it.
		v, present := req.GetArguments()[{{ quote .Name }}]
		clearIt := false
		if _, set := req.GetArguments()[{{ quote (print "clear_" .Name) }}]; set {
			b, err := req.RequireBool({{ quote (print "clear_" .Name) }})
			if err != nil {
				return mcp.NewToolResultError("clear_{{ .Name }} must be true or false"), nil
			}
			clearIt = b
		}
		if clearIt && len(input.{{ .GoName }}) > 0 {
			return mcp.NewToolResultError("{{ .Name }} and clear_{{ .Name }} cannot be used together"), nil
		}
		if clearIt || (present && v == nil) {
			input.{{ .GoName }} = json.RawMessage("null")
		}
	}
{{- end }}
{{- end }}
{{ define "arrayField" -}}
{{- if .Required }}
	if _, ok := req.GetArguments()[{{ quote .Name }}]; !ok {
		return mcp.NewToolResultError("missing required parameter: {{ .Name }}"), nil
	}
{{- end }}
	if v, ok := req.GetArguments()[{{ quote .Name }}]; ok && v != nil {
		buf, err := json.Marshal(v)
		if err != nil {
			return mcp.NewToolResultError("encoding {{ .Name }}: " + err.Error()), nil
		}
{{- if .Opaque }}
		// Forward opaque JSON - server is the source of truth for the
		// {{ .Name }} schema, so new fields don't require an MCP rebuild.
		input.{{ .GoName }} = json.RawMessage(buf)
{{- else }}
		var parsed {{ .GoType }}
		if err := json.Unmarshal(buf, &parsed); err != nil {
			return mcp.NewToolResultError("parsing {{ .Name }}: " + err.Error()), nil
		}
		input.{{ .GoName }} = parsed
{{- end }}
	}
{{- end }}
{{ define "boolField" -}}
// Send the field only when the caller supplied a real boolean, so an omitted
// (or null) value inherits the server-side default - e.g. push defaults to
// true - instead of being forced to false. RequireBool errors on absent, null,
// or non-bool input; assign only on success. Requires a *bool client field.
if v, err := req.RequireBool({{ quote .Name }}); err == nil {
	input.{{ .GoName }} = &v
}
{{- end }}
func registerAPITools(s *mcpserver.MCPServer, api *client.APIClient) {
{{- range . }}

	// {{ .Name }}
	s.AddTool(
		mcp.NewTool({{ quote .Name }},
			mcp.WithDescription({{ quote .Description }}),
			// All four hints are set (see hintsFor in cmd/generate): an unset
			// one falls back to mcp-go's destructive, non-idempotent default.
			mcp.WithReadOnlyHintAnnotation({{ .Hints.ReadOnly }}),
			mcp.WithDestructiveHintAnnotation({{ .Hints.Destructive }}),
			mcp.WithIdempotentHintAnnotation({{ .Hints.Idempotent }}),
			mcp.WithOpenWorldHintAnnotation({{ .Hints.OpenWorld }}),
{{- range .PathParams }}
			mcp.WithString({{ quote .Name }},
				mcp.Required(),
				mcp.Description({{ quote .Desc }}),
			),
{{- end }}
{{- range .Params }}
{{- if eq .MCPType "Array" }}
			mcp.WithArray({{ quote .Name }},
{{- if .Required }}
				mcp.Required(),
{{- end }}
				mcp.Description({{ quote .Desc }}),
{{- if .Items }}
				mcp.Items({{ goLiteral .Items }}),
{{- else }}
				mcp.Items(map[string]any{"type": {{ quote .ItemsType }}}),
{{- end }}
			),
{{- else if eq .MCPType "Object" }}
			mcp.WithObject({{ quote .Name }},
{{- if .Required }}
				mcp.Required(),
{{- end }}
				mcp.Description({{ quote .Desc }}),
{{- if .Props }}
				mcp.Properties({{ goLiteral .Props }}),
{{- end }}
			),
{{- if .Nullable }}
			mcp.WithBoolean({{ quote (print "clear_" .Name) }},
				mcp.Description({{ quote (print "Set true to clear " .Name " (null in the API). Cannot be combined with " .Name ".") }}),
			),
{{- end }}
{{- else }}
			mcp.With{{ .MCPType }}({{ quote .Name }},
{{- if .Required }}
				mcp.Required(),
{{- end }}
				mcp.Description({{ quote .Desc }}),
{{- if hasEnum . }}
				mcp.Enum({{ enumList . }}),
{{- end }}
			),
{{- end }}
{{- end }}
{{- if .ContentJSON }}
			mcp.WithString("content_json",
				mcp.Required(),
				mcp.Description({{ quote .ContentDesc }}),
			),
{{- end }}
		),
		func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return handle{{ .FuncName }}(ctx, req, api)
		},
	)
{{- end }}
}
{{ range . }}
func handle{{ .FuncName }}(ctx context.Context, req mcp.CallToolRequest, api *client.APIClient) (*mcp.CallToolResult, error) {
{{- range .PathParams }}
	param{{ .GoName }}, err := req.RequireString({{ quote .Name }})
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
{{- end }}
{{- if and .HasBody (not .ContentJSON) }}
{{- range .Params }}
{{- if and .Required (eq .MCPType "String") }}
	param{{ .GoName }}, err := req.RequireString({{ quote .Name }})
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
{{- end }}
{{- end }}
	input := client.{{ .FuncName }}Input{
{{- range .Params }}
{{- if and .Required (eq .MCPType "String") }}
		{{ .GoName }}: param{{ .GoName }},
{{- end }}
{{- end }}
	}
{{- range .Params }}
{{- if eq .MCPType "String" }}
{{- if not .Required }}
	if v, err := optionalString(req, {{ quote .Name }}); err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	} else if v != "" {
		input.{{ .GoName }} = v
	}
{{- end }}
{{- else if eq .MCPType "Number" }}
{{- if .Required }}
	param{{ .GoName }}, err := req.RequireFloat({{ quote .Name }})
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	input.{{ .GoName }} = &param{{ .GoName }}
{{- else }}
	if v := req.GetFloat({{ quote .Name }}, math.NaN()); !math.IsNaN(v) {
		input.{{ .GoName }} = &v
	}
{{- end }}
{{- else if eq .MCPType "Boolean" }}
	{{ template "boolField" . }}
{{- else if eq .MCPType "Object" }}
	{{- template "objectField" . }}
{{- else if eq .MCPType "Array" }}
	{{- template "arrayField" . }}
{{- end }}
{{- end }}
{{- end }}
{{- if .ContentJSON }}
	contentStr, err := req.RequireString("content_json")
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	if !isJSONObject(contentStr) {
		return mcp.NewToolResultError("content_json must be a JSON object"), nil
	}
{{- range .Params }}
{{- if eq .MCPType "String" }}
{{- if .Required }}
	param{{ .GoName }}, err := req.RequireString({{ quote .Name }})
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
{{- end }}
{{- end }}
{{- end }}
	input := client.{{ .FuncName }}Input{
{{- range .Params }}
{{- if and .Required (eq .MCPType "String") }}
		{{ .GoName }}: param{{ .GoName }},
{{- end }}
{{- end }}
		Content: json.RawMessage(contentStr),
	}
{{- range .Params }}
{{- if and (not .Required) (eq .MCPType "String") }}
	if v, err := optionalString(req, {{ quote .Name }}); err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	} else if v != "" {
		input.{{ .GoName }} = v
	}
{{- else if and (not .Required) (eq .MCPType "Number") }}
	if v := req.GetFloat({{ quote .Name }}, math.NaN()); !math.IsNaN(v) {
		input.{{ .GoName }} = &v
	}
{{- else if and (not .Required) (eq .MCPType "Boolean") }}
	{{ template "boolField" . }}
{{- else if eq .MCPType "Object" }}
	{{- template "objectField" . }}
{{- else if eq .MCPType "Array" }}
	{{- template "arrayField" . }}
{{- end }}
{{- end }}
{{- end }}

{{- if eq .Method "GET" }}
{{- if len .PathParams | eq 0 }}
	raw, err := api.{{ .FuncName }}(ctx)
{{- else }}
	raw, err := api.{{ .FuncName }}(ctx, {{ range .PathParams }}param{{ .GoName }}, {{ end }})
{{- end }}
{{- else if eq .Method "DELETE" }}
	err = api.{{ .FuncName }}(ctx, {{ range .PathParams }}param{{ .GoName }}, {{ end }})
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	return mcp.NewToolResultText("deleted successfully"), nil
{{- else }}
{{- if len .PathParams | eq 0 }}
	raw, err := api.{{ .FuncName }}(ctx, input)
{{- else }}
	raw, err := api.{{ .FuncName }}(ctx, {{ range .PathParams }}param{{ .GoName }}, {{ end }}input)
{{- end }}
{{- end }}
{{- if ne .Method "DELETE" }}
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	return mcp.NewToolResultText(string(raw)), nil
{{- end }}
}
{{ end }}`))

var relayToolsTemplate = template.Must(template.New("relay").Funcs(funcMap).Parse(`// Code generated by cmd/generate. DO NOT EDIT.

package tools

import (
	"context"
	"encoding/json"
	"math"
	"net/url"
{{- if needsStrconv . }}
	"strconv"
{{- end }}

	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"

	"github.com/mac-lucky/pushward-mcp/internal/client"
)

{{ define "queryOptions" -}}
{{- range . }}
			mcp.With{{ .MCPType }}({{ quote .Name }},
				mcp.Description({{ quote .Desc }}),
{{- if hasEnum . }}
				mcp.Enum({{ enumList . }}),
{{- end }}
			),
{{- end }}
{{- end }}
{{ define "queryValues" -}}
	q := url.Values{}
{{- range . }}
{{- if eq .MCPType "String" }}
	if v := req.GetString({{ quote .Name }}, ""); v != "" {
		q.Set({{ quote .Name }}, v)
	}
{{- else if eq .MCPType "Number" }}
	if v := req.GetFloat({{ quote .Name }}, math.NaN()); !math.IsNaN(v) {
		q.Set({{ quote .Name }}, strconv.FormatFloat(v, 'f', -1, 64))
	}
{{- else if eq .MCPType "Boolean" }}
	if v, err := req.RequireBool({{ quote .Name }}); err == nil {
		q.Set({{ quote .Name }}, strconv.FormatBool(v))
	}
{{- end }}
{{- end }}
{{- end }}
// relayRootQueryOptions are the query parameters the relay root (POST /)
// declares, as relay_universal's args; an option added after them replaces one.
func relayRootQueryOptions() []mcp.ToolOption {
	return []mcp.ToolOption{
{{- template "queryOptions" .Root }}
	}
}

// relayRootQuery puts the root's query args the caller set on the URL; the
// relay checks each value and names a bad one in its 400.
func relayRootQuery(req mcp.CallToolRequest) url.Values {
{{ template "queryValues" .Root }}
	return q
}

func registerRelayTools(s *mcpserver.MCPServer, relay *client.RelayClient) {
{{- range .Tools }}

	// {{ .Name }}
	s.AddTool(
		mcp.NewTool({{ quote .Name }},
			mcp.WithDescription({{ quote .Description }}),
{{- if .PayloadJSON }}
			mcp.WithString("payload_json",
				mcp.Required(),
				mcp.Description("Full webhook JSON payload for {{ .Provider }}"),
			),
{{- else }}
{{- range .Params }}
			mcp.With{{ .MCPType }}({{ quote .Name }},
{{- if .Required }}
				mcp.Required(),
{{- end }}
				mcp.Description({{ quote .Desc }}),
{{- if hasEnum . }}
				mcp.Enum({{ enumList . }}),
{{- end }}
			),
{{- end }}
{{- end }}
{{- template "queryOptions" .QueryParams }}
		),
		func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return handle{{ .FuncName }}(ctx, req, relay)
		},
	)
{{- end }}
}
{{ range .Tools }}
func handle{{ .FuncName }}(ctx context.Context, req mcp.CallToolRequest, relay *client.RelayClient) (*mcp.CallToolResult, error) {
	// Only what the caller set goes on the URL; the relay checks each value
	// and names a bad one in its 400.
	{{ template "queryValues" .QueryParams }}
{{- if .PayloadJSON }}
	payloadStr, err := req.RequireString("payload_json")
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	if !isJSONObject(payloadStr) {
		return mcp.NewToolResultError("payload_json must be a JSON object"), nil
	}
	raw, err := relay.PostWebhook(ctx, {{ quote .Provider }}, json.RawMessage(payloadStr), q)
{{- else }}
	body := map[string]any{}
{{- range .Params }}
{{- if eq .MCPType "String" }}
	if v := req.GetString({{ quote .Name }}, ""); v != "" {
		body[{{ quote .Name }}] = v
	}
{{- else if eq .MCPType "Number" }}
	if v := req.GetFloat({{ quote .Name }}, math.NaN()); !math.IsNaN(v) {
		body[{{ quote .Name }}] = v
	}
{{- else if eq .MCPType "Boolean" }}
	// Assign on a real boolean (incl. an explicit false) so false is not dropped;
	// RequireBool errors on absent/null, which leaves the field unset.
	if v, err := req.RequireBool({{ quote .Name }}); err == nil {
		body[{{ quote .Name }}] = v
	}
{{- end }}
{{- end }}
	raw, err := relay.PostWebhook(ctx, {{ quote .Provider }}, body, q)
{{- end }}
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	return mcp.NewToolResultText(string(raw)), nil
}
{{ end }}`))

func writeGenFile(path string, tmpl *template.Template, data any) {
	var buf bytes.Buffer
	if err := tmpl.Execute(&buf, data); err != nil {
		fmt.Fprintf(os.Stderr, "executing template for %s: %v\n", path, err)
		os.Exit(1)
	}

	formatted, err := format.Source(buf.Bytes())
	if err != nil {
		// Write unformatted for debugging
		_ = os.WriteFile(path+".raw", buf.Bytes(), 0o600)
		fmt.Fprintf(os.Stderr, "formatting %s: %v (raw output written to %s.raw)\n", path, err, path)
		os.Exit(1)
	}

	if err := os.WriteFile(path, formatted, 0o600); err != nil {
		fmt.Fprintf(os.Stderr, "writing %s: %v\n", path, err)
		os.Exit(1)
	}
}

// ---------- naming helpers ----------

func toSnakeCase(s string) string {
	// Convert camelCase to snake_case
	var result []rune
	for i, r := range s {
		if unicode.IsUpper(r) && i > 0 {
			result = append(result, '_')
		}
		result = append(result, unicode.ToLower(r))
	}
	return string(result)
}

// goAcronyms maps lowercase tokens to their Go-conventional uppercase form.
var goAcronyms = map[string]string{
	"ttl": "TTL", "id": "ID", "url": "URL", "uri": "URI",
	"http": "HTTP", "https": "HTTPS", "api": "API", "ip": "IP",
	"json": "JSON", "xml": "XML", "html": "HTML", "css": "CSS",
	"sql": "SQL", "ssh": "SSH", "tcp": "TCP", "udp": "UDP",
	"tls": "TLS", "ssl": "SSL", "dns": "DNS", "rpc": "RPC",
	"cpu": "CPU", "gpu": "GPU", "uid": "UID", "uuid": "UUID",
	"db": "DB", "io": "IO", "os": "OS",
}

func toPascalCase(s string) string {
	// Convert snake_case or kebab-case to PascalCase with Go acronym handling
	parts := regexp.MustCompile(`[-_]+`).Split(s, -1)
	var result string
	for _, p := range parts {
		if p == "" {
			continue
		}
		if acronym, ok := goAcronyms[strings.ToLower(p)]; ok {
			result += acronym
		} else {
			result += strings.ToUpper(p[:1]) + p[1:]
		}
	}
	return result
}

func firstNonEmpty(ss ...string) string {
	for _, s := range ss {
		if s != "" {
			return s
		}
	}
	return ""
}
