package tools

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"

	"github.com/mac-lucky/pushward-mcp/internal/client"
)

// TestHandleCreateNotification_PushPresence exercises the generated handler's
// boolean presence logic (req.RequireBool -> *bool). This is the behavior the
// *bool/omitempty change exists for, and it is NOT covered by the client-level
// marshaling test: omitting push must drop the key entirely (so the server
// default of true applies), while an explicit false must be sent as false. A
// regression to the old `GetBool(..., false)` codegen - which forced push=false
// on omission, silently disabling APNs push - would fail this test.
func TestHandleCreateNotification_PushPresence(t *testing.T) {
	cases := []struct {
		name        string
		args        map[string]any
		wantPresent bool
		wantValue   bool
	}{
		{"omitted", map[string]any{"title": "T", "body": "B"}, false, false},
		{"explicit false", map[string]any{"title": "T", "body": "B", "push": false}, true, false},
		{"explicit true", map[string]any{"title": "T", "body": "B", "push": true}, true, true},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var raw map[string]json.RawMessage
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				if err := json.Unmarshal(body, &raw); err != nil {
					t.Fatalf("unmarshal request body: %v", err)
				}
				w.WriteHeader(http.StatusCreated)
				w.Write([]byte(`{"id":"notif-1"}`))
			}))
			defer srv.Close()

			api := client.NewAPIClient(srv.URL, "tok")
			result, err := handleCreateNotification(context.Background(), newReq(c.args), api)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if result.IsError {
				t.Fatalf("unexpected tool error: %s", resultText(t, result))
			}

			pushRaw, present := raw["push"]
			if present != c.wantPresent {
				t.Fatalf("push present=%v, want %v (body keys=%v)", present, c.wantPresent, raw)
			}
			if present {
				var got bool
				if err := json.Unmarshal(pushRaw, &got); err != nil {
					t.Fatalf("push is not a bool: %s", pushRaw)
				}
				if got != c.wantValue {
					t.Errorf("push=%v, want %v", got, c.wantValue)
				}
			}
		})
	}
}

// TestHandleCreateNotification_OpenURLOnTap: the flag reaches the body only
// when the caller gives it, so an omitted value sends the same body as before.
func TestHandleCreateNotification_OpenURLOnTap(t *testing.T) {
	for name, c := range map[string]struct {
		args map[string]any
		want string
	}{
		"omitted": {map[string]any{"title": "T", "body": "B", "url": "https://example.com"}, ""},
		"true":    {map[string]any{"title": "T", "body": "B", "url": "https://example.com", "open_url_on_tap": true}, "true"},
	} {
		t.Run(name, func(t *testing.T) {
			var raw map[string]json.RawMessage
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				if err := json.Unmarshal(body, &raw); err != nil {
					t.Errorf("unmarshal request body: %v", err)
				}
				w.WriteHeader(http.StatusCreated)
				w.Write([]byte(`{"id":"notif-1"}`))
			}))
			defer srv.Close()

			result, err := handleCreateNotification(context.Background(), newReq(c.args), client.NewAPIClient(srv.URL, "tok"))
			if err != nil || result.IsError {
				t.Fatalf("unexpected error: %v %v", err, result)
			}
			if got := string(raw["open_url_on_tap"]); got != c.want {
				t.Errorf("open_url_on_tap = %q, want %q", got, c.want)
			}
		})
	}
}

// TestHandleCreateNotification_MissingRequiredIsError covers the generated
// RequireString error path: omitting a required string returns an MCP error
// result (not a Go error), rather than the old error-swallowing inline closure
// that sent an empty string to the server.
func TestHandleCreateNotification_MissingRequiredIsError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("server must not be called when required args are missing")
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer srv.Close()

	api := client.NewAPIClient(srv.URL, "tok")
	// body present, title missing.
	result, err := handleCreateNotification(context.Background(), newReq(map[string]any{"body": "B"}), api)
	if err != nil {
		t.Fatalf("expected a nil Go error, got: %v", err)
	}
	if !result.IsError {
		t.Errorf("expected IsError=true when a required string is missing, got: %s", resultText(t, result))
	}
}

// Snooze minutes reach the body as integers, on both send tools; a
// fractional minute is refused here instead of being rounded into another
// duration.
func TestHandleCreateNotification_Snooze(t *testing.T) {
	var bodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		bodies = append(bodies, string(body))
		w.WriteHeader(http.StatusCreated)
		w.Write([]byte(`{"id":"1"}`))
	}))
	defer srv.Close()
	api := client.NewAPIClient(srv.URL, "tok")
	ctx := context.Background()

	args := map[string]any{"title": "Garage open", "body": "Since 21:40", "snooze": []any{float64(15), float64(60)}}
	if result, err := handleCreateNotification(ctx, newReq(args), api); err != nil || result.IsError {
		t.Fatalf("create_notification: %v %s", err, resultText(t, result))
	}
	args["send_at"] = "2030-01-01T09:00:00Z"
	if result, err := handleCreateScheduledNotification(ctx, newReq(args), api); err != nil || result.IsError {
		t.Fatalf("create_scheduled_notification: %v %s", err, resultText(t, result))
	}
	for i, b := range bodies {
		var got struct {
			Snooze json.RawMessage `json:"snooze"`
		}
		if err := json.Unmarshal([]byte(b), &got); err != nil || string(got.Snooze) != "[15,60]" {
			t.Errorf("request %d: snooze %s, want [15,60] (%v)", i, got.Snooze, err)
		}
	}

	bad := map[string]any{"title": "T", "body": "B", "snooze": []any{7.5}}
	result, err := handleCreateNotification(ctx, newReq(bad), api)
	if err != nil || !result.IsError {
		t.Errorf("a fractional minute: want a tool error, got %v / %s", err, resultText(t, result))
	}
	if len(bodies) != 2 {
		t.Errorf("%d requests, want 2: the fractional one must not be sent", len(bodies))
	}
}

// A question form needs the fields on both send tools, as a client lists them:
// an action's description with its 256-character cap, and step, step_count
// and step_group with their bounds. step_group's bound is only in the spec's
// prose, so a rewording that drops it fails here.
func TestNotificationToolSchema_ActionDescriptionAndSteps(t *testing.T) {
	s := mcpserver.NewMCPServer("pushward-test", "0.0.0")
	RegisterAll(s, client.NewAPIClient("http://127.0.0.1:1", "tok"), nil)
	for _, name := range []string{"create_notification", "create_scheduled_notification"} {
		st := s.GetTool(name)
		if st == nil {
			t.Fatalf("%s not registered", name)
		}
		buf, err := json.Marshal(st.Tool)
		if err != nil {
			t.Fatal(err)
		}
		var listed struct {
			InputSchema struct {
				Properties map[string]map[string]any `json:"properties"`
				Required   []string                  `json:"required"`
			} `json:"inputSchema"`
		}
		if err := json.Unmarshal(buf, &listed); err != nil {
			t.Fatal(err)
		}
		props := listed.InputSchema.Properties

		items, _ := props["actions"]["items"].(map[string]any)
		itemProps, _ := items["properties"].(map[string]any)
		desc, _ := itemProps["description"].(map[string]any)
		if desc["type"] != "string" || desc["maxLength"] != float64(256) || desc["description"] == "" {
			t.Errorf("%s: actions[].description = %v, want a described string of at most 256", name, desc)
		}
		if req, _ := items["required"].([]any); len(req) != 2 || req[0] != "id" || req[1] != "title" {
			t.Errorf("%s: actions items required = %v, want [id title]", name, items["required"])
		}

		for _, field := range []string{"step", "step_count"} {
			d, _ := props[field]["description"].(string)
			if props[field]["type"] != "number" || !strings.HasSuffix(d, "(min: 1, max: 20)") {
				t.Errorf("%s: %s = %v, want a number bounded 1 to 20", name, field, props[field])
			}
		}
		if d, _ := props["step_group"]["description"].(string); props["step_group"]["type"] != "string" || !strings.Contains(d, "1-64 characters") {
			t.Errorf("%s: step_group = %v, want a string that states its 1-64 characters", name, props["step_group"])
		}
		for _, r := range listed.InputSchema.Required {
			if strings.HasPrefix(r, "step") {
				t.Errorf("%s: %s is required; all three are optional together", name, r)
			}
		}
	}
}

// The step fields reach the body on both send tools, integers as integers,
// next to an action description forwarded untouched; left out, none is sent.
func TestHandleCreateNotification_Steps(t *testing.T) {
	var bodies []map[string]json.RawMessage
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]json.RawMessage
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode request body: %v", err)
		}
		bodies = append(bodies, body)
		w.WriteHeader(http.StatusCreated)
		w.Write([]byte(`{"id":1}`))
	}))
	defer srv.Close()
	api := client.NewAPIClient(srv.URL, "tok")
	ctx := context.Background()

	args := map[string]any{
		"title": "Release 2.4", "body": "Which region first?",
		"step": float64(2), "step_count": float64(4), "step_group": "release-24-7f3a",
		"actions": []any{map[string]any{"id": "eu", "title": "EU", "description": "Smaller traffic, rolls back faster"}},
	}
	if result, err := handleCreateNotification(ctx, newReq(args), api); err != nil || result.IsError {
		t.Fatalf("create_notification: %v %s", err, resultText(t, result))
	}
	args["send_at"] = "2030-01-01T09:00:00Z"
	if result, err := handleCreateScheduledNotification(ctx, newReq(args), api); err != nil || result.IsError {
		t.Fatalf("create_scheduled_notification: %v %s", err, resultText(t, result))
	}
	for i, b := range bodies {
		if string(b["step"]) != "2" || string(b["step_count"]) != "4" || string(b["step_group"]) != `"release-24-7f3a"` {
			t.Errorf("request %d: step %s, step_count %s, step_group %s", i, b["step"], b["step_count"], b["step_group"])
		}
		if !strings.Contains(string(b["actions"]), `"description":"Smaller traffic, rolls back faster"`) {
			t.Errorf("request %d: actions %s lost the description", i, b["actions"])
		}
	}

	bodies = nil
	if result, err := handleCreateNotification(ctx, newReq(map[string]any{"title": "T", "body": "B"}), api); err != nil || result.IsError {
		t.Fatalf("create_notification: %v %s", err, resultText(t, result))
	}
	for _, key := range []string{"step", "step_count", "step_group"} {
		if v, ok := bodies[0][key]; ok {
			t.Errorf("%s = %s sent, want it left out", key, v)
		}
	}
}

// An approval option can ask for a device unlock before it fires. content_json
// is forwarded as raw JSON, so the key has to be advertised in the tool
// description and arrive in the PATCH body untouched.
func TestHandleUpdateActivity_ApprovalAuthenticationRequired(t *testing.T) {
	s := mcpserver.NewMCPServer("pushward-test", "0.0.0")
	RegisterAll(s, client.NewAPIClient("http://127.0.0.1:1", "tok"), nil)
	st := s.GetTool("update_activity")
	if st == nil {
		t.Fatal("update_activity not registered")
	}
	prop, _ := st.Tool.InputSchema.Properties["content_json"].(map[string]any)
	if desc, _ := prop["description"].(string); !strings.Contains(desc, "authentication_required") {
		t.Errorf("content_json description does not offer authentication_required on approval options: %s", desc)
	}

	var got struct {
		Content struct {
			Options []map[string]json.RawMessage `json:"options"`
		} `json:"content"`
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(body, &got); err != nil {
			t.Errorf("unmarshal request body: %v", err)
		}
		w.Write([]byte(`{"slug":"deploy"}`))
	}))
	defer srv.Close()

	content := `{"template":"approval","state":"Deploy 2.4?","options":[{"id":"deploy","title":"Deploy","authentication_required":true},{"id":"hold","title":"Hold"}]}`
	result, err := handleUpdateActivity(context.Background(), newReq(map[string]any{"slug": "deploy", "content_json": content}), client.NewAPIClient(srv.URL, "tok"))
	if err != nil || result.IsError {
		t.Fatalf("update_activity: %v %s", err, resultText(t, result))
	}
	if len(got.Content.Options) != 2 {
		t.Fatalf("sent %d options, want 2", len(got.Content.Options))
	}
	if v := string(got.Content.Options[0]["authentication_required"]); v != "true" {
		t.Errorf("first option authentication_required = %q, want true", v)
	}
	if _, ok := got.Content.Options[1]["authentication_required"]; ok {
		t.Error("second option gained an authentication_required it was not sent with")
	}
}

// The widget look and density fields ride content_json like every other content
// field. Omitted they must stay omitted, since the server reads a missing key as
// "the user's pick applies"; null, "" and by-size objects must reach it as sent.
func TestHandleWidget_Style(t *testing.T) {
	s := mcpserver.NewMCPServer("pushward-test", "0.0.0")
	RegisterAll(s, client.NewAPIClient("http://127.0.0.1:1", "tok"), nil)
	for _, name := range []string{"create_widget", "update_widget"} {
		st := s.GetTool(name)
		if st == nil {
			t.Fatalf("%s not registered", name)
		}
		prop, _ := st.Tool.InputSchema.Properties["content_json"].(map[string]any)
		desc, _ := prop["description"].(string)
		for _, want := range []string{"style (standard|bold|classic, any template)", "style_by_size ({small|medium|large|lock_screen: look})", "density (auto|compact|comfortable)", "density_by_size", "422 widget.content_invalid", "template change away from stat_list is refused", "overrides that pick", "Leave it out unless the user asks"} {
			if !strings.Contains(desc, want) {
				t.Errorf("%s content_json description lacks %q", name, want)
			}
		}
		tool, _ := json.Marshal(st.Tool)
		for _, old := range []string{"refined", "rethink", "original"} {
			if strings.Contains(strings.ToLower(string(tool)), old) {
				t.Errorf("%s still names the retired look %q", name, old)
			}
		}
	}

	var sent json.RawMessage
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Content json.RawMessage `json:"content"`
		}
		raw, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(raw, &body); err != nil {
			t.Errorf("unmarshal request body: %v", err)
		}
		sent = body.Content
		w.Write([]byte(`{"slug":"queue"}`))
	}))
	defer srv.Close()
	api := client.NewAPIClient(srv.URL, "tok")

	cases := []struct {
		name    string
		handler func(context.Context, mcp.CallToolRequest, *client.APIClient) (*mcp.CallToolResult, error)
		content string
	}{
		{"create without style", handleCreateWidget, `{"template":"value","value":42}`},
		{"create with every look field", handleCreateWidget, `{"template":"stat_list","stat_rows":[{"label":"Queue","value":"3"}],"style":"classic","style_by_size":{"large":"bold","lock_screen":"classic"},"density":"comfortable","density_by_size":{"lock_screen":"compact","small":"compact"}}`},
		{"update to bold", handleUpdateWidget, `{"style":"bold"}`},
		{"update replaces the by-size maps", handleUpdateWidget, `{"style_by_size":{"medium":"standard"},"density_by_size":{"large":"auto"}}`},
		{"update clears with null", handleUpdateWidget, `{"style":null,"style_by_size":null,"density":null,"density_by_size":null}`},
		{"update clears with empty", handleUpdateWidget, `{"style":"","density":""}`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			sent = nil
			args := map[string]any{"slug": "queue", "name": "Queue", "content_json": c.content}
			result, err := c.handler(context.Background(), newReq(args), api)
			if err != nil || result.IsError {
				t.Fatalf("%v %s", err, resultText(t, result))
			}
			// Byte-equal: the handler forwards content_json raw, so any rewrite is a regression.
			if string(sent) != c.content {
				t.Errorf("sent content %s, want %s", sent, c.content)
			}
		})
	}
}
