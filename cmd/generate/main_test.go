package main

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"text/template"
)

// repoRoot walks up from the test's cwd to the module root (where go.mod lives),
// skipping the test if it cannot be found (e.g. in a stripped sandbox).
func repoRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Skip("cannot find go.mod")
		}
		dir = parent
	}
}

// apiSpec parses the committed root API spec, skipping rather than failing where
// the file is absent (a stripped sandbox), which is what every spec-backed test
// wants.
func apiSpec(t *testing.T) *openAPISpec {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(repoRoot(t), "openapi.yaml"))
	if err != nil {
		t.Skipf("openapi.yaml not found: %v", err)
	}
	return parseSpecJSON(data, "api")
}

func TestToSnakeCase(t *testing.T) {
	tests := []struct {
		input string
		want  string
	}{
		{"listActivities", "list_activities"},
		{"createActivity", "create_activity"},
		{"getMe", "get_me"},
		{"getHealth", "get_health"},
		{"postGrafanaWebhook", "post_grafana_webhook"},
	}
	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			got := toSnakeCase(tt.input)
			if got != tt.want {
				t.Errorf("toSnakeCase(%q) = %q, want %q", tt.input, got, tt.want)
			}
		})
	}
}

func TestToPascalCase(t *testing.T) {
	tests := []struct {
		input string
		want  string
	}{
		{"ended_ttl", "EndedTTL"},
		{"thread_id", "ThreadID"},
		{"image_url", "ImageURL"},
		{"collapse_id", "CollapseID"},
		{"source_display_name", "SourceDisplayName"},
		{"argocd", "Argocd"},
		{"api", "API"},
		{"stale_ttl", "StaleTTL"},
		{"dismissal_ttl", "DismissalTTL"},
	}
	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			got := toPascalCase(tt.input)
			if got != tt.want {
				t.Errorf("toPascalCase(%q) = %q, want %q", tt.input, got, tt.want)
			}
		})
	}
}

func TestSchemaType(t *testing.T) {
	tests := []struct {
		name string
		s    schemaObj
		want string
	}{
		{
			name: "string type",
			s:    schemaObj{Type: "string"},
			want: "string",
		},
		{
			name: "integer type",
			s:    schemaObj{Type: "integer"},
			want: "integer",
		},
		{
			name: "nullable integer",
			s:    schemaObj{Type: []any{"integer", "null"}},
			want: "integer",
		},
		{
			name: "nullable string",
			s:    schemaObj{Type: []any{"string", "null"}},
			want: "string",
		},
		{
			name: "int64 format no type",
			s:    schemaObj{Format: "int64"},
			want: "number",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := schemaType(tt.s)
			if got != tt.want {
				t.Errorf("schemaType() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestStringBranch(t *testing.T) {
	enum := []string{"passive", "0"}
	got := stringBranch(schemaObj{OneOf: []schemaObj{{Type: "string", Enum: enum}, {Type: "integer"}}})
	if schemaType(got) != "string" || !slices.Equal(got.Enum, enum) {
		t.Errorf("union: type %q enum %v, want string %v", schemaType(got), got.Enum, enum)
	}
	// The nullable wrapper around a $ref has no string values to take.
	got = stringBranch(schemaObj{OneOf: []schemaObj{{Ref: "#/components/schemas/X"}, {Type: "null"}}})
	if got.Type != nil || got.Enum != nil {
		t.Errorf("nullable ref: type %v enum %v, want both unset", got.Type, got.Enum)
	}
}

func TestIsFlat(t *testing.T) {
	spec := &openAPISpec{} // empty spec, no components needed for these tests

	tests := []struct {
		name   string
		schema schemaObj
		want   bool
	}{
		{
			name: "4 flat string props",
			schema: schemaObj{
				Properties: map[string]schemaObj{
					"a": {Type: "string"},
					"b": {Type: "string"},
					"c": {Type: "string"},
					"d": {Type: "string"},
				},
			},
			want: true,
		},
		{
			name: "nested ref prop",
			schema: schemaObj{
				Properties: map[string]schemaObj{
					"a":      {Type: "string"},
					"nested": {Ref: "#/components/schemas/Foo"},
				},
			},
			want: false,
		},
		{
			name: "array of ref items",
			schema: schemaObj{
				Properties: map[string]schemaObj{
					"a":    {Type: "string"},
					"list": {Type: "array", Items: &schemaObj{Ref: "#/components/schemas/Bar"}},
				},
			},
			want: false,
		},
		{
			name: "12 flat props is ok",
			schema: func() schemaObj {
				props := make(map[string]schemaObj)
				for i := 0; i < 12; i++ {
					props[string(rune('a'+i))] = schemaObj{Type: "string"}
				}
				return schemaObj{Properties: props}
			}(),
			want: true,
		},
		{
			name: "13 flat props exceeds limit",
			schema: func() schemaObj {
				props := make(map[string]schemaObj)
				for i := 0; i < 13; i++ {
					props[string(rune('a'+i))] = schemaObj{Type: "string"}
				}
				return schemaObj{Properties: props}
			}(),
			want: false,
		},
		{
			name:   "empty schema",
			schema: schemaObj{},
			want:   false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := isFlat(spec, tt.schema)
			if got != tt.want {
				t.Errorf("isFlat() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestExtractPathParams(t *testing.T) {
	tests := []struct {
		name      string
		path      string
		wantNames []string
	}{
		{
			name:      "single param",
			path:      "/activities/{slug}",
			wantNames: []string{"slug"},
		},
		{
			name:      "two params",
			path:      "/activities/{slug}/share/{codeID}",
			wantNames: []string{"slug", "codeID"},
		},
		{
			name:      "no params",
			path:      "/health",
			wantNames: nil,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			params := extractPathParams(tt.path)
			if len(params) != len(tt.wantNames) {
				t.Fatalf("extractPathParams(%q) returned %d params, want %d", tt.path, len(params), len(tt.wantNames))
			}
			for i, p := range params {
				if p.Name != tt.wantNames[i] {
					t.Errorf("param[%d].Name = %q, want %q", i, p.Name, tt.wantNames[i])
				}
				if !p.Required {
					t.Errorf("param[%d].Required = false, want true", i)
				}
				if p.MCPType != "String" {
					t.Errorf("param[%d].MCPType = %q, want %q", i, p.MCPType, "String")
				}
			}
		})
	}
}

func TestDeterministicOutput(t *testing.T) {
	rootDir := repoRoot(t)

	apiSpecPath := filepath.Join(rootDir, "openapi.yaml")
	relaySpecPath := filepath.Join(rootDir, "relay-openapi.json")

	// Verify spec files exist
	if _, err := os.Stat(apiSpecPath); err != nil {
		t.Skipf("openapi.yaml not found: %v", err)
	}
	if _, err := os.Stat(relaySpecPath); err != nil {
		t.Skipf("relay-openapi.json not found: %v", err)
	}

	generate := func() ([]byte, []byte) {
		apiData, _ := os.ReadFile(apiSpecPath)
		apiSpec := parseSpecJSON(apiData, "api")
		apiTools := buildAPITools(apiSpec)

		relayData, _ := os.ReadFile(relaySpecPath)
		relaySpec := parseSpecJSON(relayData, "relay")
		relayTools := buildRelayTools(relaySpec)

		apiOut := renderTemplate(apiToolsTemplate, apiTools)
		relayOut := renderTemplate(relayToolsTemplate, relayGen{Tools: relayTools})
		return apiOut, relayOut
	}

	apiOut1, relayOut1 := generate()
	apiOut2, relayOut2 := generate()

	if string(apiOut1) != string(apiOut2) {
		t.Error("API tools output is not deterministic across two runs")
	}
	if string(relayOut1) != string(relayOut2) {
		t.Error("Relay tools output is not deterministic across two runs")
	}
}

func renderTemplate(tmpl *template.Template, data any) []byte {
	var buf bytes.Buffer
	if err := tmpl.Execute(&buf, data); err != nil {
		panic(err)
	}
	return buf.Bytes()
}

// The relay documents POST /, which dispatches to the provider routes. It has
// no provider name, and a tool built from it would be named relay_ with a Go
// func named Relay.
func TestBuildRelayTools_SkipsRootRoute(t *testing.T) {
	spec := parseSpecJSON([]byte(`{"paths": {
		"/": {"post": {"operationId": "post-root-webhook", "summary": "Receive any webhook"}},
		"/grafana": {"post": {"operationId": "post-grafana-webhook", "summary": "Receive Grafana alert webhook"}}
	}}`), "relay")
	tools := buildRelayTools(spec)
	if len(tools) != 1 || tools[0].Name != "relay_grafana" {
		names := make([]string, 0, len(tools))
		for _, tl := range tools {
			names = append(names, tl.Name)
		}
		t.Errorf("buildRelayTools = %v, want only relay_grafana", names)
	}
}

// relay_universal is hand-written. The relay hides /universal from its spec
// today; if it stops hiding it, generation must still leave the name alone.
func TestBuildRelayTools_SkipsHandwrittenRoutes(t *testing.T) {
	spec := parseSpecJSON([]byte(`{"paths": {
		"/universal": {"post": {"operationId": "post-universal-webhook", "summary": "Receive any JSON webhook"}},
		"/grafana": {"post": {"operationId": "post-grafana-webhook", "summary": "Receive Grafana alert webhook"}}
	}}`), "relay")
	tools := buildRelayTools(spec)
	if len(tools) != 1 || tools[0].Name != "relay_grafana" {
		names := make([]string, 0, len(tools))
		for _, tl := range tools {
			names = append(names, tl.Name)
		}
		t.Errorf("buildRelayTools = %v, want only relay_grafana", names)
	}
}

// Every generated tool states all four hints from its method: a read is
// read-only, not destructive and idempotent; a delete is destructive; a patch
// is a repeatable non-destructive update, except update_activity, whose
// repeat pushes and spends quota again; a POST adds something each time unless
// it is an upsert, which overwrites what the slug already holds (destructive)
// and can be repeated (idempotent). Each generated tool also gets a
// hand-written description, since the spec summaries only restate the
// operation name.
func TestBuildAPITools_Hints(t *testing.T) {
	want := map[string]toolHints{
		"GET":    {ReadOnly: true, Idempotent: true, OpenWorld: true},
		"DELETE": {Destructive: true, Idempotent: true, OpenWorld: true},
		"PATCH":  {Idempotent: true, OpenWorld: true},
		"POST":   {OpenWorld: true},
	}
	exceptions := map[string]toolHints{
		"create_activity": {Destructive: true, Idempotent: true, OpenWorld: true},
		"create_widget":   {Destructive: true, Idempotent: true, OpenWorld: true},
		"create_mute":     {Destructive: true, Idempotent: true, OpenWorld: true},
		"update_activity": {OpenWorld: true},
	}
	tools := buildAPITools(apiSpec(t))
	for _, tl := range tools {
		w, ok := want[tl.Method]
		if !ok {
			t.Errorf("%s: no expected hints for method %s", tl.Name, tl.Method)
			continue
		}
		if e, ok := exceptions[tl.Name]; ok {
			w = e
		}
		if tl.Hints != w {
			t.Errorf("%s (%s): hints %+v, want %+v", tl.Name, tl.Method, tl.Hints, w)
		}
	}
	for name := range exceptions {
		if !slices.ContainsFunc(tools, func(tl toolDef) bool { return tl.Name == name }) {
			t.Errorf("%s is not generated", name)
		}
	}
	for path, item := range apiSpec(t).Paths {
		for _, op := range item {
			if !skipOperation(path, op) && toolDescriptions[op.OperationID] == "" {
				t.Errorf("%s has no entry in toolDescriptions", op.OperationID)
			}
		}
	}
}

// The descriptions tell an agent what the server does on each call, so the
// claims that are easy to get backwards are pinned here: an unchanged widget
// PATCH is a heartbeat a poller must keep sending, a widget re-POST stores
// content without refreshing the devices, deleting an ended activity takes
// its card off the Lock Screen at once, and GET /health is a liveness check
// that never touches the database.
func TestToolDescriptions_ServerBehaviour(t *testing.T) {
	for _, c := range []struct {
		op         string
		has, lacks []string
	}{
		{op: "updateWidget",
			has:   []string{"changes nothing pushes nothing and costs no quota", "even when it has not changed", "does not refresh the devices"},
			lacks: []string{"not on a timer", "rather than on a timer", "replaces the whole content when you have all of it"}},
		{op: "createWidget",
			has:   []string{"pushes nothing", "every later change goes through update_widget"},
			lacks: []string{"each change pushes", "quota.exceeded"}},
		{op: "deleteWidget",
			lacks: []string{"create_widget with the same slug"}},
		{op: "deleteActivity",
			has:   []string{"at once in any state, ended included"},
			lacks: []string{"only the stored record goes", "until its own dismissal", "when its own dismissal time comes"}},
		{op: "getHealth",
			has:   []string{"liveness", "database"},
			lacks: []string{"ready"}},
		{op: "updateActivity",
			has: []string{"a repeat of the same patch included"}},
	} {
		desc := toolDescriptions[c.op]
		if desc == "" {
			t.Errorf("%s has no description", c.op)
			continue
		}
		for _, s := range c.has {
			if !strings.Contains(desc, s) {
				t.Errorf("%s description lacks %q", c.op, s)
			}
		}
		for _, s := range c.lacks {
			if strings.Contains(desc, s) {
				t.Errorf("%s description says %q", c.op, s)
			}
		}
	}
}

func TestBuildAPITools_ExpectedSet(t *testing.T) {
	tools := buildAPITools(apiSpec(t))
	if len(tools) == 0 {
		t.Fatal("buildAPITools produced zero tools")
	}
	byName := make(map[string]toolDef, len(tools))
	for _, tl := range tools {
		byName[tl.Name] = tl
	}
	for _, want := range []string{"create_activity", "create_notification", "update_activity", "create_widget", "update_widget"} {
		if _, ok := byName[want]; !ok {
			t.Errorf("expected generated tool %q, missing", want)
		}
	}
	// listActivities and getActivity are handled by composite tools and must be
	// skipped, else they would collide with the hand-written handlers (compile
	// error). getActivity is superseded to add the include_log_backlog option.
	if _, ok := byName["list_activities"]; ok {
		t.Error("list_activities should be skipped (handled by composite tool)")
	}
	if _, ok := byName["get_activity"]; ok {
		t.Error("get_activity should be skipped (handled by composite tool with include_log_backlog)")
	}
	for _, name := range []string{"create_integration_key", "list_integration_keys", "revoke_integration_key", "update_integration_key", "roll_integration_key"} {
		if _, ok := byName[name]; ok {
			t.Errorf("%s should be skipped (hand-written in integration_keys.go)", name)
		}
	}
	// create_activity has no content field; only the widget/activity updates do.
	if byName["create_activity"].ContentJSON {
		t.Error("create_activity should not use content_json (no content field)")
	}
	if !byName["create_widget"].ContentJSON {
		t.Error("create_widget should use content_json")
	}
	// The widget content description must not leak activity-only templates, and
	// must mention the widget template set. countdown and gauge are no longer a
	// tell - both schemas carry them - so test the ones only activities have.
	for _, activityOnly := range []string{"generic", "steps", "timeline"} {
		if d := byName["create_widget"].ContentDesc; strings.Contains(d, activityOnly) {
			t.Errorf("create_widget content desc leaks activity template %q: %s", activityOnly, d)
		}
	}
	if d := byName["create_widget"].ContentDesc; !strings.Contains(d, "stat_list") {
		t.Errorf("create_widget content desc missing widget templates: %s", d)
	}
}

// The widget content description is hand-written while the enum it documents
// lives in the spec, so the two drift silently: the 1.6 templates sat in the
// spec for a release while the description still advertised five. Every enum
// value must appear in the description a coding agent reads.
// TestWidgetContentFieldParity keeps the hand-written widget content_json prose
// in step with the spec. The description is prose, not text generated from the
// schema, so refreshing openapi.yaml on its own leaves a newly added server
// field undocumented and agents never learn it exists - which is exactly how
// device_sort shipped invisible. The activity side has the same guard in
// TestActivityImageFieldParity.
//
// Forward direction only. Pulling field names back out of prose would need a
// word-shaped regex that matches half the sentence, so an advertised-but-absent
// field is left to review; the drift that actually happens is the server growing
// a field this string never hears about.
func TestWidgetContentFieldParity(t *testing.T) {
	spec := apiSpec(t)
	widget, ok := spec.Components.Schemas[widgetContentSchema]
	if !ok {
		t.Fatalf("%s schema missing from openapi.yaml", widgetContentSchema)
	}
	if len(widget.Properties) == 0 {
		t.Fatalf("%s carries no properties - the committed openapi.yaml is behind the server", widgetContentSchema)
	}
	// POST and PATCH share the field list; only the lead sentence differs. The
	// template enum is stripped first: value, trend and flow are widget template
	// names as well as WidgetContent properties, so that clause alone would keep
	// the sweep green with the fields themselves undocumented.
	desc := strings.Replace(contentJSONDesc(true, "POST"), widgetTemplateEnumClause, "", 1)
	for name := range widget.Properties {
		if !mentionsField(desc, name) {
			t.Errorf("widget content field %q is in the spec but absent from the content_json description", name)
		}
	}
}

func TestWidgetTemplateEnumParity(t *testing.T) {
	spec := apiSpec(t)
	widget, ok := spec.Components.Schemas[widgetContentSchema]
	if !ok {
		t.Fatalf("%s schema missing from openapi.yaml", widgetContentSchema)
	}
	tmpl, ok := widget.Properties["template"]
	if !ok || len(tmpl.Enum) == 0 {
		t.Fatalf("%s.template carries no enum", widgetContentSchema)
	}
	for _, name := range tmpl.Enum {
		if !slices.Contains(widgetTemplateNames, name) {
			t.Errorf("widget template %q is in the spec enum but absent from the content_json description", name)
		}
	}
	for _, name := range widgetTemplateNames {
		if !slices.Contains(tmpl.Enum, name) {
			t.Errorf("widget template %q is advertised but the spec enum does not carry it", name)
		}
	}
}

// activityContentMapping returns the Activity.content discriminator mapping
// (template name -> content schema), failing the test when the spec no longer
// states it per template.
func activityContentMapping(t *testing.T, spec *openAPISpec) map[string]string {
	t.Helper()
	activity, ok := spec.Components.Schemas["Activity"]
	if !ok {
		t.Fatal("Activity schema missing from openapi.yaml")
	}
	content, ok := activity.Properties["content"]
	if !ok || content.Discriminator == nil || len(content.Discriminator.Mapping) == 0 {
		t.Fatal("Activity.content carries no discriminator mapping")
	}
	// The mapping is only a statement about templates while it is keyed on the
	// template field; repointed at anything else it still parses, and everything
	// reading it would then be walking the wrong axis.
	if got := content.Discriminator.PropertyName; got != "template" {
		t.Fatalf("Activity.content discriminates on %q, not template", got)
	}
	return content.Discriminator.Mapping
}

// The activity template list is prose, like the widget one, and it drifted the
// same way: board and log rode the spec before the description named them. The
// discriminator mapping is the spec's statement of which templates exist.
func TestActivityTemplateEnumParity(t *testing.T) {
	spec := apiSpec(t)
	mapping := activityContentMapping(t, spec)
	for name := range mapping {
		if !slices.Contains(activityTemplateNames, name) {
			t.Errorf("activity template %q is in the spec mapping but absent from the content_json description", name)
		}
	}
	for _, name := range activityTemplateNames {
		if _, ok := mapping[name]; !ok {
			t.Errorf("activity template %q is advertised but the spec mapping does not carry it", name)
		}
	}
}

// mentionsField reports whether desc names exactly this property. The widget
// side gets away with strings.Contains because no two widget field names nest;
// the activity set is full of pairs that do - url inside url_action, unit inside
// units, value inside min_value, state inside playback_state, progress inside
// live_progress - and a substring check passes on every one of them while the
// field itself goes undocumented. RE2's \b counts _ as a word character, which
// is the boundary these names need.
func mentionsField(desc, name string) bool {
	return regexp.MustCompile(`\b` + regexp.QuoteMeta(name) + `\b`).MatchString(desc)
}

// The activity content description drifted for several releases while the spec
// grew step_rows, step_weights, step_colors, live_progress, primary_series and
// the content-level tap targets: the widget side has had a parity guard since
// device_sort shipped invisible, the activity side only had one for the media
// and image clauses. This is the general case.
//
// Forward direction only, like the widget test. Server-owned properties are
// exempted through the spec's own readOnly flag rather than a hand-list - the
// generator already skips read-only properties when it builds tool params, so
// the test agrees with it by construction - and the derived set is then pinned,
// so a field the server newly marks read-only fails here instead of silently
// falling out of the sweep. (The reverse - a field losing readOnly - is already
// loud: it enters the sweep and has to be documented.)
func TestActivityContentFieldParity(t *testing.T) {
	spec := apiSpec(t)
	mapping := activityContentMapping(t, spec)
	// The template enum is stripped for the same reason the widget sweep strips
	// its own: a field that shares a name with a template would match the enum
	// and never need documenting.
	desc := strings.Replace(contentJSONDesc(false, "PATCH"), activityTemplateEnumClause, "", 1)

	readOnly, writable := make(map[string]bool), make(map[string]bool)
	for template, ref := range mapping {
		schema, ok := spec.Components.Schemas[refTypeName(ref)]
		if !ok {
			t.Fatalf("template %q maps to %q, which is not a component schema", template, ref)
		}
		for name, prop := range schema.Properties {
			if prop.ReadOnly {
				readOnly[name] = true
				continue
			}
			writable[name] = true
		}
	}
	// A field carried by several templates is only server-owned if every one of
	// them marks it read-only. Classifying on the first schema seen would pick a
	// side by map-iteration order, so a half-read-only field would flip the
	// exemption between runs instead of failing.
	var fields, serverOwned, conflicting []string
	for name := range readOnly {
		if writable[name] {
			conflicting = append(conflicting, name)
			continue
		}
		serverOwned = append(serverOwned, name)
	}
	if len(conflicting) > 0 {
		t.Fatalf("%v are read-only on one activity template and writable on another - the spec has to pick one", sortedClone(conflicting))
	}
	for name := range writable {
		fields = append(fields, name)
	}
	if len(fields) == 0 {
		t.Fatal("the activity content schemas carry no properties - the committed openapi.yaml is behind the server")
	}

	for _, name := range sortedClone(fields) {
		if !mentionsField(desc, name) {
			t.Errorf("activity content field %q is in the spec but absent from the content_json description", name)
		}
	}

	// A read-only field is normally invisible to an agent: naming one in the
	// description invites a write the server strips. log_backlog, answer and the
	// timer's pause fields are the deliberate exceptions, documented as things to
	// fetch rather than send (answer is the whole outcome API of the approval
	// template, and paused is write-only, so paused_at is the only way to read a
	// pause back). tick_url is named only to say it is server-owned, so an agent
	// that reads it back from get_activity does not echo it in a PATCH.
	documented := []string{"answer", "log_backlog", "paused_at", "paused_seconds", "tick_url"}
	want := []string{"answer", "answer_round", "log_backlog", "paused_at", "paused_seconds", "snoozed_until", "tick_url", "warning_pushed"}
	got := sortedClone(serverOwned)
	if !slices.Equal(got, want) {
		t.Errorf("the spec marks %v read-only, the exemption list is %v", got, want)
	}
	for _, name := range got {
		if slices.Contains(documented, name) {
			continue
		}
		if mentionsField(desc, name) {
			t.Errorf("server-owned field %q is named in the content_json description", name)
		}
	}
}

// The general sweep stops at top-level content fields, so an option field the
// server adds (authentication_required) would reach the spec without reaching
// agents. Every property of an approval option has to be named in the approval
// clause.
func TestActivityApprovalOptionFieldParity(t *testing.T) {
	spec := apiSpec(t)
	ref, ok := activityContentMapping(t, spec)["approval"]
	if !ok {
		t.Fatal("the spec mapping carries no approval template")
	}
	options, ok := spec.Components.Schemas[refTypeName(ref)].Properties["options"]
	if !ok || options.Items == nil {
		t.Fatalf("%s carries no options array", ref)
	}
	props := resolveRef(spec, *options.Items).Properties
	if _, ok := props["authentication_required"]; !ok {
		t.Fatal("approval options carry no authentication_required - the committed openapi.yaml is behind the server")
	}
	for name := range props {
		if !mentionsField(activityApprovalClause, name) {
			t.Errorf("approval option field %q is in the spec but absent from the approval clause", name)
		}
	}
}

// The general sweep stops at top-level content fields, so the fields of an
// array item (a checklist item, a queue row, a gauge threshold) reach the spec
// without reaching agents. Each has to be named in its template's own clause;
// the sentinel is a field the committed spec must already carry, so a stale
// openapi.yaml fails here instead of passing on an empty item.
func TestActivityArrayItemFieldParity(t *testing.T) {
	spec := apiSpec(t)
	mapping := activityContentMapping(t, spec)
	for _, tc := range []struct{ template, field, sentinel, clause string }{
		{"checklist", "items", "checked", activityChecklistClause},
		{"queue", "rows", "status", activityQueueClause},
		{"gauge", "thresholds", "label", activityGaugeClause},
	} {
		ref, ok := mapping[tc.template]
		if !ok {
			t.Errorf("the spec mapping carries no %s template", tc.template)
			continue
		}
		arr, ok := spec.Components.Schemas[refTypeName(ref)].Properties[tc.field]
		if !ok || arr.Items == nil {
			t.Errorf("%s carries no %s array", ref, tc.field)
			continue
		}
		props := resolveRef(spec, *arr.Items).Properties
		if _, ok := props[tc.sentinel]; !ok {
			t.Errorf("%s %s carry no %s - the committed openapi.yaml is behind the server", tc.template, tc.field, tc.sentinel)
		}
		for name := range props {
			if !mentionsField(tc.clause, name) {
				t.Errorf("%s %s field %q is in the spec but absent from the %s clause", tc.template, tc.field, name, tc.template)
			}
		}
	}
}

// segments and checks are a 422 off the templates that take them, so a mention
// anywhere in the description (all the widget sweep asks for) is not enough:
// each has to sit in the clause of every template that takes it, and every
// field of a check has to be named there.
func TestWidgetTemplateGatedFieldParity(t *testing.T) {
	for _, tc := range []struct{ clause, field string }{
		{widgetProgressClause, "segments"},
		{widgetGaugeClause, "segments"},
		{widgetStatusClause, "checks"},
	} {
		if !mentionsField(tc.clause, tc.field) {
			t.Errorf("%q is absent from the clause %q", tc.field, tc.clause)
		}
	}
	spec := apiSpec(t)
	checks, ok := spec.Components.Schemas[widgetContentSchema].Properties["checks"]
	if !ok || checks.Items == nil {
		t.Fatalf("%s carries no checks array - the committed openapi.yaml is behind the server", widgetContentSchema)
	}
	check := resolveRef(spec, *checks.Items)
	if len(check.Properties) == 0 {
		t.Fatal("widget checks carry no fields")
	}
	for name := range check.Properties {
		if !mentionsField(widgetStatusClause, name) {
			t.Errorf("widget check field %q is in the spec but absent from the status clause", name)
		}
	}
	severity := check.Properties["severity"]
	for _, v := range severity.Enum {
		if !strings.Contains(widgetStatusClause, v) {
			t.Errorf("check severity %q is in the spec enum but absent from the status clause", v)
		}
	}
}

// The general sweep passes a timer field named anywhere in the description, and
// paused already appears in the media clause, so deleting it from the timer
// clause would go unnoticed there. Every writable property only the timer
// schema carries has to be in its own clause, and the direction list the clause
// is built from has to match the spec enum.
func TestActivityCountdownFieldParity(t *testing.T) {
	spec := apiSpec(t)
	mapping := activityContentMapping(t, spec)
	ref, ok := mapping["countdown"]
	if !ok {
		t.Fatal("the spec mapping carries no countdown template")
	}
	if alias := mapping["timer"]; alias != ref {
		t.Errorf("timer maps to %q and countdown to %q; the clause documents them as one template", alias, ref)
	}
	countdown, ok := spec.Components.Schemas[refTypeName(ref)]
	if !ok {
		t.Fatalf("countdown maps to %q, which is not a component schema", ref)
	}
	shared := make(map[string]bool)
	for _, other := range mapping {
		if other == ref {
			continue
		}
		if schema, ok := spec.Components.Schemas[refTypeName(other)]; ok {
			for name := range schema.Properties {
				shared[name] = true
			}
		}
	}
	var own []string
	for name, prop := range countdown.Properties {
		if !shared[name] && !prop.ReadOnly {
			own = append(own, name)
		}
	}
	if len(own) == 0 {
		t.Fatal("ContentCountdown carries no timer-only properties - the committed openapi.yaml is behind the server")
	}
	for _, name := range sortedClone(own) {
		if !mentionsField(activityCountdownClause, name) {
			t.Errorf("timer field %q is in the spec but absent from the timer clause", name)
		}
	}

	direction, ok := countdown.Properties["direction"]
	if !ok || len(direction.Enum) == 0 {
		t.Fatal("ContentCountdown.direction carries no enum")
	}
	if listed, want := sortedClone(countdownDirections), sortedClone(direction.Enum); !slices.Equal(listed, want) {
		t.Errorf("the description offers directions %v, the spec enum is %v", listed, want)
	}
}

// Every property only the media schema carries (the player fields and their
// controls) has to be named in the media clauses: like the image trio, the
// server 422s them on any other template, so an agent that learns them from
// the spec but not from the description sends a request the wrong way round.
// The player fields and the control slots are checked against their own clause,
// because favorite is both and volume is a prefix of two slots - one combined
// clause matched them whichever half was deleted.
func TestActivityMediaFieldParity(t *testing.T) {
	spec := apiSpec(t)
	mapping := activityContentMapping(t, spec)
	mediaRef, ok := mapping["media"]
	if !ok {
		t.Fatal("the spec mapping carries no media template - the committed openapi.yaml is behind the server")
	}
	media, ok := spec.Components.Schemas[refTypeName(mediaRef)]
	if !ok {
		t.Fatalf("media maps to %q, which is not a component schema", mediaRef)
	}
	shared := make(map[string]bool)
	for template, ref := range mapping {
		if template == "media" {
			continue
		}
		schema, ok := spec.Components.Schemas[refTypeName(ref)]
		if !ok {
			continue
		}
		for name := range schema.Properties {
			shared[name] = true
		}
	}
	var mediaOnly []string
	for name := range media.Properties {
		if !shared[name] {
			mediaOnly = append(mediaOnly, name)
		}
	}
	slices.Sort(mediaOnly)
	if len(mediaOnly) == 0 {
		t.Fatal("ContentMedia carries no media-only properties - the committed openapi.yaml is behind the server")
	}

	t.Run("media-only fields", func(t *testing.T) {
		// Matched against the player clause alone, not the controls one: favorite
		// is a player field and a control slot, and volume is a prefix of the
		// volume_up/volume_down slots, so both still matched a combined clause
		// after their own documentation was deleted.
		for _, name := range mediaOnly {
			clause := activityMediaClause
			if name == "controls" {
				// controls opens its own clause rather than sitting in the field list.
				clause = activityMediaControlsClause
			}
			if !strings.Contains(clause, name) {
				t.Errorf("media-only field %q is in the spec but absent from the media clause: %s", name, clause)
			}
		}
	})

	t.Run("playback_state enum", func(t *testing.T) {
		state, ok := media.Properties["playback_state"]
		if !ok || len(state.Enum) == 0 {
			t.Fatal("ContentMedia.playback_state carries no enum")
		}
		if listed, want := sortedClone(mediaPlaybackStates), sortedClone(state.Enum); !slices.Equal(listed, want) {
			t.Errorf("the description offers playback states %v, the spec enum is %v", listed, want)
		}
	})

	t.Run("seconds caps", func(t *testing.T) {
		// position_seconds and duration_seconds share the 7-day ceiling, and the
		// clause states it as a number. The spec carried the position_seconds cap
		// for a release while the description said nothing, which is the drift
		// this pins.
		for _, field := range []string{"position_seconds", "duration_seconds"} {
			prop, ok := media.Properties[field]
			if !ok {
				t.Errorf("ContentMedia carries no %s - the committed openapi.yaml is behind the server", field)
				continue
			}
			if prop.Maximum == nil {
				t.Errorf("%s carries no maximum in the spec, so the cap the description states is unpinned", field)
				continue
			}
			if *prop.Maximum != float64(mediaSecondsMax) {
				t.Errorf("the description caps %s at %d, the spec maximum is %s", field, mediaSecondsMax, formatBound(*prop.Maximum))
			}
		}
	})

	t.Run("control slots", func(t *testing.T) {
		controls, ok := media.Properties["controls"]
		if !ok || len(controls.Properties) == 0 {
			t.Fatal("ContentMedia.controls carries no properties")
		}
		// Every slot except the extra array has to be named; extra is documented
		// as a shape rather than a slot.
		for name := range controls.Properties {
			if !strings.Contains(activityMediaControlsClause, name) {
				t.Errorf("control slot %q is in the spec but absent from the controls clause: %s", name, activityMediaControlsClause)
			}
		}
	})
}

func sortedClone(values []string) []string {
	sorted := slices.Clone(values)
	slices.Sort(sorted)
	return sorted
}

// The image trio is accepted on the generic, media and steps templates only -
// the server 422s it anywhere else - so a description that names the fields without
// the restriction sends agents into a rejected request. The field names are
// prose; the template list, the shape enum and both caps are the named lists the
// clause is built from, checked here against a spec that moves - the same drift
// the widget enum hit.
func TestActivityImageFieldParity(t *testing.T) {
	spec := apiSpec(t)
	mapping := activityContentMapping(t, spec)

	// Which templates accept an image, which fields they take, and the bounds on
	// those fields, all read off the spec rather than restated here - restating is
	// what drifts.
	fields := make(map[string]bool)
	maxLengths := make(map[string]int)
	var shapes []string
	var templates []string
	for template, ref := range mapping {
		schema, ok := spec.Components.Schemas[refTypeName(ref)]
		if !ok {
			t.Errorf("template %q maps to %q, which is not a component schema", template, ref)
			continue
		}
		carries := false
		for name, prop := range schema.Properties {
			if !strings.HasPrefix(name, "image_") {
				continue
			}
			fields[name] = true
			carries = true
			if prop.MaxLength != nil {
				if prior, seen := maxLengths[name]; seen && prior != *prop.MaxLength {
					t.Errorf("%s caps at %d on template %q but %d on another - the description can only state one", name, *prop.MaxLength, template, prior)
				}
				maxLengths[name] = *prop.MaxLength
			}
			if name == "image_shape" && len(prop.Enum) > 0 {
				sorted := slices.Clone(prop.Enum)
				slices.Sort(sorted)
				if shapes != nil && !slices.Equal(shapes, sorted) {
					t.Errorf("image_shape offers %v on template %q but %v on another", sorted, template, shapes)
				}
				shapes = sorted
			}
		}
		if carries {
			templates = append(templates, template)
		}
	}
	if len(fields) == 0 {
		t.Fatal("no image_ fields on any activity content schema - the committed openapi.yaml is behind the server")
	}
	slices.Sort(templates)

	// PATCH is the variant that ships: CreateActivityRequest has no content
	// property, so content_json reaches an agent only on update_activity.
	desc := contentJSONDesc(false, "PATCH")
	for name := range fields {
		if !strings.Contains(activityImageClause, name) {
			t.Errorf("activity content field %q is in the spec but absent from the image clause", name)
		}
	}
	// Scanned over the whole description, not just the image clause: an image
	// field named anywhere else is advertised just as loudly.
	for _, name := range regexp.MustCompile(`image_[a-z_]+`).FindAllString(desc, -1) {
		if !fields[name] {
			t.Errorf("the content_json description advertises %q, which no activity content schema carries", name)
		}
	}

	if listed := sortedClone(imageTemplates); !slices.Equal(listed, templates) {
		t.Errorf("the image clause lists templates %v, the spec carries image fields on %v", listed, templates)
	}
	if len(shapes) == 0 {
		t.Error("image_shape carries no enum in the spec, so the shapes the description offers are unpinned")
	} else if listed := sortedClone(imageShapes); !slices.Equal(listed, shapes) {
		t.Errorf("the description offers shapes %v, the spec enum is %v", listed, shapes)
	}

	// A cap the description overstates is a request the agent builds and the
	// server rejects, so both numbers come from the spec too.
	for _, stated := range []struct {
		field string
		limit int
	}{
		{"image_url", imageURLMaxLength},
		{"image_thumbhash", imageThumbhashMaxLength},
	} {
		want, ok := maxLengths[stated.field]
		if !ok {
			t.Errorf("%s carries no maxLength in the spec, so the cap the description states is unpinned", stated.field)
			continue
		}
		if stated.limit != want {
			t.Errorf("the description caps %s at %d, the spec maxLength is %d", stated.field, stated.limit, want)
		}
	}

	// Widgets have no image support at all. If the server grows it, the widget
	// description needs its own clause before this assertion is relaxed.
	widget, ok := spec.Components.Schemas[widgetContentSchema]
	if !ok {
		t.Fatalf("%s schema missing from openapi.yaml", widgetContentSchema)
	}
	for name := range widget.Properties {
		if strings.HasPrefix(name, "image_") {
			t.Errorf("%s gained %q but the widget content_json description documents no images", widgetContentSchema, name)
		}
	}
}

// A relay operation's query parameters become optional tool args next to its
// body fields, typed from their schema, with the bounds and enum carried over.
func TestBuildRelayTools_QueryParams(t *testing.T) {
	spec := parseSpecJSON([]byte(`{"paths": {"/argocd": {"post": {
		"operationId": "post-argocd-webhook", "summary": "Receive ArgoCD sync webhook",
		"parameters": [
			{"name": "template", "in": "query", "description": "queue draws a queue", "schema": {"type": "string", "enum": ["queue"]}},
			{"name": "priority", "in": "query", "description": "Priority", "schema": {"type": "integer", "minimum": 0, "maximum": 10}},
			{"name": "ack", "in": "query", "description": "Repeat", "schema": {"type": "boolean"}},
			{"name": "X-Trace", "in": "header", "schema": {"type": "string"}}
		],
		"requestBody": {"content": {"application/json": {"schema": {"type": "object", "properties": {"app": {"type": "string"}}}}}}
	}}}}`), "relay")
	tools := buildRelayTools(spec)
	if len(tools) != 1 {
		t.Fatalf("got %d tools, want 1", len(tools))
	}
	tl := tools[0]
	if len(tl.Params) != 1 || tl.Params[0].Name != "app" {
		t.Errorf("body params = %+v, want only app", tl.Params)
	}
	got := map[string]paramDef{}
	for _, p := range tl.QueryParams {
		got[p.Name] = p
	}
	if len(got) != 3 {
		t.Fatalf("query params = %+v, want ack, priority, template (no header)", tl.QueryParams)
	}
	if p := got["template"]; p.MCPType != "String" || len(p.Enum) != 1 || p.Enum[0] != "queue" || p.Required {
		t.Errorf("template = %+v, want an optional string enum [queue]", p)
	}
	if p := got["priority"]; p.MCPType != "Number" || p.Desc != "Priority (min: 0, max: 10)" {
		t.Errorf("priority = %+v, want a number with its bounds", p)
	}
	if p := got["ack"]; p.MCPType != "Boolean" || p.Desc != "Repeat" {
		t.Errorf("ack = %+v, want a boolean", p)
	}
	out := string(renderTemplate(relayToolsTemplate, relayGen{Tools: tools}))
	for _, want := range []string{`q.Set("ack", strconv.FormatBool(v))`, `q.Set("priority", strconv.FormatFloat(v, 'f', -1, 64))`, `relay.PostWebhook(ctx, "argocd", body, q)`} {
		if !strings.Contains(out, want) {
			t.Errorf("generated relay tools lack %s", want)
		}
	}
}

func TestRelayArgCollisions(t *testing.T) {
	tools := []toolDef{
		{Name: "relay_komodo", Params: []paramDef{{Name: "level"}}, QueryParams: []paramDef{{Name: "level"}, {Name: "ack"}}},
		{Name: "relay_sonarr", PayloadJSON: true, QueryParams: []paramDef{{Name: "level"}, {Name: "payload_json"}}},
	}
	got := relayArgCollisions(tools)
	if len(got) != 2 || got[0] != "relay_komodo.level" || got[1] != "relay_sonarr.payload_json" {
		t.Errorf("relayArgCollisions = %v, want [relay_komodo.level relay_sonarr.payload_json]", got)
	}
	if got := relayArgCollisions(buildRelayTools(parseSpecJSON(mustRead(t, filepath.Join(repoRoot(t), "relay-openapi.json")), "relay"))); len(got) != 0 {
		t.Errorf("committed relay spec has colliding args %v", got)
	}
}

func mustRead(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestBuildRelayTools_ExpectedSet(t *testing.T) {
	root := repoRoot(t)
	data, err := os.ReadFile(filepath.Join(root, "relay-openapi.json"))
	if err != nil {
		t.Skipf("relay-openapi.json not found: %v", err)
	}
	tools := buildRelayTools(parseSpecJSON(data, "relay"))
	got := make(map[string]bool, len(tools))
	for _, tl := range tools {
		got[tl.Name] = true
	}
	want := []string{
		"relay_argocd", "relay_backrest", "relay_bazarr", "relay_changedetection",
		"relay_forgejo", "relay_gatus", "relay_gitea", "relay_grafana",
		"relay_jellyfin", "relay_komodo", "relay_overseerr", "relay_paperless",
		"relay_prowlarr", "relay_proxmox", "relay_radarr", "relay_sonarr",
		"relay_unmanic", "relay_uptimekuma",
	}
	if len(tools) != len(want) {
		t.Errorf("got %d relay tools, want %d", len(tools), len(want))
	}
	for _, w := range want {
		if !got[w] {
			t.Errorf("missing relay tool %q", w)
		}
	}
}

func TestFormatBound(t *testing.T) {
	cases := map[float64]string{
		2592000: "2592000", // must not render as 2.592e+06
		3600:    "3600",
		1:       "1",
		0:       "0",
		0.5:     "0.5",
	}
	for in, want := range cases {
		if got := formatBound(in); got != want {
			t.Errorf("formatBound(%v) = %q, want %q", in, got, want)
		}
	}
}

func TestContentJSONDesc(t *testing.T) {
	// Widget POST: full object, widget templates, no merge-patch wording.
	wPost := contentJSONDesc(true, "POST")
	if !strings.Contains(wPost, "stat_list") {
		t.Errorf("widget POST desc missing widget templates: %s", wPost)
	}
	if strings.Contains(wPost, "Merge Patch") {
		t.Errorf("widget POST desc should not mention merge-patch: %s", wPost)
	}
	for _, activityOnly := range []string{"generic", "steps", "timeline"} {
		if strings.Contains(wPost, activityOnly) {
			t.Errorf("widget desc should not mention activity template %q: %s", activityOnly, wPost)
		}
	}
	// The 1.6 additions rode the spec for a release before this string caught up.
	for _, added := range []string{"trend", "countdown", "battery", "schedule", "flow", "heatmap"} {
		if !strings.Contains(wPost, added) {
			t.Errorf("widget desc missing template %q: %s", added, wPost)
		}
	}
	// Widgets have no image support - advertising the activity trio there is a
	// guaranteed rejected request.
	if strings.Contains(wPost, "image_") {
		t.Errorf("widget desc should not mention activity image fields: %s", wPost)
	}
	// Activity-only board/log fields must not leak into the widget description.
	if strings.Contains(wPost, "tiles") || strings.Contains(wPost, "log_backlog") {
		t.Errorf("widget desc should not mention activity board/log fields: %s", wPost)
	}
	// The parity tests check the clause variables, so each one has to reach the
	// finished description: one dropped from the concatenation would pass them
	// while the tools lose that template's shape.
	for i, clause := range []string{
		widgetTemplateEnumClause, widgetSharedFieldsClause, widgetProgressClause, widgetStatusClause,
		widgetGaugeClause, widgetStatListClause, widgetTrendClause, widgetCountdownClause,
		widgetBatteryClause, widgetScheduleClause, widgetFlowClause, widgetHeatmapClause,
		widgetGatedClause, widgetStyleClause,
	} {
		if !strings.Contains(wPost, clause) {
			t.Errorf("widget desc missing clause %d: %q", i, clause)
		}
	}
	// Widget PATCH: merge-patch wording present.
	if wPatch := contentJSONDesc(true, "PATCH"); !strings.Contains(wPatch, "Merge Patch") {
		t.Errorf("widget PATCH desc should mention merge-patch: %s", wPatch)
	}
	// Activity PATCH: activity templates + merge-patch.
	aPatch := contentJSONDesc(false, "PATCH")
	if !strings.Contains(aPatch, "countdown") || !strings.Contains(aPatch, "Merge Patch") {
		t.Errorf("activity PATCH desc wrong: %s", aPatch)
	}
	// The board/log/media/approval/checklist templates must be advertised in the
	// enum and documented; approval and checklist also have to point at the tool
	// that reads the outcome.
	if !strings.Contains(aPatch, "timeline|board|log|media|approval|checklist|code|queue)") {
		t.Errorf("activity desc missing board/log/media/approval/checklist/code/queue in template enum: %s", aPatch)
	}
	for _, doc := range []string{"board (tiles", "log (lines", "media (", "approval (a question card", "checklist (a short list", "code (a one-line code", "queue (1-8 rows", "wait_for_answer"} {
		if !strings.Contains(aPatch, doc) {
			t.Errorf("activity desc missing %q: %s", doc, aPatch)
		}
	}
	// Media fields are activity-only, and the widget description must not
	// advertise a player card widgets cannot render.
	for _, mediaOnly := range []string{"media_title", "playback_state", "controls"} {
		if strings.Contains(wPost, mediaOnly) {
			t.Errorf("widget desc should not mention activity media field %q: %s", mediaOnly, wPost)
		}
	}
	// The per-field sweep, in both directions, lives in
	// TestActivityContentFieldParity: it derives the names from the spec instead
	// of hand-listing them, and matches on word boundaries rather than
	// substrings.
}

// Every query parameter of the committed spec is either on a hand-written
// operation or explicitly ignored; a new one must fail generation, not vanish.
func TestUnhandledQueryParams(t *testing.T) {
	if dropped := unhandledQueryParams(apiSpec(t)); len(dropped) > 0 {
		t.Fatalf("unhandled query parameters: %v", dropped)
	}
	spec := &openAPISpec{Paths: map[string]pathItem{"/x": {"get": operation{
		OperationID: "listThings",
		Parameters:  []parameter{{Name: "cursor", In: "query"}, {Name: "id", In: "path"}},
	}}}}
	if got := unhandledQueryParams(spec); len(got) != 1 || got[0] != "listThings?cursor" {
		t.Fatalf("got %v, want [listThings?cursor]", got)
	}
}

// TestBuildAPITools_TargetParams: target is forwarded opaque (the server
// validates it), carries its fields as properties, and only update_activity
// (a merge patch) forwards an explicit null. Typed object params keep their
// struct and gain properties too.
func TestBuildAPITools_TargetParams(t *testing.T) {
	byName := make(map[string]toolDef)
	for _, tl := range buildAPITools(apiSpec(t)) {
		byName[tl.Name] = tl
	}
	param := func(tool, name string) paramDef {
		t.Helper()
		for _, p := range byName[tool].Params {
			if p.Name == name {
				return p
			}
		}
		t.Fatalf("%s has no %s param", tool, name)
		return paramDef{}
	}
	for _, tool := range []string{"create_activity", "update_activity", "create_notification", "create_scheduled_notification"} {
		p := param(tool, "target")
		if p.MCPType != "Object" || !p.Opaque || p.GoType != "json.RawMessage" {
			t.Errorf("%s target = %+v, want an opaque object", tool, p)
		}
		if p.Nullable != (tool == "update_activity") {
			t.Errorf("%s target nullable = %v", tool, p.Nullable)
		}
		if p.Nullable && (!strings.Contains(p.Desc, "clear_target: true to clear") || strings.Contains(p.Desc, "null to clear")) {
			t.Errorf("%s target description %q, want clear_target named instead of null", tool, p.Desc)
		}
		for _, field := range []string{"groups", "tags", "members"} {
			if _, ok := p.Props[field]; !ok {
				t.Errorf("%s target props %v miss %s", tool, p.Props, field)
			}
		}
	}
	if m := param("create_notification", "media"); m.Opaque || m.Nullable || m.GoType != "*client.MediaAttachment" || m.Props["url"] == nil {
		t.Errorf("media = %+v, want the typed struct with its properties", m)
	}
}

// The mute operations become tools with their own descriptions, and a
// description override for an operation the spec no longer has fails here
// instead of silently falling back to nothing.
func TestBuildAPITools_MuteTools(t *testing.T) {
	spec := apiSpec(t)
	ops := map[string]bool{}
	for _, item := range spec.Paths {
		for _, op := range item {
			ops[op.OperationID] = true
		}
	}
	for id := range toolDescriptions {
		if !ops[id] {
			t.Errorf("toolDescriptions has %s, which openapi.yaml does not", id)
		}
	}
	byName := map[string]toolDef{}
	for _, tl := range buildAPITools(spec) {
		byName[tl.Name] = tl
	}
	for name, want := range map[string]struct{ op, method, path string }{
		"list_mutes":  {"listMutes", "GET", "/app/mutes"},
		"create_mute": {"createMute", "POST", "/app/mutes"},
		"delete_mute": {"deleteMute", "DELETE", "/app/mutes/{mute_id}"},
	} {
		tl, ok := byName[name]
		if !ok {
			t.Errorf("%s is not generated", name)
			continue
		}
		if tl.Method != want.method || tl.Path != want.path || tl.Description != toolDescriptions[want.op] {
			t.Errorf("%s = %s %s %q, want %s %s with its override", name, tl.Method, tl.Path, tl.Description, want.method, want.path)
		}
	}
	params := map[string]paramDef{}
	for _, p := range byName["create_mute"].Params {
		params[p.Name] = p
	}
	for _, name := range []string{"target", "applies_to"} {
		if p := params[name]; p.MCPType != "String" || !p.Required {
			t.Errorf("create_mute %s = %+v, want a required string", name, p)
		}
	}
	if p := params["schedule"]; p.MCPType != "Object" || !p.Opaque || p.Props["time_zone"] == nil {
		t.Errorf("create_mute schedule = %+v, want an opaque object with its properties", p)
	}
	for _, name := range []string{"label", "mode", "until"} {
		if p := params[name]; p.MCPType != "String" || p.Required {
			t.Errorf("create_mute %s = %+v, want an optional string", name, p)
		}
	}
}

// The acknowledged-alert, encryption and snooze fields of a notification send
// reach the client struct once the spec carries them: acknowledge as an
// opaque object, tags as a string array, snooze as an integer array,
// callback_url and encrypted as strings.
func TestBuildAPITools_NotificationAckParams(t *testing.T) {
	spec := &openAPISpec{Paths: map[string]pathItem{"/notifications": {"post": operation{
		OperationID: "createNotification",
		RequestBody: &requestBody{Required: true, Content: map[string]mediaTypeObject{"application/json": {Schema: schemaObj{
			Required: []string{"title"},
			Properties: map[string]schemaObj{
				"title":        {Type: "string"},
				"acknowledge":  {Ref: "#/components/schemas/NotificationAcknowledge"},
				"tags":         {Type: []any{"array", "null"}, Items: &schemaObj{Type: "string"}},
				"callback_url": {Type: "string"},
				"encrypted":    {Type: "string"},
				"snooze":       {Type: []any{"array", "null"}, Items: &schemaObj{Type: "integer"}},
				"weights":      {Type: "array", Items: &schemaObj{Type: "number"}},
			},
		}}}},
	}}}}
	spec.Components.Schemas = map[string]schemaObj{"NotificationAcknowledge": {Type: "object", Properties: map[string]schemaObj{
		"repeat_seconds": {Type: "integer"},
		"expire_seconds": {Type: "integer"},
		"action_title":   {Type: "string"},
	}}}
	tools := buildAPITools(spec)
	if len(tools) != 1 {
		t.Fatalf("got %d tools", len(tools))
	}
	params := map[string]paramDef{}
	for _, p := range tools[0].Params {
		params[p.Name] = p
	}
	if p := params["acknowledge"]; p.MCPType != "Object" || !p.Opaque || p.GoType != "json.RawMessage" || p.Props["repeat_seconds"] == nil {
		t.Errorf("acknowledge = %+v, want an opaque object with its properties", p)
	}
	// The tool drops {}, which the API would take as all defaults, so the
	// model has to be told.
	if d := params["acknowledge"].Desc; !strings.Contains(d, "An empty object is ignored") {
		t.Errorf("acknowledge description %q does not say an empty object is ignored", d)
	}
	if p := params["tags"]; p.MCPType != "Array" || p.GoType != "[]string" || p.ItemsType != "string" {
		t.Errorf("tags = %+v, want a string array", p)
	}
	if p := params["snooze"]; p.MCPType != "Array" || p.GoType != "[]int" || p.ItemsType != "integer" {
		t.Errorf("snooze = %+v, want an integer array", p)
	}
	if _, ok := params["weights"]; ok {
		t.Error("a number array became a param; only string and integer arrays have a client type")
	}
	out := string(renderTemplate(apiToolsTemplate, tools))
	for _, want := range []string{
		"input.Acknowledge = json.RawMessage(buf)",
		`mcp.Items(map[string]any{"type": "string"})`,
		"input.Tags = parsed",
		`mcp.Items(map[string]any{"type": "integer"})`,
		"input.Snooze = parsed",
		"input.CallbackURL = v",
		"input.Encrypted = v",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("generated code lacks %q", want)
		}
	}
}

// An array of objects shows the model each item's fields, their length caps
// and the ones every item needs, opaque or not; a primitive array keeps its
// bare item type.
func TestBuildAPITools_ObjectArrayItems(t *testing.T) {
	descMax := 256
	spec := &openAPISpec{Paths: map[string]pathItem{"/notifications": {"post": operation{
		OperationID: "createNotification",
		RequestBody: &requestBody{Required: true, Content: map[string]mediaTypeObject{"application/json": {Schema: schemaObj{
			Properties: map[string]schemaObj{
				"actions": {Type: []any{"array", "null"}, Items: &schemaObj{Ref: "#/components/schemas/NotificationAction"}},
				"tags":    {Type: "array", Items: &schemaObj{Type: "string"}},
			},
		}}}},
	}}}}
	spec.Components.Schemas = map[string]schemaObj{"NotificationAction": {
		Type:     "object",
		Required: []string{"id", "title"},
		Properties: map[string]schemaObj{
			"id":          {Type: "string"},
			"title":       {Type: "string"},
			"description": {Type: "string", MaxLength: &descMax, Desc: "One line under the title"},
		},
	}}
	tools := buildAPITools(spec)
	params := map[string]paramDef{}
	for _, p := range tools[0].Params {
		params[p.Name] = p
	}
	a := params["actions"]
	if a.MCPType != "Array" || !a.Opaque || a.ItemsType != "object" || a.Items["type"] != "object" {
		t.Fatalf("actions = %+v, want an opaque array of objects", a)
	}
	props, _ := a.Items["properties"].(map[string]any)
	if d, _ := props["description"].(map[string]any); d["maxLength"] != 256 || d["description"] != "One line under the title" {
		t.Errorf("actions[].description = %v, want its description and maxLength 256", props["description"])
	}
	if req, _ := a.Items["required"].([]string); !slices.Equal(req, []string{"id", "title"}) {
		t.Errorf("actions items required = %v, want [id title]", a.Items["required"])
	}
	if p := params["tags"]; p.Items != nil {
		t.Errorf("tags items = %v, want none past the item type", p.Items)
	}
	out := string(renderTemplate(apiToolsTemplate, tools))
	for _, want := range []string{
		`"maxLength": 256`,
		`"required": []string{"id", "title"}, "type": "object"}),`,
		`mcp.Items(map[string]any{"type": "string"})`,
		"input.Actions = json.RawMessage(buf)",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("generated code lacks %q", want)
		}
	}
}

func TestGoLiteral(t *testing.T) {
	got := goLiteral(map[string]any{"b": 2, "a": map[string]any{"type": "array", "enum": []string{"x", "y"}}})
	want := `map[string]any{"a": map[string]any{"enum": []string{"x", "y"}, "type": "array"}, "b": 2}`
	if got != want {
		t.Errorf("goLiteral = %s, want %s", got, want)
	}
}

// A content_json tool's handler reads its array params too (the branch once
// read only strings, numbers and booleans, and dropped the rest), and a
// param it cannot read stops generation instead of being advertised.
func TestContentJSONToolParams(t *testing.T) {
	spec := func(required ...string) *openAPISpec {
		s := &openAPISpec{Paths: map[string]pathItem{"/things/{slug}": {"patch": operation{
			OperationID: "updateThing",
			RequestBody: &requestBody{Required: true, Content: map[string]mediaTypeObject{"application/merge-patch+json": {Schema: schemaObj{
				Required: required,
				Properties: map[string]schemaObj{
					"content": {Type: "object", Properties: map[string]schemaObj{"x": {Type: "string"}}},
					"items":   {Type: "array", Items: &schemaObj{Ref: "#/components/schemas/Thing"}},
					"prio":    {Type: "integer"},
				},
			}}}},
		}}}}
		s.Components.Schemas = map[string]schemaObj{"Thing": {Type: "object", Properties: map[string]schemaObj{"id": {Type: "string"}}}}
		return s
	}
	out := string(renderTemplate(apiToolsTemplate, buildAPITools(spec())))
	handler := out[strings.Index(out, "func handleUpdateThing("):]
	if !strings.Contains(handler, "input.Items = parsed") {
		t.Errorf("the content_json handler does not read the items array:\n%s", handler)
	}
	defer func() {
		if r := recover(); r == nil || !strings.Contains(fmt.Sprint(r), `required Number param "prio"`) {
			t.Errorf("a required number on a content_json tool: recovered %v, want a panic naming it", r)
		}
	}()
	buildAPITools(spec("prio"))
}
