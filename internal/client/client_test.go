package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mac-lucky/pushward-mcp/internal/e2e"
)

// ---- Base.DoJSON tests ----

func TestDoJSON_Success200(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`{"id":1,"name":"test"}`))
	}))
	defer srv.Close()

	b := NewBase(srv.URL, "test-token")
	raw, code, err := b.DoJSON(context.Background(), http.MethodGet, "/test", nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if code != 200 {
		t.Fatalf("expected status 200, got %d", code)
	}
	if string(raw) != `{"id":1,"name":"test"}` {
		t.Fatalf("unexpected body: %s", raw)
	}
}

func TestDoJSON_Success204EmptyBody(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	b := NewBase(srv.URL, "test-token")
	raw, code, err := b.DoJSON(context.Background(), http.MethodDelete, "/test", nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if code != 204 {
		t.Fatalf("expected status 204, got %d", code)
	}
	if string(raw) != `{}` {
		t.Fatalf("expected empty JSON object, got: %s", raw)
	}
}

func TestDoJSON_AuthHeader(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		if auth != "Bearer my-secret-token" {
			t.Errorf("expected 'Bearer my-secret-token', got %q", auth)
		}
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`{}`))
	}))
	defer srv.Close()

	b := NewBase(srv.URL, "my-secret-token")
	_, _, err := b.DoJSON(context.Background(), http.MethodGet, "/test", nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestDoJSON_ContentTypeOnPost(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ct := r.Header.Get("Content-Type")
		if ct != "application/json" {
			t.Errorf("expected Content-Type 'application/json', got %q", ct)
		}
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`{}`))
	}))
	defer srv.Close()

	b := NewBase(srv.URL, "tok")
	_, _, err := b.DoJSON(context.Background(), http.MethodPost, "/test", map[string]string{"key": "val"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestDoJSON_NoContentTypeOnGetWithoutBody(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ct := r.Header.Get("Content-Type")
		if ct != "" {
			t.Errorf("expected no Content-Type header for GET without body, got %q", ct)
		}
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`{}`))
	}))
	defer srv.Close()

	b := NewBase(srv.URL, "tok")
	_, _, err := b.DoJSON(context.Background(), http.MethodGet, "/test", nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestDoJSON_ErrorResponses(t *testing.T) {
	tests := []struct {
		name       string
		statusCode int
		body       string
		wantInErr  string
	}{
		{
			name:       "400 bad request",
			statusCode: http.StatusBadRequest,
			body:       `{"error":"bad request"}`,
			wantInErr:  "returned 400",
		},
		{
			name:       "404 not found",
			statusCode: http.StatusNotFound,
			body:       `{"error":"not found"}`,
			wantInErr:  "returned 404",
		},
		{
			name:       "500 internal server error",
			statusCode: http.StatusInternalServerError,
			body:       `{"error":"server error"}`,
			wantInErr:  "returned 500",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tt.statusCode)
				w.Write([]byte(tt.body))
			}))
			defer srv.Close()

			b := NewBase(srv.URL, "tok")
			_, code, err := b.DoJSON(context.Background(), http.MethodGet, "/test", nil)
			if err == nil {
				t.Fatal("expected error, got nil")
			}
			if code != tt.statusCode {
				t.Errorf("expected status %d, got %d", tt.statusCode, code)
			}
			if !strings.Contains(err.Error(), tt.wantInErr) {
				t.Errorf("error %q should contain %q", err.Error(), tt.wantInErr)
			}
			if !strings.Contains(err.Error(), tt.body) {
				t.Errorf("error %q should contain body snippet %q", err.Error(), tt.body)
			}
		})
	}
}

func TestDoJSON_ErrorBodyTruncation(t *testing.T) {
	longBody := strings.Repeat("x", 600)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		w.Write([]byte(longBody))
	}))
	defer srv.Close()

	b := NewBase(srv.URL, "tok")
	_, _, err := b.DoJSON(context.Background(), http.MethodGet, "/test", nil)
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	errMsg := err.Error()
	// The snippet is truncated to 500 chars + "..."
	if !strings.HasSuffix(errMsg, "...") {
		t.Errorf("expected error message to end with '...', got: %s", errMsg)
	}
	// Should not contain the full 600-char body
	if strings.Contains(errMsg, longBody) {
		t.Error("error message should have truncated the body")
	}
}

func TestDoJSON_ResponseBodyOverCapErrors(t *testing.T) {
	// A success body larger than the cap would be truncated mid-JSON, so DoJSON
	// must return an error rather than hand back corrupt, unparseable data.
	bigBody := strings.Repeat("a", 2<<20) // 2MB > 1MB cap
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(bigBody))
	}))
	defer srv.Close()

	b := NewBase(srv.URL, "tok")
	raw, status, err := b.DoJSON(context.Background(), http.MethodGet, "/test", nil)
	if err == nil {
		t.Fatalf("expected an error for an over-cap response, got nil (raw=%d bytes)", len(raw))
	}
	if !strings.Contains(err.Error(), "exceeds") {
		t.Errorf("expected error to mention the cap, got: %v", err)
	}
	if status != http.StatusOK {
		t.Errorf("expected status 200 to be reported, got %d", status)
	}
	if raw != nil {
		t.Errorf("expected nil body on over-cap error, got %d bytes", len(raw))
	}
}

func TestDoJSON_ResponseBodyAtCapSucceeds(t *testing.T) {
	// A body of *exactly* maxRespBytes (1MB) must be returned intact - this pins
	// the `len > maxRespBytes` boundary so an off-by-one regression to `>=`
	// (which would wrongly reject a legitimate 1MB body) is caught.
	const cap = 1 << 20
	body := `{"k":"` + strings.Repeat("a", cap-8) + `"}` // 6 + (cap-8) + 2 == cap
	if len(body) != cap {
		t.Fatalf("test body is %d bytes, want exactly %d; adjust padding", len(body), cap)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(body))
	}))
	defer srv.Close()

	b := NewBase(srv.URL, "tok")
	raw, _, err := b.DoJSON(context.Background(), http.MethodGet, "/test", nil)
	if err != nil {
		t.Fatalf("unexpected error for at-cap body: %v", err)
	}
	if len(raw) != cap {
		t.Errorf("expected full %d-byte body, got %d", cap, len(raw))
	}
}

func TestDoJSON_RequestBodySentCorrectly(t *testing.T) {
	type payload struct {
		Name  string `json:"name"`
		Value int    `json:"value"`
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var p payload
		if err := json.Unmarshal(body, &p); err != nil {
			t.Errorf("failed to unmarshal request body: %v", err)
		}
		if p.Name != "test" || p.Value != 42 {
			t.Errorf("unexpected body: %+v", p)
		}
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`{}`))
	}))
	defer srv.Close()

	b := NewBase(srv.URL, "tok")
	_, _, err := b.DoJSON(context.Background(), http.MethodPost, "/test", payload{Name: "test", Value: 42})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

// ---- ValidateSlug tests ----

func TestValidateSlug(t *testing.T) {
	tests := []struct {
		slug    string
		wantErr bool
	}{
		// valid
		{"my-activity", false},
		{"a", false},
		{"Activity_1", false},
		{"a1-b2_c3", false},
		{strings.Repeat("a", 128), false},

		// invalid: empty
		{"", true},
		// invalid: starts with non-alphanumeric
		{"-starts-with-dash", true},
		{"_starts-with-underscore", true},
		// invalid: contains disallowed characters
		{"has space", true},
		{"has/slash", true},
		{"has..dots", true},
		{"slug@special", true},
		// invalid: too long (129 chars)
		{strings.Repeat("a", 129), true},
	}

	for _, tt := range tests {
		t.Run(tt.slug, func(t *testing.T) {
			err := ValidateSlug(tt.slug)
			if (err != nil) != tt.wantErr {
				t.Errorf("ValidateSlug(%q) error = %v, wantErr %v", tt.slug, err, tt.wantErr)
			}
		})
	}
}

// ---- APIClient tests ----

func TestAPIClient_CreateActivity(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("expected POST, got %s", r.Method)
		}
		if r.URL.Path != "/activities" {
			t.Errorf("expected path /activities, got %s", r.URL.Path)
		}

		body, _ := io.ReadAll(r.Body)
		var input CreateActivityInput
		if err := json.Unmarshal(body, &input); err != nil {
			t.Fatalf("failed to unmarshal: %v", err)
		}
		if input.Slug != "my-app" || input.Name != "My App" {
			t.Errorf("unexpected input: %+v", input)
		}

		w.WriteHeader(http.StatusCreated)
		w.Write([]byte(`{"slug":"my-app","name":"My App"}`))
	}))
	defer srv.Close()

	c := NewAPIClient(srv.URL, "tok")
	raw, err := c.CreateActivity(context.Background(), CreateActivityInput{
		Slug: "my-app",
		Name: "My App",
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(string(raw), "my-app") {
		t.Errorf("response should contain slug: %s", raw)
	}
}

func TestAPIClient_GetActivity(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Errorf("expected GET, got %s", r.Method)
		}
		if r.URL.Path != "/activities/test-slug" {
			t.Errorf("expected path /activities/test-slug, got %s", r.URL.Path)
		}
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`{"slug":"test-slug"}`))
	}))
	defer srv.Close()

	c := NewAPIClient(srv.URL, "tok")
	raw, _, err := c.GetActivity(context.Background(), "test-slug")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(string(raw), "test-slug") {
		t.Errorf("response should contain slug: %s", raw)
	}
}

func TestAPIClient_GetActivity_InvalidSlug(t *testing.T) {
	c := NewAPIClient("http://unused", "tok")
	_, _, err := c.GetActivity(context.Background(), "bad/slug")
	if err == nil {
		t.Fatal("expected error for invalid slug")
	}
	if !strings.Contains(err.Error(), "invalid slug") {
		t.Errorf("error should mention invalid slug: %v", err)
	}
}

func TestAPIClient_UpdateActivity(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPatch {
			t.Errorf("expected PATCH, got %s", r.Method)
		}
		if r.URL.Path != "/activities/my-slug" {
			t.Errorf("expected path /activities/my-slug, got %s", r.URL.Path)
		}

		body, _ := io.ReadAll(r.Body)
		var input UpdateActivityInput
		if err := json.Unmarshal(body, &input); err != nil {
			t.Fatalf("failed to unmarshal: %v", err)
		}
		if input.State != "active" {
			t.Errorf("expected state 'active', got %q", input.State)
		}

		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`{"slug":"my-slug","state":"active"}`))
	}))
	defer srv.Close()

	c := NewAPIClient(srv.URL, "tok")
	raw, err := c.UpdateActivity(context.Background(), "my-slug", UpdateActivityInput{
		State:   "active",
		Content: json.RawMessage(`{"title":"Hello"}`),
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(string(raw), "active") {
		t.Errorf("response should contain state: %s", raw)
	}
}

func TestAPIClient_UpdateActivity_InvalidSlug(t *testing.T) {
	c := NewAPIClient("http://unused", "tok")
	_, err := c.UpdateActivity(context.Background(), "", UpdateActivityInput{State: "active"})
	if err == nil {
		t.Fatal("expected error for empty slug")
	}
}

// Confirms the merge-patch contract: an empty State must not appear on the
// wire so the server inherits the stored state rather than seeing "state":"".
func TestAPIClient_UpdateActivity_OmitsEmptyState(t *testing.T) {
	var wire map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(body, &wire); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`{}`))
	}))
	defer srv.Close()

	c := NewAPIClient(srv.URL, "tok")
	_, err := c.UpdateActivity(context.Background(), "my-slug", UpdateActivityInput{
		Content: json.RawMessage(`{"progress":0.5}`),
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if _, ok := wire["state"]; ok {
		t.Errorf("state should be omitted when empty, got wire=%v", wire)
	}
}

func TestAPIClient_DeleteActivity(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodDelete {
			t.Errorf("expected DELETE, got %s", r.Method)
		}
		if r.URL.Path != "/activities/rm-me" {
			t.Errorf("expected path /activities/rm-me, got %s", r.URL.Path)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	c := NewAPIClient(srv.URL, "tok")
	err := c.DeleteActivity(context.Background(), "rm-me")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestAPIClient_DeleteActivity_InvalidSlug(t *testing.T) {
	c := NewAPIClient("http://unused", "tok")
	err := c.DeleteActivity(context.Background(), "bad slug")
	if err == nil {
		t.Fatal("expected error for invalid slug")
	}
}

func TestAPIClient_CreateNotification(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("expected POST, got %s", r.Method)
		}
		if r.URL.Path != "/notifications" {
			t.Errorf("expected path /notifications, got %s", r.URL.Path)
		}

		body, _ := io.ReadAll(r.Body)
		var input CreateNotificationInput
		if err := json.Unmarshal(body, &input); err != nil {
			t.Fatalf("failed to unmarshal: %v", err)
		}
		if input.Title != "Test" || input.Body != "Hello" {
			t.Errorf("unexpected input: %+v", input)
		}
		if input.Push == nil || !*input.Push {
			t.Error("expected push to be true")
		}

		w.WriteHeader(http.StatusCreated)
		w.Write([]byte(`{"id":"notif-1"}`))
	}))
	defer srv.Close()

	c := NewAPIClient(srv.URL, "tok")
	push := true
	raw, err := c.CreateNotification(context.Background(), CreateNotificationInput{
		Title: "Test",
		Body:  "Hello",
		Push:  &push,
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(string(raw), "notif-1") {
		t.Errorf("response should contain notif id: %s", raw)
	}
}

// TestAPIClient_CreateNotification_PushOmitted verifies that a nil Push pointer
// omits the "push" key entirely, so the server-side default (true) applies
// instead of the request forcing push=false.
func TestAPIClient_CreateNotification_PushOmitted(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var raw map[string]json.RawMessage
		if err := json.Unmarshal(body, &raw); err != nil {
			t.Fatalf("failed to unmarshal: %v", err)
		}
		if _, present := raw["push"]; present {
			t.Errorf("expected no \"push\" key when Push is nil, got body: %s", body)
		}
		w.WriteHeader(http.StatusCreated)
		w.Write([]byte(`{"id":"notif-2"}`))
	}))
	defer srv.Close()

	c := NewAPIClient(srv.URL, "tok")
	if _, err := c.CreateNotification(context.Background(), CreateNotificationInput{
		Title: "Test",
		Body:  "Hello",
	}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestAPIClient_SendEmail(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("expected POST, got %s", r.Method)
		}
		if r.URL.Path != "/emails" {
			t.Errorf("expected path /emails, got %s", r.URL.Path)
		}

		body, _ := io.ReadAll(r.Body)
		var raw map[string]json.RawMessage
		if err := json.Unmarshal(body, &raw); err != nil {
			t.Fatalf("failed to unmarshal: %v", err)
		}
		var input SendEmailInput
		if err := json.Unmarshal(body, &input); err != nil {
			t.Fatalf("failed to unmarshal into SendEmailInput: %v", err)
		}
		if input.To != "user@example.com" || input.Subject != "Hi" || input.TextBody != "Hello" {
			t.Errorf("unexpected input: %+v", input)
		}
		// html_body is empty here; omitempty must drop the key entirely so the
		// server treats it as text-only rather than receiving an empty HTML body.
		if _, present := raw["html_body"]; present {
			t.Errorf("expected no \"html_body\" key when HTMLBody is empty, got body: %s", body)
		}

		w.WriteHeader(http.StatusCreated)
		w.Write([]byte(`{"id":1,"to":"user@example.com","subject":"Hi","status":"sent","delivery":"all","created_at":"2026-06-07T00:00:00Z"}`))
	}))
	defer srv.Close()

	c := NewAPIClient(srv.URL, "tok")
	raw, err := c.SendEmail(context.Background(), SendEmailInput{
		To:       "user@example.com",
		Subject:  "Hi",
		TextBody: "Hello",
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(string(raw), `"status":"sent"`) {
		t.Errorf("response should pass through the email log: %s", raw)
	}
}

// TestAPIClient_SendEmail_HTMLBody covers the omitempty path's complement: when
// HTMLBody is set it must be serialized and present on the wire (the sibling test
// only asserts its absence).
func TestAPIClient_SendEmail_HTMLBody(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		// Decode into the value (not raw bytes): json.Marshal HTML-escapes < and >
		// to </> on the wire, which the server's parser decodes back - so
		// assert the decoded value the server actually receives, not the escaping.
		var raw map[string]any
		if err := json.Unmarshal(body, &raw); err != nil {
			t.Fatalf("failed to unmarshal: %v", err)
		}
		got, present := raw["html_body"]
		if !present {
			t.Errorf("expected html_body key to be present when HTMLBody is set, got body: %s", body)
		} else if got != "<p>hi</p>" {
			t.Errorf("unexpected html_body value: %v", got)
		}
		w.WriteHeader(http.StatusCreated)
		w.Write([]byte(`{"id":1,"status":"sent"}`))
	}))
	defer srv.Close()

	c := NewAPIClient(srv.URL, "tok")
	if _, err := c.SendEmail(context.Background(), SendEmailInput{
		To:       "user@example.com",
		Subject:  "Hi",
		HTMLBody: "<p>hi</p>",
	}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestAPIClient_ListAllActivities_SinglePage(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Errorf("expected GET, got %s", r.Method)
		}
		if r.URL.Path != "/activities" {
			t.Errorf("expected path /activities, got %s", r.URL.Path)
		}
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`{"items":[{"slug":"a"},{"slug":"b"}],"has_more":false}`))
	}))
	defer srv.Close()

	c := NewAPIClient(srv.URL, "tok")
	raw, err := c.ListAllActivities(context.Background())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	// Result should be a flat array of items.
	var activities []map[string]any
	if err := json.Unmarshal(raw, &activities); err != nil {
		t.Fatalf("result is not a JSON array: %v (%s)", err, raw)
	}
	if len(activities) != 2 {
		t.Fatalf("expected 2 items, got %d", len(activities))
	}
	if activities[0]["slug"] != "a" || activities[1]["slug"] != "b" {
		t.Errorf("unexpected items: %v", activities)
	}
}

func TestAPIClient_ListAllActivities_MultiPage(t *testing.T) {
	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		after := r.URL.Query().Get("after")
		w.WriteHeader(http.StatusOK)
		switch after {
		case "":
			w.Write([]byte(`{"items":[{"slug":"a"},{"slug":"b"}],"next_cursor":"c1","has_more":true}`))
		case "c1":
			w.Write([]byte(`{"items":[{"slug":"c"}],"has_more":false}`))
		default:
			t.Errorf("unexpected cursor: %q", after)
		}
	}))
	defer srv.Close()

	c := NewAPIClient(srv.URL, "tok")
	raw, err := c.ListAllActivities(context.Background())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if calls != 2 {
		t.Errorf("expected 2 page fetches, got %d", calls)
	}
	var activities []map[string]any
	if err := json.Unmarshal(raw, &activities); err != nil {
		t.Fatalf("result is not a JSON array: %v", err)
	}
	if len(activities) != 3 {
		t.Fatalf("expected 3 items across pages, got %d", len(activities))
	}
}

func TestAPIClient_ListAllActivities_TruncatedAtCap(t *testing.T) {
	// Server always reports has_more=true with a fresh cursor - ListAllActivities
	// must stop at the page cap and return ErrListActivitiesTruncated.
	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.WriteHeader(http.StatusOK)
		fmt.Fprintf(w, `{"items":[{"slug":"a%d"}],"next_cursor":"c%d","has_more":true}`, calls, calls)
	}))
	defer srv.Close()

	c := NewAPIClient(srv.URL, "tok")
	raw, err := c.ListAllActivities(context.Background())
	if !errors.Is(err, ErrListActivitiesTruncated) {
		t.Fatalf("expected ErrListActivitiesTruncated, got %v", err)
	}
	if calls != maxListActivitiesPages {
		t.Errorf("expected %d fetches, got %d", maxListActivitiesPages, calls)
	}
	var activities []map[string]any
	if jerr := json.Unmarshal(raw, &activities); jerr != nil {
		t.Fatalf("partial result is not valid JSON: %v", jerr)
	}
	if len(activities) != maxListActivitiesPages {
		t.Errorf("expected %d items in truncated result, got %d", maxListActivitiesPages, len(activities))
	}
}

func TestAPIClient_ListAllActivities_MoreButNoCursor(t *testing.T) {
	// Server reports has_more=true but gives no next_cursor - we cannot fetch the
	// rest, so the result must be flagged as truncated rather than silently
	// treated as complete.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`{"items":[{"slug":"a"}],"next_cursor":"","has_more":true}`))
	}))
	defer srv.Close()

	c := NewAPIClient(srv.URL, "tok")
	raw, err := c.ListAllActivities(context.Background())
	if !errors.Is(err, ErrListActivitiesTruncated) {
		t.Fatalf("expected ErrListActivitiesTruncated, got %v", err)
	}
	var activities []map[string]any
	if jerr := json.Unmarshal(raw, &activities); jerr != nil {
		t.Fatalf("partial result is not valid JSON: %v", jerr)
	}
	if len(activities) != 1 {
		t.Errorf("expected the single fetched item, got %d", len(activities))
	}
}

func TestExtractErrorMessage_TitleOnly(t *testing.T) {
	// A Problem body with a title but no detail and no code should surface the
	// title (and no "[]" code tag).
	body := []byte(`{"title":"Not Found","status":404}`)
	got := extractErrorMessage(body)
	if got != "Not Found" {
		t.Errorf("expected title-only message %q, got %q", "Not Found", got)
	}
}

func TestExtractErrorMessage_ProblemBody(t *testing.T) {
	body := []byte(`{"type":"about:blank","title":"Bad Request","status":400,"detail":"Activity slug must be unique.","code":"activity.slug.invalid"}`)
	got := extractErrorMessage(body)
	if !strings.Contains(got, "[activity.slug.invalid]") {
		t.Errorf("expected code tag in message, got %q", got)
	}
	if !strings.Contains(got, "Activity slug must be unique.") {
		t.Errorf("expected detail in message, got %q", got)
	}
}

func TestExtractErrorMessage_RetryAfter(t *testing.T) {
	body := []byte(`{"title":"Too Many Requests","status":429,"detail":"slow down","code":"rate.limited","retry_after_ms":3000}`)
	got := extractErrorMessage(body)
	if !strings.Contains(got, "retry_after_ms=3000") {
		t.Errorf("expected retry_after_ms hint, got %q", got)
	}
}

func TestExtractErrorMessage_Fallback(t *testing.T) {
	// Unparseable body falls back to the raw snippet.
	body := []byte(`not json at all`)
	got := extractErrorMessage(body)
	if got != "not json at all" {
		t.Errorf("expected raw body, got %q", got)
	}
}

// ---- RelayClient tests ----

func TestRelayClient_PostWebhook(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("expected POST, got %s", r.Method)
		}
		if r.URL.Path != "/github-actions" {
			t.Errorf("expected path /github-actions, got %s", r.URL.Path)
		}
		auth := r.Header.Get("Authorization")
		if auth != "Bearer relay-tok" {
			t.Errorf("expected 'Bearer relay-tok', got %q", auth)
		}

		body, _ := io.ReadAll(r.Body)
		var payload map[string]any
		if err := json.Unmarshal(body, &payload); err != nil {
			t.Fatalf("failed to unmarshal: %v", err)
		}
		if payload["event"] != "push" {
			t.Errorf("unexpected event: %v", payload["event"])
		}

		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	c := NewRelayClient(srv.URL, "relay-tok")
	raw, err := c.PostWebhook(context.Background(), "github-actions", map[string]string{"event": "push"}, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(string(raw), "true") {
		t.Errorf("unexpected response: %s", raw)
	}
}

func TestRelayClient_PostWebhook_ServerError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
		w.Write([]byte(`{"error":"upstream down"}`))
	}))
	defer srv.Close()

	c := NewRelayClient(srv.URL, "tok")
	_, err := c.PostWebhook(context.Background(), "sabnzbd", map[string]string{}, nil)
	if err == nil {
		t.Fatal("expected error for 502 response")
	}
	if !strings.Contains(err.Error(), "502") {
		t.Errorf("error should contain status code: %v", err)
	}
}

// captureWire runs one client call against a stub server and returns the raw request
// body. Decoding into the Input struct instead would hide a dropped or misnamed field.
func captureWire(t *testing.T, send func(c *APIClient)) map[string]any {
	t.Helper()
	var wire map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(body, &wire); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()
	send(NewAPIClient(srv.URL, "tok"))
	return wire
}

// 0 means "remove from the Lock Screen the moment it ends". omitempty on a *float64
// keeps a pointer-to-zero on the wire; a value-typed field would drop it and silently
// mean "use the default" instead.
func TestAPIClient_CreateActivity_SendsZeroDismissalTTL(t *testing.T) {
	zero := 0.0
	wire := captureWire(t, func(c *APIClient) {
		if _, err := c.CreateActivity(context.Background(), CreateActivityInput{
			Slug: "my-slug", Name: "My", DismissalTTL: &zero,
		}); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	})
	got, ok := wire["dismissal_ttl"]
	if !ok {
		t.Fatalf("dismissal_ttl missing from create body, got wire=%v", wire)
	}
	if got != float64(0) {
		t.Errorf("dismissal_ttl = %v, want 0", got)
	}
}

func TestAPIClient_CreateActivity_OmitsUnsetDismissalTTL(t *testing.T) {
	wire := captureWire(t, func(c *APIClient) {
		if _, err := c.CreateActivity(context.Background(), CreateActivityInput{
			Slug: "my-slug", Name: "My",
		}); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	})
	if _, ok := wire["dismissal_ttl"]; ok {
		t.Errorf("unset dismissal_ttl must stay off the wire so the server keeps its value, got wire=%v", wire)
	}
}

func TestAPIClient_UpdateActivity_SendsZeroDismissalTTL(t *testing.T) {
	zero := 0.0
	wire := captureWire(t, func(c *APIClient) {
		if _, err := c.UpdateActivity(context.Background(), "my-slug", UpdateActivityInput{
			State: "ended", Content: json.RawMessage(`{}`), DismissalTTL: &zero,
		}); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	})
	got, ok := wire["dismissal_ttl"]
	if !ok {
		t.Fatalf("dismissal_ttl missing from patch body, got wire=%v", wire)
	}
	if got != float64(0) {
		t.Errorf("dismissal_ttl = %v, want 0", got)
	}
}

func TestAPIClient_UpdateActivity_OmitsUnsetDismissalTTL(t *testing.T) {
	wire := captureWire(t, func(c *APIClient) {
		if _, err := c.UpdateActivity(context.Background(), "my-slug", UpdateActivityInput{
			Content: json.RawMessage(`{"progress":0.5}`),
		}); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	})
	if _, ok := wire["dismissal_ttl"]; ok {
		t.Errorf("unset dismissal_ttl must stay off the wire so the server keeps its value, got wire=%v", wire)
	}
}

func TestAnswerAndScheduledQueryParams(t *testing.T) {
	var got []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = append(got, r.URL.RequestURI())
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()
	api := NewAPIClient(srv.URL, "tok")
	ctx := context.Background()

	if _, err := api.ListScheduledNotifications(ctx, "sent", "c1", 10); err != nil {
		t.Fatal(err)
	}
	if _, err := api.ListScheduledNotifications(ctx, "", "", 0); err != nil {
		t.Fatal(err)
	}
	if _, _, err := api.GetNotificationAnswer(ctx, 42, 20); err != nil {
		t.Fatal(err)
	}
	if _, _, err := api.WaitActivity(ctx, "appr", 20); err != nil {
		t.Fatal(err)
	}
	if err := api.CancelScheduledNotification(ctx, "7", false); err != nil {
		t.Fatal(err)
	}
	if err := api.CancelScheduledNotification(ctx, "7", true); err != nil {
		t.Fatal(err)
	}
	want := []string{
		"/notifications/scheduled?cursor=c1&limit=10&status=sent",
		"/notifications/scheduled",
		"/notifications/answers/42?wait=20",
		"/activities/appr?wait=20",
		"/notifications/scheduled/7",
		"/notifications/scheduled/7?purge=true",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("requests =\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func TestAPIClient_E2ESealsNotificationText(t *testing.T) {
	var bodies []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var m map[string]any
		if err := json.NewDecoder(r.Body).Decode(&m); err != nil {
			t.Fatal(err)
		}
		bodies = append(bodies, m)
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()

	k, err := e2e.ParseKey("000102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f")
	if err != nil {
		t.Fatal(err)
	}
	api := NewAPIClient(srv.URL, "tok")
	api.SetE2EKey(k)
	ctx := context.Background()

	openOnTap := true
	if _, err := api.CreateNotification(ctx, CreateNotificationInput{
		Title: "Disk full", Subtitle: "db01", Body: "/var at 97%", URL: "https://grafana.example.com/d/1", Level: "critical",
		OpenURLOnTap: &openOnTap,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := api.CreateScheduledNotification(ctx, CreateScheduledNotificationInput{
		Title: "Standup", Body: "in 5 minutes", SendAt: "2030-01-01T09:00:00Z",
	}); err != nil {
		t.Fatal(err)
	}
	// An envelope the caller sealed itself goes out untouched.
	env := vectorEnvelope(t)
	if _, err := api.CreateNotification(ctx, CreateNotificationInput{Encrypted: env, Level: "passive"}); err != nil {
		t.Fatal(err)
	}
	if _, err := api.CreateNotification(ctx, CreateNotificationInput{Title: "T", Body: "B", URL: "javascript:alert(1)"}); err == nil {
		t.Error("a url the apps would drop must fail before sealing")
	}
	// Sealed, the server could not see the url is missing, so the client refuses.
	if _, err := api.CreateNotification(ctx, CreateNotificationInput{Title: "T", Body: "B", OpenURLOnTap: &openOnTap}); err == nil {
		t.Error("open_url_on_tap without url must fail before sealing")
	}
	if _, err := api.CreateScheduledNotification(ctx, CreateScheduledNotificationInput{Title: "T", Body: "B", SendAt: "2030-01-01T09:00:00Z", OpenURLOnTap: &openOnTap}); err == nil {
		t.Error("scheduled open_url_on_tap without url must fail before sealing")
	}

	if len(bodies) != 3 {
		t.Fatalf("got %d requests, want 3", len(bodies))
	}
	for i, m := range bodies[:2] {
		env, _ := m["encrypted"].(string)
		if !strings.HasPrefix(env, "pw1.767c0806.") {
			t.Errorf("request %d: encrypted = %q, want a pw1 envelope under kid 767c0806", i, env)
		}
		for _, f := range []string{"title", "subtitle", "body", "url"} {
			if _, ok := m[f]; ok {
				t.Errorf("request %d: %s sent in the clear: %v", i, f, m)
			}
		}
	}
	if bodies[0]["level"] != "critical" || bodies[0]["open_url_on_tap"] != true || bodies[1]["send_at"] != "2030-01-01T09:00:00Z" {
		t.Errorf("fields outside the envelope must stay: %v, %v", bodies[0], bodies[1])
	}
	if bodies[2]["encrypted"] != env || len(bodies[2]) != 2 {
		t.Errorf("caller envelope = %v, want it passed through as is", bodies[2])
	}
}

// vectorEnvelope is the first sealed envelope of the shared vectors.
func vectorEnvelope(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile("../e2e/testdata/vectors-v1.json")
	if err != nil {
		t.Fatal(err)
	}
	var v struct {
		Seal []struct {
			Envelope string `json:"envelope"`
		} `json:"seal"`
	}
	if err := json.Unmarshal(data, &v); err != nil || len(v.Seal) == 0 {
		t.Fatalf("vectors: %v", err)
	}
	return v.Seal[0].Envelope
}

// A caller's own envelope is checked with or without a key: one that is not
// an envelope, or that has readable text next to it, never leaves.
func TestAPIClient_PresealedEnvelopeChecks(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
	}))
	defer srv.Close()
	k, err := e2e.ParseKey("000102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f")
	if err != nil {
		t.Fatal(err)
	}
	keyed := NewAPIClient(srv.URL, "tok")
	keyed.SetE2EKey(k)
	env := vectorEnvelope(t)
	for _, api := range []*APIClient{keyed, NewAPIClient(srv.URL, "tok")} {
		for name, tc := range map[string]struct {
			in   CreateNotificationInput
			want string
		}{
			"not an envelope": {CreateNotificationInput{Encrypted: "pw1.sealed-elsewhere"}, "pw1 envelope"},
			"padded base64":   {CreateNotificationInput{Encrypted: env + "="}, "pw1 envelope"},
			"title next to":   {CreateNotificationInput{Encrypted: env, Title: "readable"}, "title is set next to encrypted"},
			"url next to":     {CreateNotificationInput{Encrypted: env, URL: "https://x.example"}, "url is set next to encrypted"},
		} {
			if _, err := api.CreateNotification(context.Background(), tc.in); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("%s: err = %v, want %q", name, err, tc.want)
			}
		}
		_, err := api.CreateScheduledNotification(context.Background(), CreateScheduledNotificationInput{Encrypted: env, Body: "readable", SendAt: "2030-01-01T09:00:00Z"})
		if err == nil || !strings.Contains(err.Error(), "body is set next to encrypted") {
			t.Errorf("scheduled: err = %v", err)
		}
	}
}

func TestAPIClient_NoE2EKeySendsPlaintext(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var m map[string]any
		_ = json.NewDecoder(r.Body).Decode(&m)
		if _, ok := m["encrypted"]; ok || m["title"] != "T" || m["body"] != "B" {
			t.Errorf("body = %v, want plaintext with no encrypted key", m)
		}
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()
	if _, err := NewAPIClient(srv.URL, "tok").CreateNotification(context.Background(), CreateNotificationInput{Title: "T", Body: "B"}); err != nil {
		t.Fatal(err)
	}
}

// PushWard can turn encryption off for organizations, and the agent cannot see
// that a key is configured, so the refusal names PUSHWARD_E2E_KEY.
func TestAPIClient_E2EOrgRefusalExplained(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/problem+json")
		w.WriteHeader(http.StatusUnprocessableEntity)
		_, _ = w.Write([]byte(`{"title":"Unprocessable Entity","status":422,"detail":"PushWard has not enabled end-to-end encrypted notifications for organizations yet","code":"notification.encryption_unavailable"}`))
	}))
	defer srv.Close()
	k, err := e2e.ParseKey("000102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f")
	if err != nil {
		t.Fatal(err)
	}
	api := NewAPIClient(srv.URL, "tok")
	api.SetE2EKey(k)
	_, err = api.CreateNotification(context.Background(), CreateNotificationInput{Title: "T", Body: "B"})
	if err == nil || !strings.Contains(err.Error(), "PUSHWARD_E2E_KEY is set") {
		t.Errorf("err = %v, want the key named", err)
	}
	_, err = api.CreateNotification(context.Background(), CreateNotificationInput{Encrypted: vectorEnvelope(t)})
	if err == nil || strings.Contains(err.Error(), "PUSHWARD_E2E_KEY") {
		t.Errorf("caller-sealed: err = %v, want the bare server error", err)
	}
}

// The tools drop an empty acknowledge object, so tags or a callback URL left
// without one is refused here with the reason instead of reaching the server.
func TestAPIClient_TagsNeedAcknowledge(t *testing.T) {
	var bodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		bodies = append(bodies, string(b))
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()
	api := NewAPIClient(srv.URL, "tok")
	ctx := context.Background()

	_, err := api.CreateNotification(ctx, CreateNotificationInput{Title: "T", Body: "B", Tags: []string{"nas-1"}})
	if err == nil || !strings.Contains(err.Error(), "empty acknowledge object is ignored") {
		t.Errorf("tags alone: err = %v", err)
	}
	_, err = api.CreateScheduledNotification(ctx, CreateScheduledNotificationInput{Title: "T", Body: "B", SendAt: "2030-01-01T09:00:00Z", CallbackURL: "https://hooks.example.com/x"})
	if err == nil || !strings.Contains(err.Error(), "need acknowledge") {
		t.Errorf("callback alone: err = %v", err)
	}
	if len(bodies) != 0 {
		t.Fatalf("refused sends reached the server: %v", bodies)
	}
	if _, err := api.CreateNotification(ctx, CreateNotificationInput{Title: "T", Body: "B", Acknowledge: json.RawMessage(`{"repeat_seconds":60}`), Tags: []string{"nas-1"}}); err != nil {
		t.Fatal(err)
	}
	if len(bodies) != 1 || !strings.Contains(bodies[0], `"acknowledge":{"repeat_seconds":60}`) || !strings.Contains(bodies[0], `"tags":["nas-1"]`) {
		t.Errorf("acknowledged send body = %v", bodies)
	}
}

// Every long-poll slot held by a parked wait must neither block a short call
// nor make another wait queue: the short call has its own transport, and the
// extra wait reads without ?wait= at once.
func TestLongPollSaturationLeavesShortCallsFree(t *testing.T) {
	release := make(chan struct{})
	var parked sync.WaitGroup
	parked.Add(longPollSlots)
	var mu sync.Mutex
	var unheld []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("wait") != "" {
			parked.Done()
			<-release
		} else {
			mu.Lock()
			unheld = append(unheld, r.URL.RequestURI())
			mu.Unlock()
		}
		_, _ = w.Write([]byte(`{"status":"pending"}`))
	}))
	defer srv.Close()
	api := NewAPIClient(srv.URL, "tok")

	var waits sync.WaitGroup
	for i := range longPollSlots {
		waits.Add(1)
		go func() {
			defer waits.Done()
			if _, _, err := api.GetNotificationAnswer(context.Background(), int64(i+1), MaxWaitSeconds); err != nil {
				t.Errorf("parked wait %d: %v", i+1, err)
			}
		}()
	}
	parked.Wait()
	defer func() {
		close(release)
		waits.Wait()
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, _, err := api.GetActivity(ctx, "build"); err != nil {
		t.Fatalf("short call behind %d parked waits: %v", longPollSlots, err)
	}
	if _, _, err := api.GetNotificationReceipt(ctx, 9000, MaxWaitSeconds); err != nil {
		t.Fatalf("wait past the slots: %v", err)
	}
	if _, err := api.ListNotificationAnswers(ctx, "57", MaxWaitSeconds, 0); err != nil {
		t.Fatalf("feed past the slots: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	want := []string{"/activities/build", "/notifications/receipts/9000", "/notifications/answers?after=57"}
	if strings.Join(unheld, "\n") != strings.Join(want, "\n") {
		t.Errorf("requests without a hold =\n%s\nwant\n%s", strings.Join(unheld, "\n"), strings.Join(want, "\n"))
	}
}

// The hold asked of the server never exceeds MaxWaitSeconds, so the 30 s
// client timeout keeps its margin.
func TestDoWaitCapsTheHold(t *testing.T) {
	var got string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.URL.RequestURI()
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()
	if _, err := NewAPIClient(srv.URL, "tok").ListNotificationAnswers(context.Background(), "57", 25, 0); err != nil {
		t.Fatal(err)
	}
	if got != "/notifications/answers?after=57&wait=20" {
		t.Errorf("request = %s, want the hold capped at 20", got)
	}
}
