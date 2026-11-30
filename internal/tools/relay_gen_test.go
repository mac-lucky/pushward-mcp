package tools

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"

	"github.com/mac-lucky/pushward-mcp/internal/client"
)

// The generated relay tools send the URL overrides their operation declares on
// the query string, as the relay's Parse reads them: booleans true/false (an
// explicit false included), numbers in plain decimal, nothing for an unset arg.
func TestRelayTools_SendQueryOverrides(t *testing.T) {
	payload := `{"action":"completed"}`
	cases := []struct {
		name      string
		handle    func(context.Context, mcp.CallToolRequest, *client.RelayClient) (*mcp.CallToolResult, error)
		args      map[string]any
		wantPath  string
		wantQuery string
		wantBody  string
	}{
		{
			name:      "payload tool, every kind",
			handle:    handleRelayGitea,
			args:      map[string]any{"payload_json": payload, "template": "queue", "ack": false, "priority": 8, "ack_repeat": 60.0, "retract": true, "level": "passive", "channels": "activity"},
			wantPath:  "/gitea",
			wantQuery: "ack=false&ack_repeat=60&channels=activity&level=passive&priority=8&retract=true&template=queue",
			wantBody:  payload,
		},
		{
			name:     "payload tool, no overrides",
			handle:   handleRelayGitea,
			args:     map[string]any{"payload_json": payload, "template": "", "ack": nil},
			wantPath: "/gitea",
			wantBody: payload,
		},
		{
			name:      "flat body tool keeps its body",
			handle:    handleRelayArgocd,
			args:      map[string]any{"app": "web", "event": "sync-succeeded", "widget": "cluster-health", "ack_expire": 7200},
			wantPath:  "/argocd",
			wantQuery: "ack_expire=7200&widget=cluster-health",
			wantBody:  `{"app":"web","event":"sync-succeeded"}`,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var path, query string
			var body []byte
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				path, query = r.URL.Path, r.URL.RawQuery
				body, _ = io.ReadAll(r.Body)
				w.Write([]byte(`{"status":"ok"}`))
			}))
			defer srv.Close()

			result, err := c.handle(context.Background(), newReq(c.args), client.NewRelayClient(srv.URL, "tok"))
			if err != nil || result.IsError {
				t.Fatalf("tool failed: %v %s", err, resultText(t, result))
			}
			if path != c.wantPath || query != c.wantQuery {
				t.Errorf("request = %s?%s, want %s?%s", path, query, c.wantPath, c.wantQuery)
			}
			var got, want any
			_ = json.Unmarshal(body, &got)
			_ = json.Unmarshal([]byte(c.wantBody), &want)
			if string(mustJSON(t, got)) != string(mustJSON(t, want)) {
				t.Errorf("body = %s, want %s", body, c.wantBody)
			}
		})
	}
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// template and widget are offered only by the tools whose route acts on them;
// the common overrides by every generated relay tool.
func TestRelayTools_AdvertiseDeclaredOverrides(t *testing.T) {
	s := mcpserver.NewMCPServer("pushward-test", "0.0.0")
	registerRelayTools(s, client.NewRelayClient("http://127.0.0.1:1", "tok"))
	has := func(tool, arg string) bool {
		st := s.GetTool(tool)
		if st == nil {
			t.Fatalf("%s not registered", tool)
		}
		_, ok := st.Tool.InputSchema.Properties[arg]
		return ok
	}
	for tool, want := range map[string]map[string]bool{
		"relay_gitea":      {"template": true, "widget": false, "retract": true, "ack": true},
		"relay_proxmox":    {"template": true, "widget": false},
		"relay_uptimekuma": {"widget": true, "template": false},
		"relay_gatus":      {"widget": true},
		"relay_argocd":     {"widget": true, "channels": true},
		"relay_sonarr":     {"template": false, "widget": false, "priority": true, "level": true},
	} {
		for arg, w := range want {
			if got := has(tool, arg); got != w {
				t.Errorf("%s has %s = %v, want %v", tool, arg, got, w)
			}
		}
	}

	// relay_universal takes the root's generated overrides, and its own
	// stricter source and channels schemas win over the generated ones.
	s = mcpserver.NewMCPServer("pushward-test", "0.0.0")
	RegisterAll(s, client.NewAPIClient("http://127.0.0.1:1", "tok"), client.NewRelayClient("http://127.0.0.1:1", "tok"))
	for _, arg := range []string{"ack", "ack_repeat", "ack_expire", "retract", "source", "channels", "priority", "level", "payload_json"} {
		if !has("relay_universal", arg) {
			t.Errorf("relay_universal lacks %s", arg)
		}
	}
	props := s.GetTool("relay_universal").Tool.InputSchema.Properties
	if src, _ := props["source"].(map[string]any); src["pattern"] != "^[a-z0-9-]*$" {
		t.Errorf("relay_universal source = %v, want the hand-written schema with its pattern", src)
	}
	for tool, want := range map[string]map[string]bool{
		"relay_universal": {"template": false, "widget": false},
	} {
		for arg, w := range want {
			if got := has(tool, arg); got != w {
				t.Errorf("%s has %s = %v, want %v", tool, arg, got, w)
			}
		}
	}
}
