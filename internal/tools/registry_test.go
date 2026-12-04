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

// abbreviation matches the abbreviations tool descriptions use, whose full
// stop does not end a sentence.
var abbreviation = regexp.MustCompile(`\b(e\.g|i\.e|etc|vs|cf)\.`)

// sentenceCount counts the sentences in a description, so "Get widget, e.g. by
// slug." is one sentence, not two.
func sentenceCount(desc string) int {
	return len(sentenceEnd.FindAllString(abbreviation.ReplaceAllString(desc, "$1"), -1))
}

// localTools answer from data embedded in the binary and call nothing outside
// it, so they are the only closed-world tools. mcp-go defaults openWorldHint to
// true, so these are the tools that must state it, as false.
var localTools = map[string]bool{
	"get_pushward_docs":           true,
	"get_pushward_best_practices": true,
}

func TestSentenceCount(t *testing.T) {
	for desc, want := range map[string]int{
		"Get widget, e.g. by slug.":                     1,
		"Cancel a receipt, i.e. stop it. Returns it.":   2,
		"Lists keys, names etc. and slugs.":             1,
		"Set progress to 0.5. Then end it!":             2,
		"Read one widget by slug. Sends nothing.":       2,
		"Update activity":                               0,
		"Compare create vs. update. Pick one. Then go?": 3,
	} {
		if got := sentenceCount(desc); got != want {
			t.Errorf("sentenceCount(%q) = %d, want %d", desc, got, want)
		}
	}
}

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
	// The default cleanup deletes the activity, and a delete takes even an
	// ended card off the Lock Screen at once.
	if desc := selfTest.Tool.Description; !strings.Contains(desc, "takes the card off the Lock Screen at once") {
		t.Errorf("run_self_test does not say its cleanup removes the card: %q", desc)
	}

	for name, st := range tools {
		desc := strings.TrimSpace(st.Tool.Description)
		asWords := strings.ReplaceAll(name, "_", " ")
		for _, bare := range []string{asWords, st.Tool.Annotations.Title, st.Tool.Title} {
			if bare != "" && strings.EqualFold(strings.TrimSuffix(desc, "."), bare) {
				t.Errorf("%s: description %q only restates the name", name, desc)
			}
		}
		if n := sentenceCount(desc); n < 2 {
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
		if want := !localTools[name]; a.OpenWorldHint == nil || *a.OpenWorldHint != want {
			t.Errorf("%s: openWorldHint is %v, want %v", name, a.OpenWorldHint, want)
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
