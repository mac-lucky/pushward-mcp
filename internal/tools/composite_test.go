package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"

	"github.com/mac-lucky/pushward-mcp/internal/client"
)

// resultText extracts the text from a CallToolResult, joining all TextContent items.
func resultText(t *testing.T, r *mcp.CallToolResult) string {
	t.Helper()
	var parts []string
	for _, c := range r.Content {
		if tc, ok := c.(mcp.TextContent); ok {
			parts = append(parts, tc.Text)
		}
	}
	return strings.Join(parts, "\n")
}

func newReq(args map[string]any) mcp.CallToolRequest {
	req := mcp.CallToolRequest{}
	req.Params.Arguments = args
	return req
}

// ---------- buildTestContent ----------

func TestIsJSONObject(t *testing.T) {
	for _, ok := range []string{`{}`, `{"a":1}`, "  {\n\"x\":true}\t"} {
		if !isJSONObject(ok) {
			t.Errorf("%q should be a JSON object", ok)
		}
	}
	for _, bad := range []string{``, `123`, `"x"`, `true`, `null`, `[]`, `[1,2]`, `{`, `{bad}`, `{}x`} {
		if isJSONObject(bad) {
			t.Errorf("%q should NOT be accepted as a JSON object", bad)
		}
	}
}

func TestBuildTestContent_Generic(t *testing.T) {
	raw := buildTestContent("generic", 0.5, "Testing...", "")
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	for _, key := range []string{"template", "progress", "state", "icon", "accent_color"} {
		if _, ok := m[key]; !ok {
			t.Errorf("missing key %q", key)
		}
	}
	if m["template"] != "generic" {
		t.Errorf("template = %v, want generic", m["template"])
	}
	if m["state"] != "Testing..." {
		t.Errorf("state = %v, want Testing...", m["state"])
	}
}

func TestBuildTestContent_Steps(t *testing.T) {
	raw := buildTestContent("steps", 0.3, "Step 1", "")
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	for _, key := range []string{"template", "progress", "state", "icon", "accent_color", "current_step", "total_steps"} {
		if _, ok := m[key]; !ok {
			t.Errorf("missing key %q", key)
		}
	}
	if m["current_step"] != float64(1) {
		t.Errorf("current_step = %v, want 1", m["current_step"])
	}
	if m["total_steps"] != float64(2) {
		t.Errorf("total_steps = %v, want 2", m["total_steps"])
	}
}

func TestBuildTestContent_Alert(t *testing.T) {
	raw := buildTestContent("alert", 0.0, "Firing", "")
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	if _, ok := m["severity"]; !ok {
		t.Error("missing key \"severity\"")
	}
	if m["severity"] != "info" {
		t.Errorf("severity = %v, want info", m["severity"])
	}
}

func TestBuildTestContent_Gauge(t *testing.T) {
	raw := buildTestContent("gauge", 0.75, "Running", "")
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	for _, key := range []string{"value", "min_value", "max_value", "unit"} {
		if _, ok := m[key]; !ok {
			t.Errorf("missing key %q", key)
		}
	}
	if m["value"] != float64(75) {
		t.Errorf("value = %v, want 75", m["value"])
	}
	if m["unit"] != "%" {
		t.Errorf("unit = %v, want %%", m["unit"])
	}
}

func TestBuildTestContent_TapAction(t *testing.T) {
	const url = "https://example.com/widget"
	raw := buildTestContent("generic", 0.5, "Testing...", url)
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	tap, ok := m["tap_action"].(map[string]any)
	if !ok {
		t.Fatalf("tap_action missing or wrong type: %v", m["tap_action"])
	}
	if tap["url"] != url {
		t.Errorf("tap_action.url = %v, want %s", tap["url"], url)
	}

	// Empty tap_action_url must NOT inject the field - kept backward-compatible
	// for callers that don't opt in.
	rawNo := buildTestContent("generic", 0.5, "Testing...", "")
	var mNo map[string]any
	if err := json.Unmarshal(rawNo, &mNo); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	if _, present := mNo["tap_action"]; present {
		t.Errorf("tap_action should be absent when URL is empty, got %v", mNo["tap_action"])
	}
}

func TestBuildTestContent_Countdown(t *testing.T) {
	raw := buildTestContent("countdown", 0.5, "Counting", "")
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	// countdown requires a duration/end_date - without it the server rejects the
	// PATCH, so the lifecycle tool must supply one.
	if m["duration"] != "5m" {
		t.Errorf("duration = %v, want 5m", m["duration"])
	}
}

func TestBuildTestContent_Timeline(t *testing.T) {
	raw := buildTestContent("timeline", 0.4, "Trending", "")
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	// timeline value must be a labeled map, not a scalar.
	val, ok := m["value"].(map[string]any)
	if !ok {
		t.Fatalf("timeline value = %v (%T), want map", m["value"], m["value"])
	}
	if val["Value"] != float64(40) {
		t.Errorf("timeline value[Value] = %v, want 40", val["Value"])
	}
}

func TestBuildTestContent_Board(t *testing.T) {
	raw := buildTestContent("board", 0.5, "Running", "")
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	tiles, ok := m["tiles"].([]any)
	if !ok {
		t.Fatalf("tiles missing or wrong type: %v", m["tiles"])
	}
	// board accepts 1-4 tiles; the server rejects an empty or oversized grid.
	if len(tiles) < 1 || len(tiles) > 4 {
		t.Errorf("board must have 1-4 tiles, got %d", len(tiles))
	}
	first, ok := tiles[0].(map[string]any)
	if !ok {
		t.Fatalf("tile[0] wrong type: %v", tiles[0])
	}
	for _, key := range []string{"label", "value"} {
		if _, ok := first[key]; !ok {
			t.Errorf("tile missing required key %q", key)
		}
	}
	// board tile values are strings (supporting "On"/"Locked"/"21%"), not numbers.
	if _, ok := first["value"].(string); !ok {
		t.Errorf("tile value must be a string, got %T", first["value"])
	}
}

// A fully ticked checklist ends itself, so only the ended frame may tick every
// item, or the server would end the card under the ongoing check.
func TestBuildTestContent_Checklist(t *testing.T) {
	ticked := func(progress float64) []bool {
		var c struct {
			Items []struct {
				ID      string `json:"id"`
				Label   string `json:"label"`
				Checked bool   `json:"checked"`
			} `json:"items"`
		}
		if err := json.Unmarshal(buildTestContent("checklist", progress, "x", ""), &c); err != nil {
			t.Fatalf("invalid JSON: %v", err)
		}
		var out []bool
		for _, it := range c.Items {
			if it.ID == "" || it.Label == "" {
				t.Errorf("item %+v needs an id and a label", it)
			}
			out = append(out, it.Checked)
		}
		return out
	}
	if got := ticked(0.5); slices.Equal(got, []bool{true, true}) || len(got) != 2 {
		t.Errorf("ongoing frame ticks %v, want two items with one unticked", got)
	}
	if got := ticked(1); !slices.Equal(got, []bool{true, true}) {
		t.Errorf("ended frame ticks %v, want every item", got)
	}
}

// An all-done queue ends itself like a ticked checklist, so the ongoing frame
// must keep a row that is not done.
func TestBuildTestContent_Queue(t *testing.T) {
	allDone := func(progress float64) bool {
		var c struct {
			Rows []struct {
				Label  string `json:"label"`
				Status string `json:"status"`
			} `json:"rows"`
		}
		if err := json.Unmarshal(buildTestContent("queue", progress, "x", ""), &c); err != nil {
			t.Fatalf("invalid JSON: %v", err)
		}
		if len(c.Rows) == 0 {
			t.Fatalf("progress %v: no rows", progress)
		}
		for _, r := range c.Rows {
			if r.Label == "" {
				t.Errorf("row %+v needs a label", r)
			}
			if r.Status != "done" {
				return false
			}
		}
		return true
	}
	if allDone(0.5) {
		t.Error("ongoing frame marks every row done, want one open")
	}
	if !allDone(1) {
		t.Error("ended frame leaves a row open, want every row done")
	}
}

func TestBuildTestContent_Log(t *testing.T) {
	raw := buildTestContent("log", 0.5, "Booting", "")
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	lines, ok := m["lines"].([]any)
	if !ok {
		t.Fatalf("lines missing or wrong type: %v", m["lines"])
	}
	// log accepts 1-20 newest-first lines.
	if len(lines) < 1 || len(lines) > 20 {
		t.Errorf("log must have 1-20 lines, got %d", len(lines))
	}
	first, ok := lines[0].(map[string]any)
	if !ok {
		t.Fatalf("line[0] wrong type: %v", lines[0])
	}
	if _, ok := first["text"]; !ok {
		t.Error("line missing required key \"text\"")
	}
}

func TestBuildTestContent_Media(t *testing.T) {
	raw := buildTestContent("media", 0.5, "Testing...", "")
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	if m["media_title"] == "" || m["media_title"] == nil {
		t.Error("media_title must be set")
	}
	// The ongoing frame plays so the device scrubber ticks; the playhead sits
	// at the lifecycle progress against the fixed duration.
	if m["playback_state"] != "playing" {
		t.Errorf("playback_state = %v, want playing", m["playback_state"])
	}
	duration, ok := m["duration_seconds"].(float64)
	if !ok || duration <= 0 {
		t.Fatalf("duration_seconds missing or not positive: %v", m["duration_seconds"])
	}
	if pos, _ := m["position_seconds"].(float64); pos != duration/2 {
		t.Errorf("position_seconds = %v, want %v (progress 0.5)", pos, duration/2)
	}
	controls, ok := m["controls"].(map[string]any)
	if !ok {
		t.Fatalf("controls missing or wrong type: %v", m["controls"])
	}
	toggle, ok := controls["play_pause"].(map[string]any)
	if !ok {
		t.Fatalf("controls.play_pause missing or wrong type: %v", controls["play_pause"])
	}
	// http(s) control URLs must be present without foreground: the server
	// rejects foreground on media controls and fills the method itself.
	if u, _ := toggle["url"].(string); !strings.HasPrefix(u, "https://") {
		t.Errorf("controls.play_pause.url = %v, want a placeholder https URL", toggle["url"])
	}
	if _, present := toggle["foreground"]; present {
		t.Error("controls.play_pause must not carry foreground")
	}

	// A caller-supplied tap URL becomes the toggle target so the lifecycle
	// exercises the button against something real.
	const url = "myapp://toggle"
	raw = buildTestContent("media", 1.0, "Done", url)
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	if m["playback_state"] != "stopped" {
		t.Errorf("ended frame playback_state = %v, want stopped", m["playback_state"])
	}
	toggle = m["controls"].(map[string]any)["play_pause"].(map[string]any)
	if toggle["url"] != url {
		t.Errorf("controls.play_pause.url = %v, want %s", toggle["url"], url)
	}

	// The card stops on the frame that reaches 1, not on the one that is nearly
	// there: a 0.99 push is still playing, and a threshold that rounded it down
	// would freeze the scrubber a beat before the track ends.
	raw = buildTestContent("media", 0.99, "Almost", "")
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	if m["playback_state"] != "playing" {
		t.Errorf("playback_state at progress 0.99 = %v, want playing", m["playback_state"])
	}

	// A tap URL has to produce the controls block and the shared tap_action
	// together. The combination is what the device reads: a media card carrying
	// controls renders them as buttons rather than wrapping the whole card in one
	// tap target, so tap_action is then the only route back into the app.
	raw = buildTestContent("media", 0.5, "Testing...", url)
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	if _, ok := m["controls"].(map[string]any); !ok {
		t.Errorf("controls missing or wrong type with a tap URL: %v", m["controls"])
	}
	tap, ok := m["tap_action"].(map[string]any)
	if !ok {
		t.Fatalf("tap_action missing or wrong type with a tap URL: %v", m["tap_action"])
	}
	if tap["url"] != url {
		t.Errorf("tap_action.url = %v, want %s", tap["url"], url)
	}
}

func TestBuildTestContent_AllLifecycleTemplatesValidJSON(t *testing.T) {
	// Every template the lifecycle tool advertises must produce parseable JSON
	// carrying its required template-specific fields.
	required := map[string][]string{
		"generic":   {"template"},
		"countdown": {"template", "duration"},
		"steps":     {"template", "current_step", "total_steps"},
		"alert":     {"template", "severity"},
		"gauge":     {"template", "value", "min_value", "max_value"},
		"timeline":  {"template", "value"},
		"board":     {"template", "tiles"},
		"log":       {"template", "lines"},
		"media":     {"template", "media_title", "playback_state", "position_seconds", "controls"},
		"approval":  {"template", "options", "source"},
		"checklist": {"template", "items"},
		"code":      {"template", "code"},
		"queue":     {"template", "rows"},
	}
	// Parity: the assertions below must cover exactly the templates the tool
	// advertises in lifecycleTemplates - adding one to the enum without a fixture
	// here (or a buildTestContent case) should fail this test, not ship silently.
	if len(required) != len(lifecycleTemplates) {
		t.Errorf("required has %d templates, lifecycleTemplates has %d", len(required), len(lifecycleTemplates))
	}
	for _, tmpl := range lifecycleTemplates {
		if _, ok := required[tmpl]; !ok {
			t.Errorf("lifecycleTemplates has %q with no required-fields assertion", tmpl)
		}
	}
	for tmpl, keys := range required {
		raw := buildTestContent(tmpl, 0.5, "x", "")
		var m map[string]any
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Errorf("%s: invalid JSON: %v", tmpl, err)
			continue
		}
		for _, k := range keys {
			if _, ok := m[k]; !ok {
				t.Errorf("%s: missing required key %q", tmpl, k)
			}
		}
	}
}

// ---------- formatDuration ----------

func TestFormatDuration(t *testing.T) {
	cases := []struct {
		name string
		d    time.Duration
		want string
	}{
		{"zero", 0, "0m"},
		{"sub-minute", 30 * time.Second, "0m"},
		{"exact minute", time.Minute, "1m"},
		{"minutes", 45 * time.Minute, "45m"},
		{"exact hour", time.Hour, "1h 0m"},
		{"hours-minutes", 2*time.Hour + 5*time.Minute, "2h 5m"},
		{"exact day", 24 * time.Hour, "1d 0h"},
		{"days-hours", 49 * time.Hour, "2d 1h"},
		{"negative clamps to zero", -3 * time.Hour, "0m"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := formatDuration(c.d); got != c.want {
				t.Errorf("formatDuration(%v) = %q, want %q", c.d, got, c.want)
			}
		})
	}
}

// ---------- run_self_test ----------

// withKind returns req with run_self_test's kind added to its arguments.
func withKind(req mcp.CallToolRequest, kind string) mcp.CallToolRequest {
	args := map[string]any{"kind": kind}
	for k, v := range req.GetArguments() {
		args[k] = v
	}
	return newReq(args)
}

// apiCall is one request a fake API server received.
type apiCall struct {
	Method, URI string
	Body        map[string]any
}

// recordingAPI is a fake API that records every request. A GET answers with
// the state of the last PATCH, a DELETE with 204, anything else with
// {"id":7}.
func recordingAPI(t *testing.T) (*client.APIClient, func() []apiCall) {
	t.Helper()
	var (
		mu    sync.Mutex
		calls []apiCall
		state = stateEnded
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		if len(raw) > 0 {
			if err := json.Unmarshal(raw, &body); err != nil {
				t.Errorf("%s %s: body is not a JSON object: %s", r.Method, r.URL, raw)
			}
		}
		mu.Lock()
		calls = append(calls, apiCall{r.Method, r.URL.RequestURI(), body})
		if s, ok := body["state"].(string); ok && r.Method == http.MethodPatch {
			state = s
		}
		current := state
		mu.Unlock()
		switch r.Method {
		case http.MethodGet:
			fmt.Fprintf(w, `{"slug":"selftest","state":%q}`, current)
		case http.MethodDelete:
			w.WriteHeader(http.StatusNoContent)
		default:
			io.WriteString(w, `{"id":7}`)
		}
	}))
	t.Cleanup(srv.Close)
	return client.NewAPIClient(srv.URL, "test-token"), func() []apiCall {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(calls)
	}
}

// selfTestContent is the activity content the lifecycle sends for the generic
// template at one step, as the server decodes it.
func selfTestContent(progress float64, state string) map[string]any {
	return map[string]any{"template": "generic", "progress": progress, "state": state, "icon": "checkmark.circle", "accent_color": "blue"}
}

// Each kind sends exactly the requests of the tool it replaced
// (test_notification, test_activity_lifecycle, test_email), with the same
// bodies, and returns the same text.
func TestRunSelfTest_SendsWhatTheOldToolsSent(t *testing.T) {
	cases := []struct {
		kind string
		args map[string]any
		want []apiCall
		text string
	}{
		{
			kind: selfTestNotification,
			args: map[string]any{"title": "Self test", "body": "It works"},
			want: []apiCall{
				{http.MethodPost, "/notifications", map[string]any{"title": "Self test", "body": "It works", "source": "pushward-mcp", "push": false}},
			},
			text: `{"id":7}`,
		},
		{
			kind: selfTestNotification,
			args: map[string]any{"title": "Self test", "body": "It works", "push": true},
			want: []apiCall{
				{http.MethodPost, "/notifications", map[string]any{"title": "Self test", "body": "It works", "source": "pushward-mcp", "push": true}},
			},
			text: `{"id":7}`,
		},
		{
			kind: selfTestActivity,
			args: map[string]any{"slug": "selftest", "name": "Self test"},
			want: []apiCall{
				{http.MethodPost, "/activities", map[string]any{"slug": "selftest", "name": "Self test"}},
				{http.MethodPatch, "/activities/selftest", map[string]any{"state": stateOngoing, "content": selfTestContent(0.5, "Testing...")}},
				{http.MethodGet, "/activities/selftest", nil},
				{http.MethodPatch, "/activities/selftest", map[string]any{"state": stateEnded, "content": selfTestContent(1, "Done")}},
				{http.MethodGet, "/activities/selftest", nil},
				{http.MethodDelete, "/activities/selftest", nil},
			},
			text: "1. Created activity: OK\n2. Updated to ongoing: OK\n3. Verified state=ongoing: OK\n4. Updated to ended: OK\n5. Verified state=ended: OK\n6. Cleanup (deleted): OK",
		},
		{
			kind: selfTestActivity,
			args: map[string]any{"slug": "selftest", "name": "Self test", "cleanup": false},
			want: []apiCall{
				{http.MethodPost, "/activities", map[string]any{"slug": "selftest", "name": "Self test"}},
				{http.MethodPatch, "/activities/selftest", map[string]any{"state": stateOngoing, "content": selfTestContent(0.5, "Testing...")}},
				{http.MethodGet, "/activities/selftest", nil},
				{http.MethodPatch, "/activities/selftest", map[string]any{"state": stateEnded, "content": selfTestContent(1, "Done")}},
				{http.MethodGet, "/activities/selftest", nil},
			},
			text: "1. Created activity: OK\n2. Updated to ongoing: OK\n3. Verified state=ongoing: OK\n4. Updated to ended: OK\n5. Verified state=ended: OK\n6. Cleanup: skipped (cleanup=false)",
		},
		{
			kind: selfTestEmail,
			args: map[string]any{"to": "user@example.com"},
			want: []apiCall{
				{http.MethodPost, "/emails", map[string]any{"to": "user@example.com", "subject": "PushWard MCP test email", "text_body": "This is a test email from the PushWard MCP server."}},
			},
			text: `{"id":7}`,
		},
		{
			kind: selfTestEmail,
			args: map[string]any{"to": "user@example.com", "subject": "Hi", "body": "Hello"},
			want: []apiCall{
				{http.MethodPost, "/emails", map[string]any{"to": "user@example.com", "subject": "Hi", "text_body": "Hello"}},
			},
			text: `{"id":7}`,
		},
	}
	for _, c := range cases {
		t.Run(c.kind, func(t *testing.T) {
			api, calls := recordingAPI(t)
			result, err := handleRunSelfTest(context.Background(), withKind(newReq(c.args), c.kind), api)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			text := resultText(t, result)
			if result.IsError {
				t.Fatalf("expected success, got error: %s", text)
			}
			if text != c.text {
				t.Errorf("result text:\n%s\nwant:\n%s", text, c.text)
			}
			if got := calls(); !reflect.DeepEqual(got, c.want) {
				t.Errorf("requests:\n%+v\nwant:\n%+v", got, c.want)
			}
		})
	}
}

// A kind that is missing, unknown or not a string, and a kind without the
// arguments it needs, are tool errors that send nothing.
func TestRunSelfTest_BadArgumentsSendNothing(t *testing.T) {
	for _, args := range []map[string]any{
		{},
		{"kind": "push"},
		{"kind": ""},
		{"kind": 3},
		{"kind": selfTestNotification, "body": "no title"},
		{"kind": selfTestActivity, "name": "no slug"},
		{"kind": selfTestEmail, "subject": "no to"},
	} {
		api, calls := recordingAPI(t)
		result, err := handleRunSelfTest(context.Background(), newReq(args), api)
		if err != nil {
			t.Fatalf("%v: unexpected Go error: %v", args, err)
		}
		if !result.IsError {
			t.Errorf("%v: expected a tool error, got: %s", args, resultText(t, result))
		}
		if got := calls(); len(got) != 0 {
			t.Errorf("%v: sent %+v", args, got)
		}
	}
	api, _ := recordingAPI(t)
	result, _ := handleRunSelfTest(context.Background(), newReq(map[string]any{"kind": "push"}), api)
	if text := resultText(t, result); !strings.Contains(text, "notification, activity, email") {
		t.Errorf("unknown kind error does not list the kinds: %s", text)
	}
}

// ---------- run_self_test, kind activity ----------

func TestRunSelfTestActivity_HappyPath(t *testing.T) {
	var reqCount atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := reqCount.Add(1)
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/activities":
			// Step 1: create
			w.Write([]byte(`{"slug":"test-slug","name":"Test"}`))
		case r.Method == http.MethodPatch && strings.HasPrefix(r.URL.Path, "/activities/"):
			// Steps 2, 4: update
			body, _ := io.ReadAll(r.Body)
			w.Write(body)
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/activities/"):
			// Steps 3, 5: get - return state based on request order
			if n <= 4 {
				w.Write([]byte(`{"slug":"test-slug","state":"ongoing"}`))
			} else {
				w.Write([]byte(`{"slug":"test-slug","state":"ended"}`))
			}
		case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/activities/"):
			// Step 6: delete
			w.WriteHeader(http.StatusOK)
			w.Write([]byte(`{}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	api := client.NewAPIClient(srv.URL, "test-token")
	req := newReq(map[string]any{"slug": "test-slug", "name": "Test"})

	result, err := handleRunSelfTest(context.Background(), withKind(req, selfTestActivity), api)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	text := resultText(t, result)
	if result.IsError {
		t.Fatalf("expected success, got error: %s", text)
	}

	okCount := strings.Count(text, "OK")
	if okCount != 6 {
		t.Errorf("expected 6 OK lines, got %d in:\n%s", okCount, text)
	}
}

func TestRunSelfTestActivity_CreateFails(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/problem+json")
		w.WriteHeader(http.StatusBadRequest)
		w.Write([]byte(`{"type":"about:blank","title":"Bad Request","status":400,"detail":"bad request","code":"validation.failed"}`))
	}))
	defer srv.Close()

	api := client.NewAPIClient(srv.URL, "test-token")
	req := newReq(map[string]any{"slug": "test-slug", "name": "Test"})

	result, err := handleRunSelfTest(context.Background(), withKind(req, selfTestActivity), api)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	text := resultText(t, result)
	if !result.IsError {
		t.Errorf("expected IsError=true for create failure, got: %s", text)
	}
	if !strings.Contains(text, "Step 1") {
		t.Errorf("expected mention of Step 1 in error, got: %s", text)
	}
}

func TestRunSelfTestActivity_UpdateOngoingFails(t *testing.T) {
	var reqCount atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reqCount.Add(1)
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/activities":
			w.Write([]byte(`{"slug":"test-slug","name":"Test"}`))
		case r.Method == http.MethodPatch:
			// First PATCH (step 2 ONGOING) fails
			w.Header().Set("Content-Type", "application/problem+json")
			w.WriteHeader(http.StatusInternalServerError)
			w.Write([]byte(`{"type":"about:blank","title":"Internal Server Error","status":500,"detail":"update failed","code":"server.error"}`))
		case r.Method == http.MethodDelete:
			// Best-effort cleanup of the created activity after the failure.
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	api := client.NewAPIClient(srv.URL, "test-token")
	req := newReq(map[string]any{"slug": "test-slug", "name": "Test"})

	result, err := handleRunSelfTest(context.Background(), withKind(req, selfTestActivity), api)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	text := resultText(t, result)
	if !result.IsError {
		t.Errorf("expected IsError=true when the ongoing update fails, got: %s", text)
	}
	if !strings.Contains(text, "ongoing: FAIL") {
		t.Errorf("expected step 2 FAIL, got: %s", text)
	}
	// On the early return after the ONGOING failure (steps 1 and 2), the created
	// activity is cleaned up (cleanup defaults to true) so it isn't orphaned.
	if !strings.Contains(text, "Cleanup: deleted the created activity") {
		t.Errorf("expected best-effort cleanup of the created activity, got: %s", text)
	}
	lines := strings.Split(strings.TrimSpace(text), "\n")
	if len(lines) != 3 {
		t.Errorf("expected 3 lines (create, ongoing FAIL, cleanup), got %d:\n%s", len(lines), text)
	}
}

// A state mismatch during verification is reported as an MCP error, not a
// success result with a buried failure line.
func TestRunSelfTestActivity_VerifyMismatchIsError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/activities":
			w.Write([]byte(`{"slug":"test-slug","name":"Test"}`))
		case r.Method == http.MethodPatch:
			w.Write([]byte(`{"slug":"test-slug","state":"ongoing"}`))
		case r.Method == http.MethodGet:
			// Always report the wrong state so verification mismatches.
			w.Write([]byte(`{"slug":"test-slug","state":"preempted"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	api := client.NewAPIClient(srv.URL, "test-token")
	req := newReq(map[string]any{"slug": "test-slug", "name": "Test", "cleanup": false})

	result, err := handleRunSelfTest(context.Background(), withKind(req, selfTestActivity), api)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	text := resultText(t, result)
	if !result.IsError {
		t.Errorf("expected IsError=true on a verification mismatch, got: %s", text)
	}
	if !strings.Contains(text, "expected ongoing, got preempted") {
		t.Errorf("expected mismatch detail in output, got: %s", text)
	}
}

// TestRunSelfTestActivity_VerifyFetchErrorIsError covers the
// verifyActivityState fetch-error branch: a 500 on the verification GET must
// mark the lifecycle as an MCP error with a FAIL step line.
func TestRunSelfTestActivity_VerifyFetchErrorIsError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/activities":
			w.Write([]byte(`{"slug":"test-slug","name":"Test"}`))
		case r.Method == http.MethodPatch:
			w.Write([]byte(`{"slug":"test-slug","state":"ongoing"}`))
		case r.Method == http.MethodGet:
			// Verification GET fails server-side.
			w.WriteHeader(http.StatusInternalServerError)
			w.Write([]byte(`{"title":"Internal Server Error","status":500}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	api := client.NewAPIClient(srv.URL, "test-token")
	req := newReq(map[string]any{"slug": "test-slug", "name": "Test", "cleanup": false})

	result, err := handleRunSelfTest(context.Background(), withKind(req, selfTestActivity), api)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	text := resultText(t, result)
	if !result.IsError {
		t.Errorf("expected IsError=true when the verification GET fails, got: %s", text)
	}
	if !strings.Contains(text, "Verify ongoing: FAIL") {
		t.Errorf("expected a verify FAIL step, got: %s", text)
	}
}

func TestRunSelfTestActivity_CleanupSkipped(t *testing.T) {
	var reqCount atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := reqCount.Add(1)
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/activities":
			w.Write([]byte(`{"slug":"test-slug","name":"Test"}`))
		case r.Method == http.MethodPatch:
			body, _ := io.ReadAll(r.Body)
			w.Write(body)
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/activities/"):
			if n <= 4 {
				w.Write([]byte(`{"slug":"test-slug","state":"ongoing"}`))
			} else {
				w.Write([]byte(`{"slug":"test-slug","state":"ended"}`))
			}
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	api := client.NewAPIClient(srv.URL, "test-token")
	req := newReq(map[string]any{"slug": "test-slug", "name": "Test", "cleanup": false})

	result, err := handleRunSelfTest(context.Background(), withKind(req, selfTestActivity), api)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	text := resultText(t, result)
	if !strings.Contains(text, "skipped") {
		t.Errorf("expected cleanup skipped, got: %s", text)
	}
}

// ---------- run_self_test, kind notification ----------

func TestRunSelfTestNotification_Success(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/notifications" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Write([]byte(`{"id":1,"pushed":false}`))
	}))
	defer srv.Close()

	api := client.NewAPIClient(srv.URL, "test-token")
	req := newReq(map[string]any{"title": "Test Title", "body": "Test Body"})

	result, err := handleRunSelfTest(context.Background(), withKind(req, selfTestNotification), api)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	text := resultText(t, result)
	if !strings.Contains(text, `"id":1`) {
		t.Errorf("expected id:1 in response, got: %s", text)
	}
	if !strings.Contains(text, `"pushed":false`) {
		t.Errorf("expected pushed:false in response, got: %s", text)
	}
}

func TestRunSelfTestNotification_PushFalseInBody(t *testing.T) {
	var receivedBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		json.Unmarshal(body, &receivedBody)
		w.Write([]byte(`{"id":2,"pushed":false}`))
	}))
	defer srv.Close()

	api := client.NewAPIClient(srv.URL, "test-token")
	req := newReq(map[string]any{"title": "Test", "body": "Body", "push": false})

	_, err := handleRunSelfTest(context.Background(), withKind(req, selfTestNotification), api)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if receivedBody == nil {
		t.Fatal("server did not receive a body")
	}
	push, ok := receivedBody["push"]
	if !ok {
		t.Fatal("request body missing 'push' field")
	}
	if push != false {
		t.Errorf("expected push=false in request body, got %v", push)
	}
}

// ---------- run_self_test, kind email ----------

func TestRunSelfTestEmail_Success(t *testing.T) {
	var receivedBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/emails" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		body, _ := io.ReadAll(r.Body)
		json.Unmarshal(body, &receivedBody)
		w.WriteHeader(http.StatusCreated)
		w.Write([]byte(`{"id":1,"status":"sent","delivery":"all"}`))
	}))
	defer srv.Close()

	api := client.NewAPIClient(srv.URL, "test-token")
	req := newReq(map[string]any{"to": "user@example.com", "subject": "Hi", "body": "Hello"})

	result, err := handleRunSelfTest(context.Background(), withKind(req, selfTestEmail), api)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// Assert the param->body mapping on the wire so a regression (e.g. body sent
	// as subject, or a dropped `to`) fails here instead of passing against the
	// static stub response.
	if receivedBody["to"] != "user@example.com" {
		t.Errorf("expected to=user@example.com, got %v", receivedBody["to"])
	}
	if receivedBody["subject"] != "Hi" {
		t.Errorf("expected subject=Hi, got %v", receivedBody["subject"])
	}
	if receivedBody["text_body"] != "Hello" {
		t.Errorf("expected text_body=Hello, got %v", receivedBody["text_body"])
	}

	text := resultText(t, result)
	if !strings.Contains(text, `"status":"sent"`) {
		t.Errorf("expected status:sent in response, got: %s", text)
	}
}

func TestRunSelfTestEmail_Defaults(t *testing.T) {
	var receivedBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		json.Unmarshal(body, &receivedBody)
		w.WriteHeader(http.StatusCreated)
		w.Write([]byte(`{"id":2,"status":"sent"}`))
	}))
	defer srv.Close()

	api := client.NewAPIClient(srv.URL, "test-token")
	// Only `to` provided - subject and body must fall back to the defaults.
	req := newReq(map[string]any{"to": "user@example.com"})

	if _, err := handleRunSelfTest(context.Background(), withKind(req, selfTestEmail), api); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if receivedBody == nil {
		t.Fatal("server did not receive a body")
	}
	if receivedBody["subject"] != "PushWard MCP test email" {
		t.Errorf("expected default subject, got %v", receivedBody["subject"])
	}
	if receivedBody["text_body"] != "This is a test email from the PushWard MCP server." {
		t.Errorf("expected default text_body, got %v", receivedBody["text_body"])
	}
}

func TestRunSelfTestEmail_MissingToIsError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("server must not be called when required `to` is missing")
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer srv.Close()

	api := client.NewAPIClient(srv.URL, "test-token")
	result, err := handleRunSelfTest(context.Background(), withKind(newReq(map[string]any{"subject": "Hi"}), selfTestEmail), api)
	if err != nil {
		t.Fatalf("expected a nil Go error, got: %v", err)
	}
	if !result.IsError {
		t.Errorf("expected IsError=true when `to` is missing, got: %s", resultText(t, result))
	}
}

func TestRunSelfTestEmail_ServerError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		w.Write([]byte(`{"title":"boom"}`))
	}))
	defer srv.Close()

	api := client.NewAPIClient(srv.URL, "test-token")
	result, err := handleRunSelfTest(context.Background(), withKind(newReq(map[string]any{"to": "user@example.com"}), selfTestEmail), api)
	if err != nil {
		t.Fatalf("expected a nil Go error, got: %v", err)
	}
	if !result.IsError {
		t.Errorf("expected IsError=true when the server returns 500, got: %s", resultText(t, result))
	}
}

// ---------- handleTestRelayProvider ----------

func TestHandleTestRelayProvider_ValidProvider(t *testing.T) {
	var receivedPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		receivedPath = r.URL.Path
		w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	relay := client.NewRelayClient(srv.URL, "test-token")
	req := newReq(map[string]any{"provider": "argocd"})

	result, err := handleTestRelayProvider(context.Background(), req, relay)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if receivedPath != "/argocd" {
		t.Errorf("expected path /argocd, got %s", receivedPath)
	}

	text := resultText(t, result)
	if !strings.Contains(text, "relay argocd:") {
		t.Errorf("expected 'relay argocd:' prefix, got: %s", text)
	}
	if result.IsError {
		t.Errorf("expected success, got error: %s", text)
	}
}

// ---------- handleRelayUniversal ----------

// Every call goes to the relay root, the public universal webhook URL, with
// only the query parameters the caller set.
func TestHandleRelayUniversal_PostsToRoot(t *testing.T) {
	payload := `{"receiver":"pw","status":"firing","alerts":[{"labels":{"alertname":"DiskFull"}}],"n":1.5,"ok":true}`
	cases := []struct {
		name      string
		args      map[string]any
		wantQuery string
	}{
		{"payload only", map[string]any{"payload_json": payload}, ""},
		{"source", map[string]any{"payload_json": payload, "source": "alertmanager"}, "source=alertmanager"},
		{"every override", map[string]any{"payload_json": payload, "source": "my-app-2", "channels": "notification", "priority": 8, "level": "passive"},
			"channels=notification&level=passive&priority=8&source=my-app-2"},
		{"priority zero is sent", map[string]any{"payload_json": payload, "priority": 0}, "priority=0"},
		{"ack and retract", map[string]any{"payload_json": payload, "ack": true, "ack_repeat": 60, "ack_expire": 7200, "retract": false},
			"ack=true&ack_expire=7200&ack_repeat=60&retract=false"},
		{"activity at time-sensitive", map[string]any{"payload_json": payload, "channels": "activity", "level": "time-sensitive"}, "channels=activity&level=time-sensitive"},
		{"empty strings dropped", map[string]any{"payload_json": payload, "source": "", "channels": "", "level": ""}, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var method, path, query, auth, ctype string
			var body []byte
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				method, path, query = r.Method, r.URL.Path, r.URL.RawQuery
				auth, ctype = r.Header.Get("Authorization"), r.Header.Get("Content-Type")
				body, _ = io.ReadAll(r.Body)
				w.Write([]byte(`{"status":"ok"}`))
			}))
			defer srv.Close()

			result, err := handleRelayUniversal(context.Background(), newReq(c.args), client.NewRelayClient(srv.URL, "hlk_relay"))
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if result.IsError {
				t.Fatalf("unexpected tool error: %s", resultText(t, result))
			}
			if got := resultText(t, result); got != `{"status":"ok"}` {
				t.Errorf("result = %s, want the relay's response", got)
			}
			if method != http.MethodPost || path != "/" || query != c.wantQuery {
				t.Errorf("request = %s %s?%s, want POST /?%s", method, path, query, c.wantQuery)
			}
			if auth != "Bearer hlk_relay" {
				t.Errorf("Authorization = %q, want the relay token", auth)
			}
			if ctype != "application/json" {
				t.Errorf("Content-Type = %q, want application/json", ctype)
			}
			var sent, want any
			if err := json.Unmarshal(body, &sent); err != nil {
				t.Fatalf("body is not JSON: %s", body)
			}
			_ = json.Unmarshal([]byte(payload), &want)
			if !reflect.DeepEqual(sent, want) {
				t.Errorf("body = %s, want the payload unchanged: %s", body, payload)
			}
		})
	}
}

func TestHandleRelayUniversal_RejectsBeforeSending(t *testing.T) {
	cases := []struct {
		name string
		args map[string]any
		want string
	}{
		{"missing payload", map[string]any{"source": "x"}, "payload_json"},
		{"array payload", map[string]any{"payload_json": `[{"a":1}]`}, "JSON object"},
		{"invalid json", map[string]any{"payload_json": `{"a":`}, "JSON object"},
		{"uppercase source", map[string]any{"payload_json": `{}`, "source": "Alertmanager"}, "invalid source"},
		{"source with a slash", map[string]any{"payload_json": `{}`, "source": "../grafana"}, "invalid source"},
		{"source too long", map[string]any{"payload_json": `{}`, "source": strings.Repeat("a", 33)}, "invalid source"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				t.Errorf("relay must not be called, got %s %s", r.Method, r.URL)
			}))
			defer srv.Close()

			result, err := handleRelayUniversal(context.Background(), newReq(c.args), client.NewRelayClient(srv.URL, "tok"))
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if text := resultText(t, result); !result.IsError || !strings.Contains(text, c.want) {
				t.Errorf("result = %q (IsError=%v), want an error mentioning %q", text, result.IsError, c.want)
			}
		})
	}
}

// The relay answers 404 with the universal webhook off and 400 for a bad
// channels, priority or level; the tool passes either on as an error that
// keeps the relay's detail.
func TestHandleRelayUniversal_RelayErrorIsError(t *testing.T) {
	cases := []struct {
		status int
		detail string
		args   map[string]any
	}{
		{http.StatusNotFound, "Not Found", map[string]any{"payload_json": `{"msg":"hi"}`}},
		{http.StatusBadRequest, "invalid priority 11: must be 0-10", map[string]any{"payload_json": `{"msg":"hi"}`, "priority": 11}},
	}
	for _, c := range cases {
		t.Run(strconv.Itoa(c.status), func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/problem+json")
				w.WriteHeader(c.status)
				fmt.Fprintf(w, `{"status":%d,"detail":%q}`, c.status, c.detail)
			}))
			defer srv.Close()

			result, err := handleRelayUniversal(context.Background(), newReq(c.args), client.NewRelayClient(srv.URL, "tok"))
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			text := resultText(t, result)
			if !result.IsError || !strings.Contains(text, strconv.Itoa(c.status)) || !strings.Contains(text, c.detail) {
				t.Errorf("result = %q (IsError=%v), want an error carrying %d and %q", text, result.IsError, c.status, c.detail)
			}
		})
	}
}

// relay_universal carries the shared relay credential like every relay tool,
// so the hosted endpoint, which has no relay client, must not list it.
func TestRelayUniversal_RegisteredOnlyWithRelay(t *testing.T) {
	api := client.NewAPIClient("http://127.0.0.1:1", "tok")

	withRelay := mcpserver.NewMCPServer("pushward-test", "0.0.0")
	RegisterAll(withRelay, api, client.NewRelayClient("http://127.0.0.1:1", "tok"))
	if withRelay.GetTool("relay_universal") == nil {
		t.Error("relay_universal missing with a relay client")
	}

	noRelay := mcpserver.NewMCPServer("pushward-test", "0.0.0")
	RegisterAll(noRelay, api, nil)
	if noRelay.GetTool("relay_universal") != nil {
		t.Error("relay_universal registered without a relay client")
	}
}

// ---------- testPayloads completeness ----------

// ---------- handleEndActivity ----------

func TestHandleEndActivity_HappyPath(t *testing.T) {
	var patchBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/activities/"):
			w.Write([]byte(`{"slug":"test-alert","state":"ongoing","content":{"template":"alert","severity":"warning","state":"Firing"}}`))
		case r.Method == http.MethodPatch && strings.HasPrefix(r.URL.Path, "/activities/"):
			body, _ := io.ReadAll(r.Body)
			json.Unmarshal(body, &patchBody)
			w.Write(body)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	api := client.NewAPIClient(srv.URL, "test-token")
	req := newReq(map[string]any{"slug": "test-alert"})

	result, err := handleEndActivity(context.Background(), req, api)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	text := resultText(t, result)
	if result.IsError {
		t.Fatalf("expected success, got error: %s", text)
	}
	if !strings.Contains(text, "Ended activity") {
		t.Errorf("expected 'Ended activity' in output, got: %s", text)
	}

	// Verify PATCH body preserved template and updated state
	if patchBody["state"] != "ended" {
		t.Errorf("expected state=ended in PATCH, got %v", patchBody["state"])
	}
	content, _ := patchBody["content"].(map[string]any)
	if content == nil {
		t.Fatal("missing content in PATCH body")
	}
	if content["template"] != "alert" {
		t.Errorf("expected template preserved as 'alert', got %v", content["template"])
	}
	if content["state"] != "Ended manually" {
		t.Errorf("expected state='Ended manually', got %v", content["state"])
	}
	if content["severity"] != "warning" {
		t.Errorf("expected severity preserved as 'warning', got %v", content["severity"])
	}
}

func TestBuildEndContent_ChecklistLeavesItemsOut(t *testing.T) {
	var activity map[string]any
	if err := json.Unmarshal([]byte(checklistJSON("ongoing", true, false)), &activity); err != nil {
		t.Fatal(err)
	}
	var content map[string]any
	if err := json.Unmarshal(buildEndContent(activity, "Done"), &content); err != nil {
		t.Fatal(err)
	}
	if _, ok := content["items"]; ok || content["template"] != "checklist" {
		t.Errorf("ending a checklist must not re-send items (a tick since the read would be undone), got %v", content)
	}
}

// GET returns a code card's server-filled live_progress; re-sent, the server
// takes it as the caller's and refuses the end.
func TestBuildEndContent_CodeLeavesLiveProgressOut(t *testing.T) {
	activity := map[string]any{"content": map[string]any{
		"template": "code", "code": "482 913", "end_date": 1791150600, "live_progress": true,
	}}
	var content map[string]any
	if err := json.Unmarshal(buildEndContent(activity, "Done"), &content); err != nil {
		t.Fatal(err)
	}
	if _, ok := content["live_progress"]; ok || content["code"] != "482 913" || content["end_date"] == nil {
		t.Errorf("ending a code card must keep the code and end_date and drop live_progress, got %v", content)
	}
}

func TestHandleEndActivity_AlreadyEnded(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"slug":"test-done","state":"ended","content":{"template":"generic","state":"Done"}}`))
	}))
	defer srv.Close()

	api := client.NewAPIClient(srv.URL, "test-token")
	req := newReq(map[string]any{"slug": "test-done"})

	result, err := handleEndActivity(context.Background(), req, api)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	text := resultText(t, result)
	if !strings.Contains(text, "already ended") {
		t.Errorf("expected 'already ended', got: %s", text)
	}
}

func TestHandleEndActivity_CustomReason(t *testing.T) {
	var patchBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet:
			w.Write([]byte(`{"slug":"test-x","state":"ongoing","content":{"template":"generic","state":"Running"}}`))
		case r.Method == http.MethodPatch:
			body, _ := io.ReadAll(r.Body)
			json.Unmarshal(body, &patchBody)
			w.Write(body)
		}
	}))
	defer srv.Close()

	api := client.NewAPIClient(srv.URL, "test-token")
	req := newReq(map[string]any{"slug": "test-x", "reason": "Cancelled by operator"})

	result, err := handleEndActivity(context.Background(), req, api)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	text := resultText(t, result)
	if !strings.Contains(text, "Cancelled by operator") {
		t.Errorf("expected custom reason in output, got: %s", text)
	}
	content, _ := patchBody["content"].(map[string]any)
	if content["state"] != "Cancelled by operator" {
		t.Errorf("expected state='Cancelled by operator', got %v", content["state"])
	}
}

func TestHandleEndActivity_ContentOverride(t *testing.T) {
	var patchBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet:
			w.Write([]byte(`{"slug":"test-x","state":"ongoing","content":{"template":"alert","state":"Firing"}}`))
		case r.Method == http.MethodPatch:
			body, _ := io.ReadAll(r.Body)
			json.Unmarshal(body, &patchBody)
			w.Write(body)
		}
	}))
	defer srv.Close()

	api := client.NewAPIClient(srv.URL, "test-token")
	override := `{"template":"generic","state":"Custom end"}`
	req := newReq(map[string]any{"slug": "test-x", "content_json": override})

	result, err := handleEndActivity(context.Background(), req, api)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.IsError {
		t.Fatalf("expected success, got error: %s", resultText(t, result))
	}
	content, _ := patchBody["content"].(map[string]any)
	if content["template"] != "generic" {
		t.Errorf("expected overridden template 'generic', got %v", content["template"])
	}
}

// ---------- handleGetActivity (enhanced) ----------

func TestHandleGetActivity_PlainAndBacklog(t *testing.T) {
	var gotPath, gotQuery string
	var hits int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		gotPath = r.URL.Path
		gotQuery = r.URL.RawQuery
		w.Write([]byte(`{"slug":"test-log","state":"ongoing"}`))
	}))
	defer srv.Close()

	api := client.NewAPIClient(srv.URL, "test-token")

	// Without the flag: the GET must still reach the server, with no query string
	// (lean default). Asserting the request arrived distinguishes "sent without
	// include" from "never sent" - an empty RawQuery alone cannot, since that is
	// also its zero value.
	if _, err := handleGetActivity(context.Background(), newReq(map[string]any{"slug": "test-log"}), api); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if hits != 1 {
		t.Fatalf("expected the plain GET to reach the server once, got %d hits", hits)
	}
	if gotPath != "/activities/test-log" {
		t.Errorf("expected path /activities/test-log, got %q", gotPath)
	}
	if gotQuery != "" {
		t.Errorf("expected no query string without the flag, got %q", gotQuery)
	}

	// With include_log_backlog=true: ?include=log_backlog.
	if _, err := handleGetActivity(context.Background(), newReq(map[string]any{"slug": "test-log", "include_log_backlog": true}), api); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if hits != 2 {
		t.Fatalf("expected the backlog GET to reach the server, got %d hits", hits)
	}
	if gotQuery != "include=log_backlog" {
		t.Errorf("expected include=log_backlog query, got %q", gotQuery)
	}
}

func TestHandleGetActivity_MissingSlugIsError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("server must not be called when required slug is missing")
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer srv.Close()

	api := client.NewAPIClient(srv.URL, "test-token")
	result, err := handleGetActivity(context.Background(), newReq(map[string]any{}), api)
	if err != nil {
		t.Fatalf("expected a nil Go error, got: %v", err)
	}
	if !result.IsError {
		t.Errorf("expected IsError=true when slug is missing, got: %s", resultText(t, result))
	}
}

// ---------- handleListActivities (enhanced) ----------

func TestHandleListActivities_NoFilters(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"items":[{"slug":"a","state":"ongoing"},{"slug":"b","state":"ended"}],"has_more":false}`))
	}))
	defer srv.Close()

	api := client.NewAPIClient(srv.URL, "test-token")
	req := newReq(map[string]any{})

	result, err := handleListActivities(context.Background(), req, api)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	text := resultText(t, result)
	// Should return raw JSON (backwards compat)
	if !strings.Contains(text, `"slug":"a"`) || !strings.Contains(text, `"slug":"b"`) {
		t.Errorf("expected both activities in raw output, got: %s", text)
	}
}

func TestHandleListActivities_StateFilter(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"items":[{"slug":"a","state":"ongoing"},{"slug":"b","state":"ended"},{"slug":"c","state":"ongoing"}],"has_more":false}`))
	}))
	defer srv.Close()

	api := client.NewAPIClient(srv.URL, "test-token")
	req := newReq(map[string]any{"state": "ongoing"})

	result, err := handleListActivities(context.Background(), req, api)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	text := resultText(t, result)
	var activities []map[string]any
	if err := json.Unmarshal([]byte(text), &activities); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	if len(activities) != 2 {
		t.Errorf("expected 2 ongoing activities, got %d", len(activities))
	}
	for _, a := range activities {
		if a["state"] != "ongoing" {
			t.Errorf("expected state=ongoing, got %v", a["state"])
		}
	}
}

func TestHandleListActivities_SourceFilter(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"items":[{"slug":"grafana-cpu","state":"ongoing"},{"slug":"grafana_disk","state":"ongoing"},{"slug":"argocd-deploy","state":"ongoing"}],"has_more":false}`))
	}))
	defer srv.Close()

	api := client.NewAPIClient(srv.URL, "test-token")
	req := newReq(map[string]any{"source": "grafana"})

	result, err := handleListActivities(context.Background(), req, api)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	text := resultText(t, result)
	var activities []map[string]any
	if err := json.Unmarshal([]byte(text), &activities); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	if len(activities) != 2 {
		t.Errorf("expected 2 grafana activities, got %d", len(activities))
	}
}

func TestHandleListActivities_Summary(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"items":[{"slug":"test-a","name":"Test A","state":"ongoing","priority":5,"content":{"template":"alert"},"created_at":"2026-04-10T10:00:00Z"}],"has_more":false}`))
	}))
	defer srv.Close()

	api := client.NewAPIClient(srv.URL, "test-token")
	req := newReq(map[string]any{"summary": true})

	result, err := handleListActivities(context.Background(), req, api)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	text := resultText(t, result)
	var summaries []map[string]any
	if err := json.Unmarshal([]byte(text), &summaries); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	if len(summaries) != 1 {
		t.Fatalf("expected 1 summary, got %d", len(summaries))
	}
	s := summaries[0]
	if s["slug"] != "test-a" {
		t.Errorf("expected slug=test-a, got %v", s["slug"])
	}
	if s["template"] != "alert" {
		t.Errorf("expected template=alert, got %v", s["template"])
	}
	if _, ok := s["age"]; !ok {
		t.Error("missing age field in summary")
	}
	// Summary should NOT contain content (it's projected out)
	if _, ok := s["content"]; ok {
		t.Error("summary should not contain content field")
	}
}

func TestHandleListActivities_Limit(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"items":[{"slug":"a","state":"ongoing"},{"slug":"b","state":"ongoing"},{"slug":"c","state":"ongoing"}],"has_more":false}`))
	}))
	defer srv.Close()

	api := client.NewAPIClient(srv.URL, "test-token")
	req := newReq(map[string]any{"state": "ongoing", "limit": float64(2)})

	result, err := handleListActivities(context.Background(), req, api)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	text := resultText(t, result)
	var activities []map[string]any
	if err := json.Unmarshal([]byte(text), &activities); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	if len(activities) != 2 {
		t.Errorf("expected 2 activities (limited), got %d", len(activities))
	}
}

func TestHandleListActivities_CombinedFilters(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"items":[
			{"slug":"grafana-cpu","state":"ongoing"},
			{"slug":"grafana-disk","state":"ended"},
			{"slug":"argocd-deploy","state":"ongoing"},
			{"slug":"grafana-mem","state":"ongoing"}
		],"has_more":false}`))
	}))
	defer srv.Close()

	api := client.NewAPIClient(srv.URL, "test-token")
	req := newReq(map[string]any{"state": "ongoing", "source": "grafana", "limit": float64(1)})

	result, err := handleListActivities(context.Background(), req, api)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	text := resultText(t, result)
	var activities []map[string]any
	if err := json.Unmarshal([]byte(text), &activities); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	if len(activities) != 1 {
		t.Errorf("expected 1 activity (ongoing + grafana + limit 1), got %d", len(activities))
	}
}

func TestHandleListActivities_EmptyResult(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"items":[{"slug":"a","state":"ended"}],"has_more":false}`))
	}))
	defer srv.Close()

	api := client.NewAPIClient(srv.URL, "test-token")
	req := newReq(map[string]any{"state": "ongoing", "summary": true})

	result, err := handleListActivities(context.Background(), req, api)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	text := resultText(t, result)
	if !strings.Contains(text, "No activities found") {
		t.Errorf("expected 'No activities found', got: %s", text)
	}
}

// ---------- handleBulkEndActivities ----------

func TestHandleBulkEndActivities_NoFilter(t *testing.T) {
	api := client.NewAPIClient("http://unused", "test-token")
	req := newReq(map[string]any{})

	result, err := handleBulkEndActivities(context.Background(), req, api)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !result.IsError {
		t.Error("expected error when no filter provided")
	}
	text := resultText(t, result)
	if !strings.Contains(text, "at least one filter") {
		t.Errorf("expected filter error, got: %s", text)
	}
}

func TestHandleBulkEndActivities_HappyPath(t *testing.T) {
	var patchCount int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/activities":
			w.Write([]byte(`{"items":[
				{"slug":"grafana-cpu","state":"ongoing","content":{"template":"alert","state":"Firing"}},
				{"slug":"grafana-disk","state":"ongoing","content":{"template":"alert","state":"Firing"}},
				{"slug":"argocd-deploy","state":"ongoing","content":{"template":"steps"}}
			],"has_more":false}`))
		case r.Method == http.MethodPatch:
			patchCount++
			body, _ := io.ReadAll(r.Body)
			w.Write(body)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	api := client.NewAPIClient(srv.URL, "test-token")
	req := newReq(map[string]any{"source": "grafana", "confirm": true})

	result, err := handleBulkEndActivities(context.Background(), req, api)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	text := resultText(t, result)
	if patchCount != 2 {
		t.Errorf("expected 2 PATCH calls (grafana only), got %d", patchCount)
	}
	if !strings.Contains(text, "Ended 2 activities") {
		t.Errorf("expected 'Ended 2 activities', got: %s", text)
	}
	if !strings.Contains(text, "grafana-cpu") || !strings.Contains(text, "grafana-disk") {
		t.Errorf("expected both grafana slugs in output, got: %s", text)
	}
}

func TestHandleBulkEndActivities_PartialFailure(t *testing.T) {
	// One PATCH succeeds, one fails - the result must report both the Ended and
	// the Failed counts so a partial bulk operation is visible to the caller.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/activities":
			w.Write([]byte(`{"items":[
				{"slug":"grafana-cpu","state":"ongoing","content":{"template":"alert"}},
				{"slug":"grafana-disk","state":"ongoing","content":{"template":"alert"}}
			],"has_more":false}`))
		case r.Method == http.MethodPatch:
			if strings.Contains(r.URL.Path, "grafana-disk") {
				w.Header().Set("Content-Type", "application/problem+json")
				w.WriteHeader(http.StatusInternalServerError)
				w.Write([]byte(`{"title":"Internal Server Error","status":500,"detail":"boom"}`))
				return
			}
			w.Write([]byte(`{"slug":"grafana-cpu","state":"ended"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	api := client.NewAPIClient(srv.URL, "test-token")
	req := newReq(map[string]any{"source": "grafana", "confirm": true})

	result, err := handleBulkEndActivities(context.Background(), req, api)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	text := resultText(t, result)
	if !strings.Contains(text, "Ended 1 activities") {
		t.Errorf("expected 'Ended 1 activities', got: %s", text)
	}
	if !strings.Contains(text, "Failed 1") || !strings.Contains(text, "grafana-disk") {
		t.Errorf("expected 'Failed 1' with grafana-disk, got: %s", text)
	}
}

func TestHandleBulkEndActivities_SlugPrefixFilter(t *testing.T) {
	// Exercises the slug_prefix filter branch of filterActivities.
	var patched []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/activities":
			w.Write([]byte(`{"items":[
				{"slug":"deploy-api","state":"ongoing","content":{"template":"steps"}},
				{"slug":"deploy-web","state":"ongoing","content":{"template":"steps"}},
				{"slug":"alert-cpu","state":"ongoing","content":{"template":"alert"}}
			],"has_more":false}`))
		case r.Method == http.MethodPatch:
			patched = append(patched, r.URL.Path)
			w.Write([]byte(`{"state":"ended"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	api := client.NewAPIClient(srv.URL, "test-token")
	req := newReq(map[string]any{"slug_prefix": "deploy-", "confirm": true})

	result, err := handleBulkEndActivities(context.Background(), req, api)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(patched) != 2 {
		t.Errorf("expected 2 PATCHes (deploy- prefix only), got %d: %v", len(patched), patched)
	}
	text := resultText(t, result)
	if strings.Contains(text, "alert-cpu") {
		t.Errorf("alert-cpu should not match slug_prefix=deploy-, got: %s", text)
	}
}

func TestHandleBulkEndActivities_ContextCancelled(t *testing.T) {
	// Cancelling mid-run must trip the loop's ctx.Err() guard so the remaining
	// activities are not patched. cancel() runs inside the PATCH handler before
	// the response is written, so it is observed before the next iteration's
	// guard check - making "fewer than all" PATCHes deterministic.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var patchCount atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/activities":
			w.Write([]byte(`{"items":[
				{"slug":"a","state":"ongoing","content":{"template":"alert"}},
				{"slug":"b","state":"ongoing","content":{"template":"alert"}},
				{"slug":"c","state":"ongoing","content":{"template":"alert"}}
			],"has_more":false}`))
		case r.Method == http.MethodPatch:
			patchCount.Add(1)
			cancel()
			w.Write([]byte(`{"state":"ended"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	api := client.NewAPIClient(srv.URL, "test-token")
	req := newReq(map[string]any{"state": "ongoing", "confirm": true})

	result, err := handleBulkEndActivities(ctx, req, api)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if n := patchCount.Load(); n < 1 || n >= 3 {
		t.Errorf("expected the loop to abort after the first PATCH (1 <= n < 3), got %d", n)
	}
	text := resultText(t, result)
	if !strings.Contains(text, "(aborted after") {
		t.Errorf("expected an abort note in the output, got: %s", text)
	}
}

func TestHandleBulkEndActivities_DryRunByDefault(t *testing.T) {
	var patchCount int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/activities":
			w.Write([]byte(`{"items":[
				{"slug":"grafana-cpu","state":"ongoing","content":{"template":"alert"}},
				{"slug":"grafana-disk","state":"ongoing","content":{"template":"alert"}}
			],"has_more":false}`))
		case r.Method == http.MethodPatch:
			patchCount++
		}
	}))
	defer srv.Close()

	api := client.NewAPIClient(srv.URL, "test-token")
	req := newReq(map[string]any{"source": "grafana"}) // confirm omitted -> dry-run

	result, err := handleBulkEndActivities(context.Background(), req, api)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if patchCount != 0 {
		t.Errorf("dry-run must not PATCH, got %d calls", patchCount)
	}
	text := resultText(t, result)
	if !strings.Contains(text, "Dry run: 2 activities match") {
		t.Errorf("expected dry-run preview, got: %s", text)
	}
	if !strings.Contains(text, "confirm=true") {
		t.Errorf("expected hint about confirm=true, got: %s", text)
	}
}

func TestHandleBulkEndActivities_NoMatches(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"items":[{"slug":"argocd-deploy","state":"ongoing","content":{"template":"steps"}}],"has_more":false}`))
	}))
	defer srv.Close()

	api := client.NewAPIClient(srv.URL, "test-token")
	req := newReq(map[string]any{"source": "grafana"})

	result, err := handleBulkEndActivities(context.Background(), req, api)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	text := resultText(t, result)
	if !strings.Contains(text, "No matching activities") {
		t.Errorf("expected 'No matching activities', got: %s", text)
	}
}

func TestHandleBulkEndActivities_SkipsAlreadyEnded(t *testing.T) {
	var patchCount int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/activities":
			w.Write([]byte(`{"items":[
				{"slug":"grafana-cpu","state":"ongoing","content":{"template":"alert"}},
				{"slug":"grafana-disk","state":"ended","content":{"template":"alert"}}
			],"has_more":false}`))
		case r.Method == http.MethodPatch:
			patchCount++
			body, _ := io.ReadAll(r.Body)
			w.Write(body)
		}
	}))
	defer srv.Close()

	api := client.NewAPIClient(srv.URL, "test-token")
	req := newReq(map[string]any{"source": "grafana", "confirm": true})

	result, err := handleBulkEndActivities(context.Background(), req, api)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if patchCount != 1 {
		t.Errorf("expected 1 PATCH (skip ENDED), got %d", patchCount)
	}
	text := resultText(t, result)
	if !strings.Contains(text, "Ended 1 activities") {
		t.Errorf("expected 'Ended 1 activities', got: %s", text)
	}
}

// ---------- matchesSource ----------

func TestMatchesSource(t *testing.T) {
	tests := []struct {
		slug, source string
		want         bool
	}{
		{"grafana-cpu", "grafana", true},
		{"grafana_disk", "grafana", true},
		{"grafana", "grafana", true},
		{"argocd-deploy", "grafana", false},
		{"my-grafana-thing", "grafana", false},
		{"grafana-", "grafana", true},
	}
	for _, tt := range tests {
		if got := matchesSource(tt.slug, tt.source); got != tt.want {
			t.Errorf("matchesSource(%q, %q) = %v, want %v", tt.slug, tt.source, got, tt.want)
		}
	}
}

// ---------- testPayloads ----------

func TestTestPayloads_AllProvidersPresent(t *testing.T) {
	if len(testPayloads) != len(relayTestProviders) {
		t.Errorf("testPayloads has %d entries, want %d (relayTestProviders)", len(testPayloads), len(relayTestProviders))
	}

	for _, provider := range relayTestProviders {
		payload, ok := testPayloads[provider]
		if !ok {
			t.Errorf("testPayloads missing provider %q", provider)
			continue
		}
		if payload == nil {
			t.Errorf("testPayloads[%q] is nil", provider)
		}
	}
}

func TestTestPayloads_AllMarshalable(t *testing.T) {
	for provider, payload := range testPayloads {
		data, err := json.Marshal(payload)
		if err != nil {
			t.Errorf("testPayloads[%q] failed to marshal: %v", provider, err)
			continue
		}
		if len(data) == 0 {
			t.Errorf("testPayloads[%q] marshaled to empty", provider)
		}
	}
}

// ---------- handleWaitForAnswer ----------

// shortAnswerPoll shrinks the poll interval for one test. Tests in this
// package do not run in parallel, so a plain save/restore is race-free.
func shortAnswerPoll(t *testing.T) {
	t.Helper()
	saved := answerPollInterval
	answerPollInterval = 5 * time.Millisecond
	t.Cleanup(func() { answerPollInterval = saved })
}

func activityJSON(state, template, answer string) string {
	if answer == "" {
		return fmt.Sprintf(`{"state":%q,"content":{"template":%q}}`, state, template)
	}
	return fmt.Sprintf(`{"state":%q,"content":{"template":%q,"answer":%s}}`, state, template, answer)
}

// waitForAnswerOutcome runs the handler and decodes the non-error result.
func waitForAnswerOutcome(t *testing.T, ctx context.Context, api *client.APIClient, args map[string]any) waitOutcome {
	t.Helper()
	result, err := handleWaitForAnswer(ctx, newReq(args), api)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	text := resultText(t, result)
	if result.IsError {
		t.Fatalf("expected a regular result, got tool error: %s", text)
	}
	var out waitOutcome
	if err := json.Unmarshal([]byte(text), &out); err != nil {
		t.Fatalf("result is not JSON (%v): %s", err, text)
	}
	return out
}

func TestHandleWaitForAnswer_AnswerRecorded(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, activityJSON("ongoing", "approval", `{"option":"yes","at":123,"by":"device"}`))
	}))
	defer srv.Close()
	api := client.NewAPIClient(srv.URL, "tok")

	out := waitForAnswerOutcome(t, context.Background(), api, map[string]any{"slug": "appr"})
	if !out.Answered || out.State != "ongoing" || !strings.Contains(string(out.Answer), `"yes"`) {
		t.Errorf("unexpected outcome: %+v", out)
	}
}

func TestHandleWaitForAnswer_PollsThroughPreempted(t *testing.T) {
	shortAnswerPoll(t)
	var calls atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Preempted is not terminal: the server promotes preempted activities
		// back to ongoing, where the answer then lands.
		if calls.Add(1) < 3 {
			io.WriteString(w, activityJSON("preempted", "approval", ""))
			return
		}
		io.WriteString(w, activityJSON("ongoing", "approval", `{"option":"ok","at":1,"by":"device"}`))
	}))
	defer srv.Close()
	api := client.NewAPIClient(srv.URL, "tok")

	out := waitForAnswerOutcome(t, context.Background(), api, map[string]any{"slug": "appr"})
	if !out.Answered {
		t.Errorf("expected an answer after the preempted stretch, got: %+v", out)
	}
	if calls.Load() < 3 {
		t.Errorf("expected at least 3 polls, got %d", calls.Load())
	}
}

func TestHandleWaitForAnswer_EndedUnansweredIsResult(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, activityJSON("ended", "approval", ""))
	}))
	defer srv.Close()
	api := client.NewAPIClient(srv.URL, "tok")

	out := waitForAnswerOutcome(t, context.Background(), api, map[string]any{"slug": "appr"})
	if out.Answered || out.State != "ended" || out.Reason == "" {
		t.Errorf("expected answered=false with state=ended and a reason, got: %+v", out)
	}
}

func TestHandleWaitForAnswer_TimeoutIsResult(t *testing.T) {
	shortAnswerPoll(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, activityJSON("ongoing", "approval", ""))
	}))
	defer srv.Close()
	api := client.NewAPIClient(srv.URL, "tok")

	out := waitForAnswerOutcome(t, context.Background(), api, map[string]any{"slug": "appr", "timeout_seconds": 0.05})
	if out.Answered || out.State != "ongoing" || !strings.Contains(out.Reason, "no answer") {
		t.Errorf("expected an answered=false timeout outcome, got: %+v", out)
	}
}

func TestHandleWaitForAnswer_TransientFailuresTolerated(t *testing.T) {
	shortAnswerPoll(t)
	var calls atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) <= 2 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		io.WriteString(w, activityJSON("ongoing", "approval", `{"option":"ok","at":1,"by":"device"}`))
	}))
	defer srv.Close()
	api := client.NewAPIClient(srv.URL, "tok")

	out := waitForAnswerOutcome(t, context.Background(), api, map[string]any{"slug": "appr"})
	if !out.Answered {
		t.Errorf("expected the wait to ride out two transient failures, got: %+v", out)
	}
}

func TestHandleWaitForAnswer_TransientFailureBudgetExhausted(t *testing.T) {
	shortAnswerPoll(t)
	var calls atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()
	api := client.NewAPIClient(srv.URL, "tok")

	result, err := handleWaitForAnswer(context.Background(), newReq(map[string]any{"slug": "appr"}), api)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !result.IsError {
		t.Fatalf("expected a tool error once the failure budget is spent, got: %s", resultText(t, result))
	}
	if got := calls.Load(); got != answerPollFailureBudget {
		t.Errorf("expected exactly %d polls, got %d", answerPollFailureBudget, got)
	}
}

func TestHandleWaitForAnswer_HardMissAborts(t *testing.T) {
	var calls atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()
	api := client.NewAPIClient(srv.URL, "tok")

	result, err := handleWaitForAnswer(context.Background(), newReq(map[string]any{"slug": "appr"}), api)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !result.IsError {
		t.Fatalf("expected a tool error for a 404, got: %s", resultText(t, result))
	}
	if got := calls.Load(); got != 1 {
		t.Errorf("a 404 should abort on the first poll, got %d polls", got)
	}
}

func TestHandleWaitForAnswer_EmptyTemplateIsError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"state":"ongoing"}`)
	}))
	defer srv.Close()
	api := client.NewAPIClient(srv.URL, "tok")

	result, err := handleWaitForAnswer(context.Background(), newReq(map[string]any{"slug": "appr"}), api)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !result.IsError || !strings.Contains(resultText(t, result), "no content") {
		t.Errorf("an activity without content should fail immediately, got: %s", resultText(t, result))
	}
}

func TestHandleWaitForAnswer_NonApprovalTemplateIsError(t *testing.T) {
	// A queue's done rows read like ticks, but a queue or a code card records no answer.
	for _, tmpl := range []string{"generic", "code", "queue"} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			io.WriteString(w, activityJSON("ongoing", tmpl, ""))
		}))
		api := client.NewAPIClient(srv.URL, "tok")

		result, err := handleWaitForAnswer(context.Background(), newReq(map[string]any{"slug": "appr"}), api)
		srv.Close()
		if err != nil {
			t.Fatalf("%s: unexpected error: %v", tmpl, err)
		}
		if !result.IsError || !strings.Contains(resultText(t, result), "not approval or checklist") {
			t.Errorf("%s: a template that is neither approval nor checklist should fail immediately, got: %s", tmpl, resultText(t, result))
		}
	}
}

// ---------- wait_for_answer on a checklist ----------

// checklistJSON is a checklist activity with items a and b, ticked as given.
func checklistJSON(state string, a, b bool) string {
	return fmt.Sprintf(`{"state":%q,"content":{"template":"checklist","items":[{"id":"a","label":"Milk","checked":%t},{"id":"b","label":"Eggs","checked":%t}]}}`, state, a, b)
}

func waitForChecklistOutcome(t *testing.T, api *client.APIClient, args map[string]any) checklistOutcome {
	t.Helper()
	result, err := handleWaitForAnswer(context.Background(), newReq(args), api)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	text := resultText(t, result)
	if result.IsError {
		t.Fatalf("expected a regular result, got tool error: %s", text)
	}
	var out checklistOutcome
	if err := json.Unmarshal([]byte(text), &out); err != nil {
		t.Fatalf("result is not JSON (%v): %s", err, text)
	}
	return out
}

func TestHandleWaitForAnswer_ChecklistTick(t *testing.T) {
	shortAnswerPoll(t)
	var calls atomic.Int64
	var firstWait, laterWait atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		if n == 1 {
			firstWait.Store(r.URL.Query().Get("wait"))
		} else {
			laterWait.Store(r.URL.Query().Get("wait"))
		}
		// The tick lands between the plain read and the first long-poll, so it
		// shows only if the plain read is the baseline.
		io.WriteString(w, checklistJSON("ongoing", false, n >= 2))
	}))
	defer srv.Close()
	api := client.NewAPIClient(srv.URL, "tok")

	out := waitForChecklistOutcome(t, api, map[string]any{"slug": "groceries", "timeout_seconds": 2})
	if !out.Changed || out.State != "ongoing" || out.Checked != 1 || out.Total != 2 || out.Reason != "" {
		t.Errorf("unexpected outcome: %+v", out)
	}
	want := []checklistItem{{ID: "a", Label: "Milk"}, {ID: "b", Label: "Eggs", Checked: true}}
	if !slices.Equal(out.Items, want) {
		t.Errorf("items = %+v, want %+v", out.Items, want)
	}
	if got := calls.Load(); got != 2 {
		t.Errorf("expected 2 reads, got %d", got)
	}
	if firstWait.Load() != "" || laterWait.Load() == "" {
		t.Errorf("the first read must be plain and the rest long-polls, got wait=%q then wait=%q", firstWait.Load(), laterWait.Load())
	}
}

func TestHandleWaitForAnswer_ChecklistEnded(t *testing.T) {
	shortAnswerPoll(t)
	var calls atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		state := "ongoing"
		if calls.Add(1) >= 2 {
			state = "ended"
		}
		io.WriteString(w, checklistJSON(state, true, true))
	}))
	defer srv.Close()
	api := client.NewAPIClient(srv.URL, "tok")

	out := waitForChecklistOutcome(t, api, map[string]any{"slug": "groceries"})
	if out.Changed || out.State != "ended" || out.Checked != 2 || out.Reason == "" {
		t.Errorf("expected changed=false with state=ended and a reason, got: %+v", out)
	}
}

func TestHandleWaitForAnswer_ChecklistTimeout(t *testing.T) {
	shortAnswerPoll(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, checklistJSON("ongoing", true, false))
	}))
	defer srv.Close()
	api := client.NewAPIClient(srv.URL, "tok")

	out := waitForChecklistOutcome(t, api, map[string]any{"slug": "groceries", "timeout_seconds": 0.05})
	if out.Changed || out.State != "ongoing" || out.Checked != 1 || len(out.Items) != 2 || !strings.Contains(out.Reason, "no change within") {
		t.Errorf("expected a changed=false timeout outcome with the items, got: %+v", out)
	}
}

func TestHandleWaitForAnswer_ChecklistSeenChecked(t *testing.T) {
	shortAnswerPoll(t)
	var calls atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		io.WriteString(w, checklistJSON("ongoing", true, true))
	}))
	defer srv.Close()
	api := client.NewAPIClient(srv.URL, "tok")

	// b was ticked after the caller's last look: no waiting at all.
	out := waitForChecklistOutcome(t, api, map[string]any{"slug": "groceries", "seen_checked": []any{"a"}})
	if !out.Changed || out.Checked != 2 {
		t.Errorf("expected an immediate changed=true, got: %+v", out)
	}
	if got := calls.Load(); got != 1 {
		t.Errorf("a differing seen_checked should return on the first read, got %d reads", got)
	}

	// The same set in another order, with a blank and a duplicate, is no change.
	calls.Store(0)
	out = waitForChecklistOutcome(t, api, map[string]any{"slug": "groceries", "seen_checked": []any{" b", "a", "", "a"}, "timeout_seconds": 1})
	if out.Changed || !strings.Contains(out.Reason, "no change within") {
		t.Errorf("a matching seen_checked should wait out the timeout, got: %+v", out)
	}
	if calls.Load() < 2 {
		t.Errorf("expected the wait to keep polling, got %d reads", calls.Load())
	}
}

func TestHandleWaitForAnswer_SeenCheckedOnlyOnChecklist(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, activityJSON("ongoing", "approval", ""))
	}))
	defer srv.Close()
	api := client.NewAPIClient(srv.URL, "tok")

	result, err := handleWaitForAnswer(context.Background(), newReq(map[string]any{"slug": "appr", "seen_checked": []any{}}), api)
	if err != nil || !result.IsError || !strings.Contains(resultText(t, result), "only applies to a checklist") {
		t.Errorf("seen_checked on an approval should be refused, got %v / %s", err, resultText(t, result))
	}
}

// The template is unknown before the first read, so an approval wait starts
// with the same plain GET a checklist needs, and long-polls right after it.
func TestHandleWaitForAnswer_ApprovalPlainReadThenLongPoll(t *testing.T) {
	var calls atomic.Int64
	var firstWait, secondWait atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			firstWait.Store(r.URL.Query().Get("wait"))
			io.WriteString(w, activityJSON("ongoing", "approval", ""))
			return
		}
		secondWait.Store(r.URL.Query().Get("wait"))
		io.WriteString(w, activityJSON("ongoing", "approval", `{"option":"yes","at":1,"by":"device"}`))
	}))
	defer srv.Close()
	api := client.NewAPIClient(srv.URL, "tok")

	out := waitForAnswerOutcome(t, context.Background(), api, map[string]any{"slug": "appr", "timeout_seconds": 30})
	if !out.Answered {
		t.Errorf("expected the answer from the long-poll, got: %+v", out)
	}
	if got := calls.Load(); got != 2 {
		t.Errorf("expected 2 reads, got %d", got)
	}
	if firstWait.Load() != "" || secondWait.Load() != "20" {
		t.Errorf("want a plain read then wait=20, got wait=%q then wait=%q", firstWait.Load(), secondWait.Load())
	}
}

func TestHandleWaitForAnswer_TemplateSwitchIsError(t *testing.T) {
	shortAnswerPoll(t)
	cases := map[string]struct {
		first, later string
		args         map[string]any
	}{
		"checklist to approval": {checklistJSON("ongoing", true, false), activityJSON("ongoing", "approval", ""),
			map[string]any{"slug": "deploy", "seen_checked": []any{"a"}, "timeout_seconds": 1}},
		"approval to checklist": {activityJSON("ongoing", "approval", ""), checklistJSON("ongoing", false, false),
			map[string]any{"slug": "deploy", "timeout_seconds": 1}},
		"checklist to generic": {checklistJSON("ongoing", false, false), activityJSON("ongoing", "generic", ""),
			map[string]any{"slug": "deploy", "timeout_seconds": 1}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			var calls atomic.Int64
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if calls.Add(1) == 1 {
					io.WriteString(w, tc.first)
					return
				}
				io.WriteString(w, tc.later)
			}))
			defer srv.Close()

			result, err := handleWaitForAnswer(context.Background(), newReq(tc.args), client.NewAPIClient(srv.URL, "tok"))
			if err != nil || !result.IsError || !strings.Contains(resultText(t, result), "changed from template") {
				t.Errorf("a template change mid-wait should be an error, got %v / %s", err, resultText(t, result))
			}
		})
	}
}

func TestHandleWaitForAnswer_CancelledContext(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, activityJSON("ongoing", "approval", ""))
	}))
	defer srv.Close()
	api := client.NewAPIClient(srv.URL, "tok")

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	result, err := handleWaitForAnswer(ctx, newReq(map[string]any{"slug": "appr"}), api)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !result.IsError || !strings.Contains(resultText(t, result), "cancelled") {
		t.Errorf("expected a cancellation error, got: %s", resultText(t, result))
	}
}

// TestWaitForAnswer_StreamsKeepalivesWithoutProgressToken drives
// wait_for_answer through a real streamable-HTTP transport with no
// progressToken, the way a browser connector behind Cloudflare calls it. The
// response must upgrade to SSE and carry a notifications/message keepalive
// frame before the result - that byte flow is what keeps the gateway and
// Cloudflare from cutting a byteless wait at their idle timeouts.
func TestWaitForAnswer_StreamsKeepalivesWithoutProgressToken(t *testing.T) {
	shortAnswerPoll(t)
	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, activityJSON("ongoing", "approval", ""))
	}))
	defer apiSrv.Close()

	mcpSrv := mcpserver.NewMCPServer("pushward-test", "0.0.0")
	registerCompositeTools(mcpSrv, client.NewAPIClient(apiSrv.URL, "tok"), nil)
	httpSrv := httptest.NewServer(mcpserver.NewStreamableHTTPServer(mcpSrv))
	defer httpSrv.Close()

	post := func(body, sessionID string) *http.Response {
		t.Helper()
		req, err := http.NewRequest(http.MethodPost, httpSrv.URL+"/mcp", strings.NewReader(body))
		if err != nil {
			t.Fatalf("building request: %v", err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		if sessionID != "" {
			req.Header.Set(mcpserver.HeaderKeySessionID, sessionID)
		}
		resp, err := httpSrv.Client().Do(req)
		if err != nil {
			t.Fatalf("posting: %v", err)
		}
		return resp
	}

	initBody := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":%q,"capabilities":{},"clientInfo":{"name":"probe","version":"0"}}}`, mcp.LATEST_PROTOCOL_VERSION)
	initResp := post(initBody, "")
	defer initResp.Body.Close()
	if initResp.StatusCode != http.StatusOK {
		t.Fatalf("initialize returned %d", initResp.StatusCode)
	}
	sessionID := initResp.Header.Get(mcpserver.HeaderKeySessionID)
	if sessionID == "" {
		t.Fatal("initialize returned no session id")
	}

	callResp := post(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"wait_for_answer","arguments":{"slug":"appr","timeout_seconds":1}}}`, sessionID)
	defer callResp.Body.Close()
	if callResp.StatusCode != http.StatusOK {
		t.Fatalf("tools/call returned %d", callResp.StatusCode)
	}
	if ct := callResp.Header.Get("Content-Type"); !strings.Contains(ct, "text/event-stream") {
		t.Fatalf("expected an SSE response for a token-less wait, got Content-Type %q", ct)
	}
	body, err := io.ReadAll(callResp.Body)
	if err != nil {
		t.Fatalf("reading SSE body: %v", err)
	}
	text := string(body)
	t.Logf("SSE body:\n%s", text)
	keepaliveAt := strings.Index(text, "notifications/message")
	resultAt := strings.Index(text, "answered")
	if keepaliveAt < 0 {
		t.Fatalf("no notifications/message keepalive frame in the SSE body: %s", text)
	}
	if resultAt < 0 {
		t.Fatalf("no wait result frame in the SSE body: %s", text)
	}
	if keepaliveAt > resultAt {
		t.Errorf("keepalive frame arrived after the result: %s", text)
	}
}

// ---------- wait_for_answer on a notification ----------

func TestHandleWaitForAnswer_NotificationAnswered(t *testing.T) {
	shortAnswerPoll(t)
	var calls atomic.Int64
	var sawWait atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/notifications/answers/42" {
			t.Errorf("path = %s", r.URL.Path)
		}
		if r.URL.Query().Get("wait") != "" {
			sawWait.Store(true)
		}
		if calls.Add(1) < 3 {
			io.WriteString(w, `{"notification_id":42,"status":"pending"}`)
			return
		}
		io.WriteString(w, `{"notification_id":42,"status":"answered","action_id":"reply","text":"oat milk"}`)
	}))
	defer srv.Close()
	api := client.NewAPIClient(srv.URL, "tok")

	out := waitForAnswerOutcome(t, context.Background(), api, map[string]any{"notification_id": float64(42)})
	if !out.Answered || out.State != "answered" || !strings.Contains(string(out.Answer), `"oat milk"`) {
		t.Errorf("unexpected outcome: %+v", out)
	}
	if !sawWait.Load() {
		t.Error("polls did not ask the server to hold (?wait=)")
	}
}

func TestHandleWaitForAnswer_NotificationTimeoutIsResult(t *testing.T) {
	shortAnswerPoll(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"notification_id":7,"status":"pending"}`)
	}))
	defer srv.Close()
	api := client.NewAPIClient(srv.URL, "tok")

	out := waitForAnswerOutcome(t, context.Background(), api, map[string]any{"notification_id": float64(7), "timeout_seconds": float64(1)})
	if out.Answered || out.State != "pending" || !strings.Contains(out.Reason, "no answer within") {
		t.Errorf("unexpected outcome: %+v", out)
	}
}

func TestHandleWaitForAnswer_TargetArguments(t *testing.T) {
	api := client.NewAPIClient("http://127.0.0.1:1", "tok")
	for name, args := range map[string]map[string]any{
		"neither":         {},
		"both":            {"slug": "appr", "notification_id": float64(1)},
		"fractional id":   {"notification_id": 1.5},
		"non-positive id": {"notification_id": float64(0)},
		"id wrong type":   {"notification_id": "abc"},
		"malformed slug":  {"slug": "Not A Slug!"},
		"seen not array":  {"slug": "groceries", "seen_checked": "a,b"},
		"seen null":       {"slug": "groceries", "seen_checked": nil},
		"seen non-string": {"slug": "groceries", "seen_checked": []any{"a", 1.0}},
		"seen on notif":   {"notification_id": float64(1), "seen_checked": []any{}},
	} {
		t.Run(name, func(t *testing.T) {
			result, err := handleWaitForAnswer(context.Background(), newReq(args), api)
			if err != nil || !result.IsError {
				t.Errorf("args %v: want a tool error, got %v / %s", args, err, resultText(t, result))
			}
		})
	}
}
