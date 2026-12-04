package tools

import (
	"regexp"
	"slices"
	"strings"
	"testing"

	mcpserver "github.com/mark3labs/mcp-go/server"

	"github.com/mac-lucky/pushward-mcp/internal/client"
)

// removedTools were folded into get_health and run_self_test. Agents that
// saved these names get "tool not found"; nothing may advertise them.
var removedTools = []string{"get_ready", "test_health", "test_notification", "test_activity_lifecycle", "test_email"}

// sentenceEnd matches the end of a sentence: a full stop, question or
// exclamation mark followed by a space or the end of the text.
var sentenceEnd = regexp.MustCompile(`[.!?](\s|$)`)

// The hosted server (no relay client) is the tool set most agents see and the
// one MCP directories grade. An agent picks a tool from its description alone,
// so each one says more than its name: at least two sentences, which is what
// it takes to name the action and then when to use it or what it returns. A
// read-only tool must also say it destroys nothing and can be repeated:
// mcp-go defaults an unset destructiveHint to true, and clients then ask
// before every read.
func TestHostedTools_DescriptionsAndHints(t *testing.T) {
	s := mcpserver.NewMCPServer("pushward-test", "0.0.0")
	RegisterAll(s, client.NewAPIClient("http://127.0.0.1:1", "tok"), nil)
	tools := s.ListTools()

	for _, name := range removedTools {
		if tools[name] != nil {
			t.Errorf("%s is still registered", name)
		}
	}

	selfTest := tools["run_self_test"]
	if selfTest == nil {
		t.Fatal("run_self_test is not registered on the hosted server")
	}
	schema := inputSchema(t, selfTest.Tool)
	if !slices.Contains(schema.Required, "kind") {
		t.Errorf("run_self_test: kind is not required (required %v)", schema.Required)
	}
	kind, _ := schema.Properties["kind"].(map[string]any)
	if enum, _ := kind["enum"].([]string); !slices.Equal(enum, []string{"notification", "activity", "email"}) {
		t.Errorf("run_self_test: kind enum = %v, want [notification activity email]", kind["enum"])
	}
	if a := selfTest.Tool.Annotations; a.ReadOnlyHint == nil || *a.ReadOnlyHint || a.DestructiveHint == nil || !*a.DestructiveHint || a.IdempotentHint == nil || *a.IdempotentHint {
		t.Errorf("run_self_test hints = %+v, want read-only false, destructive true, idempotent false", a)
	}

	for name, st := range tools {
		desc := strings.TrimSpace(st.Tool.Description)
		asWords := strings.ReplaceAll(name, "_", " ")
		for _, bare := range []string{asWords, st.Tool.Annotations.Title, st.Tool.Title} {
			if bare != "" && strings.EqualFold(strings.TrimSuffix(desc, "."), bare) {
				t.Errorf("%s: description %q only restates the name", name, desc)
			}
		}
		if n := len(sentenceEnd.FindAllString(desc, -1)); n < 2 {
			t.Errorf("%s: description has %d sentence(s), want at least 2: %q", name, n, desc)
		}
		for i, r := range desc {
			if r > 127 {
				t.Errorf("%s: non-ASCII %q at byte %d of the description", name, r, i)
				break
			}
		}
		a := st.Tool.Annotations
		if a.ReadOnlyHint != nil && *a.ReadOnlyHint {
			if a.DestructiveHint == nil || *a.DestructiveHint {
				t.Errorf("%s: read-only but destructiveHint is %v", name, a.DestructiveHint)
			}
			if a.IdempotentHint == nil || !*a.IdempotentHint {
				t.Errorf("%s: read-only but idempotentHint is %v", name, a.IdempotentHint)
			}
		}
		if a.OpenWorldHint == nil {
			t.Errorf("%s: openWorldHint unset", name)
		}
	}
}

// No tool in either configuration names a removed tool, so an agent reading a
// description is never sent to a tool that is gone.
func TestToolDescriptions_NameNoRemovedTool(t *testing.T) {
	s := mcpserver.NewMCPServer("pushward-test", "0.0.0")
	RegisterAll(s, client.NewAPIClient("http://127.0.0.1:1", "tok"), client.NewRelayClient("http://127.0.0.1:1", "tok"))
	for name, st := range s.ListTools() {
		texts := []string{st.Tool.Description}
		for _, p := range inputSchema(t, st.Tool).Properties {
			if prop, ok := p.(map[string]any); ok {
				if d, ok := prop["description"].(string); ok {
					texts = append(texts, d)
				}
			}
		}
		for _, text := range texts {
			for _, gone := range removedTools {
				if regexp.MustCompile(`\b` + gone + `\b`).MatchString(text) {
					t.Errorf("%s names the removed tool %s: %q", name, gone, text)
				}
			}
		}
	}
}
