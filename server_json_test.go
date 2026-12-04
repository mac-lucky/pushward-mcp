package main

import (
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// server.json is what the MCP Registry lists. The registry only accepts the
// OCI package when the image's io.modelcontextprotocol.server.name label
// equals "name", and nothing at publish time checks the rest against this
// repo, so these tests do.

const (
	hostedMCPURL = "https://mcp.pushward.app/mcp"
	ociImage     = "ghcr.io/mac-lucky/pushward-mcp"
)

type serverJSON struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Version     string `json:"version"`
	Remotes     []struct {
		Type string `json:"type"`
		URL  string `json:"url"`
	} `json:"remotes"`
	Packages []struct {
		RegistryType string `json:"registryType"`
		Identifier   string `json:"identifier"`
		Version      string `json:"version"`
		Transport    struct {
			Type string `json:"type"`
		} `json:"transport"`
		EnvironmentVariables []struct {
			Name       string `json:"name"`
			IsRequired bool   `json:"isRequired"`
			IsSecret   bool   `json:"isSecret"`
		} `json:"environmentVariables"`
	} `json:"packages"`
}

func readServerJSON(t *testing.T) serverJSON {
	t.Helper()
	data, err := os.ReadFile("server.json")
	if err != nil {
		t.Fatal(err)
	}
	var s serverJSON
	if err := json.Unmarshal(data, &s); err != nil {
		t.Fatalf("server.json: %v", err)
	}
	return s
}

func TestServerJSONNameMatchesDockerLabel(t *testing.T) {
	s := readServerJSON(t)
	if s.Name == "" {
		t.Fatal("server.json has no name")
	}
	// The registry schema caps the description at 100 characters.
	if n := len(s.Description); n == 0 || n > 100 {
		t.Errorf("description is %d characters, want 1 to 100", n)
	}

	data, err := os.ReadFile("Dockerfile")
	if err != nil {
		t.Fatal(err)
	}
	// Only the final stage's labels end up in the published image config.
	lines := strings.Split(string(data), "\n")
	last := -1
	for i, l := range lines {
		if strings.HasPrefix(strings.ToUpper(strings.TrimSpace(l)), "FROM ") {
			last = i
		}
	}
	if last < 0 {
		t.Fatal("Dockerfile has no FROM")
	}
	final := strings.Join(lines[last:], "\n")
	m := regexp.MustCompile(`io\.modelcontextprotocol\.server\.name="([^"]*)"`).FindStringSubmatch(final)
	if m == nil {
		t.Fatal("final Dockerfile stage has no io.modelcontextprotocol.server.name label")
	}
	if m[1] != s.Name {
		t.Errorf("Dockerfile label io.modelcontextprotocol.server.name = %q, server.json name = %q", m[1], s.Name)
	}
}

func TestServerJSONRemoteIsHostedServer(t *testing.T) {
	s := readServerJSON(t)
	if len(s.Remotes) != 1 {
		t.Fatalf("got %d remotes, want 1", len(s.Remotes))
	}
	r := s.Remotes[0]
	if r.Type != "streamable-http" || r.URL != hostedMCPURL {
		t.Errorf("remote = %s %s, want streamable-http %s", r.Type, r.URL, hostedMCPURL)
	}

	// The Claude Code plugin registers the same endpoint.
	data, err := os.ReadFile(filepath.Join(".claude-plugin", "plugin.json"))
	if err != nil {
		t.Fatal(err)
	}
	var plugin struct {
		MCPServers map[string]struct {
			URL string `json:"url"`
		} `json:"mcpServers"`
	}
	if err := json.Unmarshal(data, &plugin); err != nil {
		t.Fatalf("plugin.json: %v", err)
	}
	if got := plugin.MCPServers["pushward"].URL; got != r.URL {
		t.Errorf("plugin.json pushward url = %q, server.json remote = %q", got, r.URL)
	}
}

func TestServerJSONOCIPackage(t *testing.T) {
	s := readServerJSON(t)
	if len(s.Packages) != 1 {
		t.Fatalf("got %d packages, want 1", len(s.Packages))
	}
	p := s.Packages[0]
	if p.RegistryType != "oci" {
		t.Fatalf("registryType = %q, want oci", p.RegistryType)
	}
	if !strings.HasPrefix(p.Identifier, ociImage+":") {
		t.Errorf("identifier = %q, want %s:<version>", p.Identifier, ociImage)
	}
	// CI stamps both from the tag; the published image tags carry no v.
	if tag := strings.TrimPrefix(p.Identifier, ociImage+":"); tag != s.Version {
		t.Errorf("image tag %q differs from version %q", tag, s.Version)
	}
	// The registry rejects an OCI package with its own version field.
	if p.Version != "" {
		t.Errorf("OCI package has version %q; the tag in identifier is the version", p.Version)
	}
	if p.Transport.Type != "stdio" {
		t.Errorf("transport = %q, want stdio", p.Transport.Type)
	}

	read := configEnvNames(t)
	declared := map[string]bool{}
	for _, ev := range p.EnvironmentVariables {
		declared[ev.Name] = true
		if !read[ev.Name] {
			t.Errorf("server.json declares %s, which internal/config never reads", ev.Name)
		}
		if ev.Name == "PUSHWARD_API_TOKEN" && (!ev.IsRequired || !ev.IsSecret) {
			t.Errorf("PUSHWARD_API_TOKEN must be isRequired and isSecret")
		}
	}
	if !declared["PUSHWARD_API_TOKEN"] {
		t.Error("server.json does not declare PUSHWARD_API_TOKEN, which stdio mode requires")
	}
}

// configEnvNames returns every name internal/config passes to os.Getenv, read
// from the source so a renamed variable fails here instead of in a client.
func configEnvNames(t *testing.T) map[string]bool {
	t.Helper()
	files, err := filepath.Glob(filepath.Join("internal", "config", "*.go"))
	if err != nil {
		t.Fatal(err)
	}
	names := map[string]bool{}
	fset := token.NewFileSet()
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, f, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(file, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok || len(call.Args) == 0 {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok || sel.Sel.Name != "Getenv" {
				return true
			}
			if pkg, ok := sel.X.(*ast.Ident); !ok || pkg.Name != "os" {
				return true
			}
			if lit, ok := call.Args[0].(*ast.BasicLit); ok && lit.Kind == token.STRING {
				if v, err := strconv.Unquote(lit.Value); err == nil {
					names[v] = true
				}
			}
			return true
		})
	}
	if len(names) == 0 {
		t.Fatal("found no os.Getenv calls in internal/config")
	}
	return names
}
