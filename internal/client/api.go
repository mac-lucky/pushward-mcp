package client

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"github.com/mac-lucky/pushward-mcp/internal/e2e"
)

var slugPattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]{0,127}$`)

// ValidateSlug rejects a malformed activity or widget slug before it reaches
// the wire. Exported so polling tools can fail bad input instantly instead of
// spending their transient-failure budget on a request that can never succeed.
func ValidateSlug(slug string) error {
	if !slugPattern.MatchString(slug) {
		return fmt.Errorf("invalid slug %q: must match ^[a-zA-Z0-9][a-zA-Z0-9_-]{0,127}$", slug)
	}
	return nil
}

// withQuery appends url-encoded query parameters to path, returning path
// unchanged when q is empty. Shared by the GET builders so query assembly
// (encoding, empty-omission) lives in one place.
func withQuery(path string, q url.Values) string {
	if len(q) == 0 {
		return path
	}
	return path + "?" + q.Encode()
}

// APIClient wraps the PushWard API (api.pushward.app).
type APIClient struct {
	*Base
	e2eKey *e2e.Key
}

// NewAPIClient creates a new PushWard API client. The API client prefers a
// per-request token carried in the context (HTTP/remote mode) over the token
// argument, which serves as the stdio-mode fallback.
func NewAPIClient(baseURL, token string) *APIClient {
	b := NewBase(baseURL, token)
	b.useContextToken = true
	return &APIClient{Base: b}
}

// SetE2EKey turns on end-to-end encryption: CreateNotification and
// CreateScheduledNotification seal title, subtitle, body and url with k
// before the request leaves the process. Call it once at startup, before
// serving; only stdio and single-user http mode have a key.
func (c *APIClient) SetE2EKey(k *e2e.Key) { c.e2eKey = k }

// sealText replaces the four text fields with an encrypted envelope when a
// key is set, and reports whether it did. An encrypted value the caller
// sealed itself is sent as it is, key or not, once it parses as an envelope
// and none of the four fields would travel readable next to it.
func (c *APIClient) sealText(encrypted, title, subtitle, body, link *string) (bool, error) {
	if *encrypted != "" {
		if _, _, err := e2e.ParseEnvelope(*encrypted); err != nil {
			return false, fmt.Errorf("encrypted must be a pw1 envelope: %w", err)
		}
		for _, f := range []struct{ name, v string }{{"title", *title}, {"subtitle", *subtitle}, {"body", *body}, {"url", *link}} {
			if f.v != "" {
				return false, fmt.Errorf("%s is set next to encrypted and would be sent readable; put it inside the envelope", f.name)
			}
		}
		return false, nil
	}
	// The spec lets title and body go when encrypted is set, so the generated
	// tools no longer require them; a readable send still needs both.
	if *title == "" || *body == "" {
		return false, errors.New("title and body are required unless encrypted is set")
	}
	if c.e2eKey == nil {
		return false, nil
	}
	env, err := e2e.Seal(c.e2eKey, e2e.Message{Title: *title, Subtitle: *subtitle, Body: *body, URL: *link}, rand.Reader)
	if err != nil {
		return false, fmt.Errorf("encrypting notification: %w", err)
	}
	*encrypted = env
	*title, *subtitle, *body, *link = "", "", "", ""
	return true, nil
}

// checkAcknowledge refuses tags or a callback URL without acknowledge. The
// server would too, but the tools drop an empty acknowledge object, so a
// model that sent {} would not understand its "requires acknowledge" error.
func checkAcknowledge(ack json.RawMessage, tags []string, callbackURL string) error {
	if len(ack) == 0 && (len(tags) > 0 || callbackURL != "") {
		return errors.New(`tags and callback_url need acknowledge, and an empty acknowledge object is ignored: set at least one field, e.g. {"repeat_seconds": 60}`)
	}
	return nil
}

// checkOpenURLOnTap refuses open_url_on_tap without a url before sealing: once
// sealText moves the text into an envelope the server can no longer see that
// the url is missing, so the same call would pass with a key and 422 without.
// A caller's own envelope may carry the url, so it is let through.
func checkOpenURLOnTap(flag *bool, url, encrypted string) error {
	if flag != nil && *flag && url == "" && encrypted == "" {
		return errors.New("open_url_on_tap needs url, the link a tap opens")
	}
	return nil
}

// explainSealed names the cause when the server refuses a notification this
// client encrypted because the token is an organization key and PushWard has
// not enabled encryption for organizations: the agent cannot see that
// PUSHWARD_E2E_KEY is set, and only the user can unset it.
func explainSealed(sealed bool, err error) error {
	if sealed && err != nil && strings.Contains(err.Error(), "notification.encryption_unavailable") {
		return fmt.Errorf("%w (PUSHWARD_E2E_KEY is set, so this server encrypts every notification, and PushWard has not enabled encryption for organizations: unset PUSHWARD_E2E_KEY for now)", err)
	}
	return err
}

// ActivitiesPage is the paginated envelope returned by GET /activities (AIP-158).
type ActivitiesPage struct {
	Items      json.RawMessage `json:"items"`
	NextCursor string          `json:"next_cursor"`
	HasMore    bool            `json:"has_more"`
}

// ListActivitiesOptions controls pagination of GET /activities.
// Limit is 1-100 (server default 50 when zero). After is an opaque cursor
// from a prior page's NextCursor.
type ListActivitiesOptions struct {
	Limit int
	After string
}

// ListActivitiesPage fetches a single page of activities.
func (c *APIClient) ListActivitiesPage(ctx context.Context, opts ListActivitiesOptions) (*ActivitiesPage, error) {
	q := url.Values{}
	if opts.Limit > 0 {
		q.Set("limit", strconv.Itoa(opts.Limit))
	}
	if opts.After != "" {
		q.Set("after", opts.After)
	}
	raw, _, err := c.DoJSON(ctx, http.MethodGet, withQuery("/activities", q), nil)
	if err != nil {
		return nil, err
	}
	var page ActivitiesPage
	if err := json.Unmarshal(raw, &page); err != nil {
		return nil, fmt.Errorf("parsing activities page: %w", err)
	}
	return &page, nil
}

// maxListActivitiesPages bounds ListAllActivities to 2000 items at limit=100.
const maxListActivitiesPages = 20

// ErrListActivitiesTruncated is returned by ListAllActivities alongside a
// partial result when the server still has more pages after hitting the page
// cap. Callers should treat the returned JSON as "first N activities" and
// decide whether to warn the user.
var ErrListActivitiesTruncated = errors.New("list activities truncated at page cap")

// ListAllActivities walks the cursor until HasMore=false or the page cap is
// reached, returning the concatenated items as a JSON array. If the cap is
// hit while more pages remain, it returns the partial result along with
// ErrListActivitiesTruncated so the caller can surface a warning.
func (c *APIClient) ListAllActivities(ctx context.Context) (json.RawMessage, error) {
	all := make([]json.RawMessage, 0, maxListActivitiesPages*100)
	opts := ListActivitiesOptions{Limit: 100}
	truncated := false
	for i := 0; i < maxListActivitiesPages; i++ {
		page, err := c.ListActivitiesPage(ctx, opts)
		if err != nil {
			return nil, err
		}
		if len(page.Items) > 0 {
			var items []json.RawMessage
			// Go's json.Unmarshal treats a literal "null" as a no-op on slices,
			// so no explicit check is needed.
			if err := json.Unmarshal(page.Items, &items); err != nil {
				return nil, fmt.Errorf("parsing activities items: %w", err)
			}
			all = append(all, items...)
		}
		if !page.HasMore {
			break
		}
		// Server reports more pages but gave no cursor to fetch them - we cannot
		// continue, so flag the result as partial rather than silently complete.
		if page.NextCursor == "" {
			truncated = true
			break
		}
		opts.After = page.NextCursor
		if i == maxListActivitiesPages-1 {
			truncated = true
		}
	}
	raw, err := json.Marshal(all)
	if err != nil {
		return nil, err
	}
	if truncated {
		return raw, ErrListActivitiesTruncated
	}
	return raw, nil
}

// CreateActivityInput is the request body for POST /activities.
type CreateActivityInput struct {
	Slug         string   `json:"slug"`
	Name         string   `json:"name"`
	Priority     *float64 `json:"priority,omitempty"`
	EndedTTL     *float64 `json:"ended_ttl,omitempty"`
	StaleTTL     *float64 `json:"stale_ttl,omitempty"`
	DismissalTTL *float64 `json:"dismissal_ttl,omitempty"`
	// Target (organization keys) is who the activity reaches, forwarded as
	// the caller sent it: {groups, tags, members}.
	Target json.RawMessage `json:"target,omitempty"`
}

// CreateActivity creates a new activity.
func (c *APIClient) CreateActivity(ctx context.Context, input CreateActivityInput) (json.RawMessage, error) {
	raw, _, err := c.DoJSON(ctx, http.MethodPost, "/activities", input)
	return raw, err
}

// GetActivity returns a single activity by slug, plus the upstream HTTP
// status code (0 when no response arrived), which lets a polling caller tell
// transient upstream trouble (429, 5xx) from a hard miss (404, 401). Optional
// includes (e.g. "log_backlog") are sent as a comma-separated ?include= query
// - the server returns server-owned extras like the log template's rolling
// backlog only when asked, omitting them from the default lean response.
func (c *APIClient) GetActivity(ctx context.Context, slug string, includes ...string) (json.RawMessage, int, error) {
	q := url.Values{}
	if len(includes) > 0 {
		q.Set("include", strings.Join(includes, ","))
	}
	return c.getActivity(ctx, slug, q)
}

func (c *APIClient) getActivity(ctx context.Context, slug string, q url.Values) (json.RawMessage, int, error) {
	if err := ValidateSlug(slug); err != nil {
		return nil, 0, err
	}
	return c.DoJSON(ctx, http.MethodGet, withQuery("/activities/"+slug, q), nil)
}

// DeleteActivity deletes an activity by slug.
func (c *APIClient) DeleteActivity(ctx context.Context, slug string) error {
	if err := ValidateSlug(slug); err != nil {
		return err
	}
	_, _, err := c.DoJSON(ctx, http.MethodDelete, "/activities/"+slug, nil)
	return err
}

// UpdateActivityInput is the request body for PATCH /activities/{slug}.
// State is optional under RFC 7396 merge-patch semantics - omit to inherit
// the stored state (unless the activity is preempted). The TTLs are
// merge-patchable too: send one to change it, omit to preserve. Target
// (organization keys) is nil to keep it, the JSON null to clear it, or an
// object to replace it.
type UpdateActivityInput struct {
	State        string          `json:"state,omitempty"`
	Content      json.RawMessage `json:"content"`
	Priority     *float64        `json:"priority,omitempty"`
	Sound        string          `json:"sound,omitempty"`
	EndedTTL     *float64        `json:"ended_ttl,omitempty"`
	StaleTTL     *float64        `json:"stale_ttl,omitempty"`
	DismissalTTL *float64        `json:"dismissal_ttl,omitempty"`
	Target       json.RawMessage `json:"target,omitempty"`
}

// UpdateActivity updates an activity's state and content.
func (c *APIClient) UpdateActivity(ctx context.Context, slug string, input UpdateActivityInput) (json.RawMessage, error) {
	if err := ValidateSlug(slug); err != nil {
		return nil, err
	}
	raw, _, err := c.DoJSON(ctx, http.MethodPatch, "/activities/"+slug, input)
	return raw, err
}

// GetMe returns the current user profile.
func (c *APIClient) GetMe(ctx context.Context) (json.RawMessage, error) {
	raw, _, err := c.DoJSON(ctx, http.MethodGet, "/auth/me", nil)
	return raw, err
}

// GetHealth returns the API health status.
func (c *APIClient) GetHealth(ctx context.Context) (json.RawMessage, error) {
	raw, _, err := c.DoJSON(ctx, http.MethodGet, "/health", nil)
	return raw, err
}

// MediaAttachment is a rich media attachment (image, video, or audio)
// rendered inline in the iOS notification expanded view. HTTPS only.
type MediaAttachment struct {
	URL  string `json:"url"`
	Type string `json:"type"`
}

// CreateNotificationInput is the request body for POST /notifications.
//
// `Actions` is forwarded as opaque `json.RawMessage` so new server-side action
// fields (most recently `method`/`headers`/`body`) flow through without an MCP
// rebuild. A typed struct silently dropped unknown fields on JSON unmarshal,
// re-marshalling them away before the request reached the server.
type CreateNotificationInput struct {
	Title             string            `json:"title,omitempty"`
	Body              string            `json:"body,omitempty"`
	Subtitle          string            `json:"subtitle,omitempty"`
	Source            string            `json:"source,omitempty"`
	SourceDisplayName string            `json:"source_display_name,omitempty"`
	ThreadID          string            `json:"thread_id,omitempty"`
	CollapseID        string            `json:"collapse_id,omitempty"`
	Level             string            `json:"level,omitempty"`
	IconURL           string            `json:"icon_url,omitempty"`
	Media             *MediaAttachment  `json:"media,omitempty"`
	URL               string            `json:"url,omitempty"`
	OpenURLOnTap      *bool             `json:"open_url_on_tap,omitempty"`
	ActivitySlug      string            `json:"activity_slug,omitempty"`
	Metadata          map[string]string `json:"metadata,omitempty"`
	Actions           json.RawMessage   `json:"actions,omitempty"`
	Push              *bool             `json:"push,omitempty"`
	Volume            *float64          `json:"volume,omitempty"`
	Target            json.RawMessage   `json:"target,omitempty"` // organization keys: who gets it
	// Encrypted is a pw1 envelope sealing title, subtitle, body and url,
	// which are then left empty. SetE2EKey fills it in; a caller may also
	// pass one it sealed itself.
	Encrypted string `json:"encrypted,omitempty"`
	// Acknowledge repeats the push until someone answers it: {repeat_seconds,
	// expire_seconds, action_title}, each optional. Forwarded opaque like
	// actions. The response then carries a receipt. The API takes {} for all
	// defaults, but the tools drop an empty object (some clients fill every
	// optional object param), so a tool call names at least one field.
	Acknowledge json.RawMessage `json:"acknowledge,omitempty"`
	// Tags and CallbackURL need Acknowledge. Tags name the alert for
	// CancelNotificationReceiptsByTag; the callback URL gets a signed POST
	// once the alert is acknowledged or expires.
	Tags        []string `json:"tags,omitempty"`
	CallbackURL string   `json:"callback_url,omitempty"`
	// Snooze offers one snooze action per duration in minutes (1 to 3 of
	// them). The device re-shows the notification itself; the server records
	// nothing. Not with Acknowledge, and stays plaintext like Actions.
	Snooze []int `json:"snooze,omitempty"`
	// Step, StepCount and StepGroup place the notification in a form of
	// several questions, one notification per question. All three or none;
	// the server checks the combination. Plaintext beside Encrypted.
	Step      *float64 `json:"step,omitempty"`
	StepCount *float64 `json:"step_count,omitempty"`
	StepGroup string   `json:"step_group,omitempty"`
}

// CreateNotification creates an in-app notification with optional APNs push.
func (c *APIClient) CreateNotification(ctx context.Context, input CreateNotificationInput) (json.RawMessage, error) {
	if err := checkAcknowledge(input.Acknowledge, input.Tags, input.CallbackURL); err != nil {
		return nil, err
	}
	if err := checkOpenURLOnTap(input.OpenURLOnTap, input.URL, input.Encrypted); err != nil {
		return nil, err
	}
	sealed, err := c.sealText(&input.Encrypted, &input.Title, &input.Subtitle, &input.Body, &input.URL)
	if err != nil {
		return nil, err
	}
	raw, _, err := c.DoJSON(ctx, http.MethodPost, "/notifications", input)
	return raw, explainSealed(sealed, err)
}

// CreateScheduledNotificationInput is the request body for
// POST /notifications/scheduled: a notification plus `send_at` (RFC 3339, in
// the future and at most 365 days ahead). Same field handling as
// CreateNotificationInput, including opaque `actions` and the encryption.
type CreateScheduledNotificationInput struct {
	Title             string            `json:"title,omitempty"`
	Body              string            `json:"body,omitempty"`
	SendAt            string            `json:"send_at,omitempty"`
	Recurrence        *Recurrence       `json:"recurrence,omitempty"`
	Subtitle          string            `json:"subtitle,omitempty"`
	Source            string            `json:"source,omitempty"`
	SourceDisplayName string            `json:"source_display_name,omitempty"`
	ThreadID          string            `json:"thread_id,omitempty"`
	CollapseID        string            `json:"collapse_id,omitempty"`
	Level             string            `json:"level,omitempty"`
	IconURL           string            `json:"icon_url,omitempty"`
	Media             *MediaAttachment  `json:"media,omitempty"`
	URL               string            `json:"url,omitempty"`
	OpenURLOnTap      *bool             `json:"open_url_on_tap,omitempty"`
	ActivitySlug      string            `json:"activity_slug,omitempty"`
	Metadata          map[string]string `json:"metadata,omitempty"`
	Actions           json.RawMessage   `json:"actions,omitempty"`
	Push              *bool             `json:"push,omitempty"`
	Volume            *float64          `json:"volume,omitempty"`
	Target            json.RawMessage   `json:"target,omitempty"` // organization keys: who gets it
	Encrypted         string            `json:"encrypted,omitempty"`
	Acknowledge       json.RawMessage   `json:"acknowledge,omitempty"`
	Tags              []string          `json:"tags,omitempty"`
	CallbackURL       string            `json:"callback_url,omitempty"`
	Snooze            []int             `json:"snooze,omitempty"`
	Step              *float64          `json:"step,omitempty"`
	StepCount         *float64          `json:"step_count,omitempty"`
	StepGroup         string            `json:"step_group,omitempty"`
}

// Recurrence repeats a scheduled notification on a cron schedule evaluated in
// Timezone. Until (RFC 3339) and Count are mutually exclusive.
type Recurrence struct {
	Cron     string `json:"cron"`
	Timezone string `json:"timezone"`
	Until    string `json:"until,omitempty"`
	Count    int    `json:"count,omitempty"`
}

// CreateScheduledNotification queues a notification for `send_at`, or on a
// cron schedule with Recurrence. Each send counts against the notification
// quota when it happens.
func (c *APIClient) CreateScheduledNotification(ctx context.Context, input CreateScheduledNotificationInput) (json.RawMessage, error) {
	if err := checkAcknowledge(input.Acknowledge, input.Tags, input.CallbackURL); err != nil {
		return nil, err
	}
	if err := checkOpenURLOnTap(input.OpenURLOnTap, input.URL, input.Encrypted); err != nil {
		return nil, err
	}
	sealed, err := c.sealText(&input.Encrypted, &input.Title, &input.Subtitle, &input.Body, &input.URL)
	if err != nil {
		return nil, err
	}
	raw, _, err := c.DoJSON(ctx, http.MethodPost, "/notifications/scheduled", input)
	return raw, explainSealed(sealed, err)
}

// ListScheduledNotifications lists scheduled notifications. status is
// scheduled (the server default: pending, soonest first), sent, failed or all
// (latest first); cursor is a prior page's next_cursor. Empty values and a
// zero limit leave the server defaults.
func (c *APIClient) ListScheduledNotifications(ctx context.Context, status, cursor string, limit int) (json.RawMessage, error) {
	q := url.Values{}
	if status != "" {
		q.Set("status", status)
	}
	if cursor != "" {
		q.Set("cursor", cursor)
	}
	if limit > 0 {
		q.Set("limit", strconv.Itoa(limit))
	}
	raw, _, err := c.DoJSON(ctx, http.MethodGet, withQuery("/notifications/scheduled", q), nil)
	return raw, err
}

// GetNotificationAnswer reads the server-recorded answer to a notification
// sent with url-less actions. wait > 0 long-polls: the server holds the
// request up to that many seconds (see doWait) until the answer lands. The
// status code is returned so callers can tell a transient failure from a hard
// miss.
func (c *APIClient) GetNotificationAnswer(ctx context.Context, id int64, wait int) (json.RawMessage, int, error) {
	return c.doWait(ctx, "/notifications/answers/"+strconv.FormatInt(id, 10), url.Values{}, wait)
}

// ListNotificationAnswers reads the answer stream: the answers recorded after
// the cursor after, oldest first, and the cursor to pass next. An empty after
// returns no answers, only the current cursor. wait > 0 long-polls while
// nothing has arrived after the cursor (see doWait; the server ignores it
// without after), and limit > 0 caps the page (max 100).
func (c *APIClient) ListNotificationAnswers(ctx context.Context, after string, wait, limit int) (json.RawMessage, error) {
	q := url.Values{}
	if after != "" {
		q.Set("after", after)
	}
	if limit > 0 {
		q.Set("limit", strconv.Itoa(limit))
	}
	raw, _, err := c.doWait(ctx, "/notifications/answers", q, wait)
	return raw, err
}

// RetractNotifications takes back the notifications sent with collapseID:
// the devices remove them and acknowledged ones stop repeating. The response
// is {"devices": n}, the devices the retraction was sent to.
func (c *APIClient) RetractNotifications(ctx context.Context, collapseID string) (json.RawMessage, error) {
	raw, _, err := c.DoJSON(ctx, http.MethodPost, "/notifications/retract", map[string]string{"collapse_id": collapseID})
	return raw, err
}

// GetNotificationReceipt reads the receipt of a notification sent with
// acknowledge. wait > 0 long-polls: the server holds the request up to that
// many seconds (see doWait) while the receipt is still active. The status
// code is returned so callers can tell a transient failure from a hard miss.
func (c *APIClient) GetNotificationReceipt(ctx context.Context, id int64, wait int) (json.RawMessage, int, error) {
	return c.doWait(ctx, receiptPath(id), url.Values{}, wait)
}

// CancelNotificationReceipt stops an acknowledged notification from
// repeating and returns its receipt. Its callback is not sent. A receipt that
// already finished comes back unchanged.
func (c *APIClient) CancelNotificationReceipt(ctx context.Context, id int64) (json.RawMessage, error) {
	raw, _, err := c.DoJSON(ctx, http.MethodPost, receiptPath(id)+"/cancel", nil)
	return raw, err
}

// CancelNotificationReceiptsByTag stops every active acknowledged
// notification sent with tag that the caller can reach: an integration key
// only its own sends, an app token the whole account. The response is
// {"canceled": n}.
func (c *APIClient) CancelNotificationReceiptsByTag(ctx context.Context, tag string) (json.RawMessage, error) {
	raw, _, err := c.DoJSON(ctx, http.MethodPost, "/notifications/receipts/cancel", map[string]string{"tag": tag})
	return raw, err
}

func receiptPath(id int64) string {
	return "/notifications/receipts/" + strconv.FormatInt(id, 10)
}

// WaitActivity reads an activity like GetActivity, holding the request up to
// wait seconds (see doWait) while it is an approval still waiting for its
// answer or an open checklist with no new tick. Servers that predate ?wait=
// answer at once.
func (c *APIClient) WaitActivity(ctx context.Context, slug string, wait int) (json.RawMessage, int, error) {
	if err := ValidateSlug(slug); err != nil {
		return nil, 0, err
	}
	return c.doWait(ctx, "/activities/"+slug, url.Values{}, wait)
}

// GetScheduledNotification returns one scheduled notification, including its
// send outcome once it has fired.
func (c *APIClient) GetScheduledNotification(ctx context.Context, id string) (json.RawMessage, error) {
	path, err := scheduledNotificationPath(id)
	if err != nil {
		return nil, err
	}
	raw, _, err := c.DoJSON(ctx, http.MethodGet, path, nil)
	return raw, err
}

// CancelScheduledNotification cancels a pending scheduled notification.
func (c *APIClient) CancelScheduledNotification(ctx context.Context, id string, purge bool) error {
	path, err := scheduledNotificationPath(id)
	if err != nil {
		return err
	}
	if purge {
		path = withQuery(path, url.Values{"purge": {"true"}})
	}
	_, _, err = c.DoJSON(ctx, http.MethodDelete, path, nil)
	return err
}

// scheduledNotificationPath rejects anything but a positive integer id before
// it is spliced into the path.
func scheduledNotificationPath(id string) (string, error) {
	n, err := strconv.ParseInt(id, 10, 64)
	if err != nil || n <= 0 {
		return "", fmt.Errorf("invalid scheduled notification id %q: must be a positive integer", id)
	}
	return "/notifications/scheduled/" + strconv.FormatInt(n, 10), nil
}

// SendEmailInput is the request body for POST /emails. `To` must already be a
// verified, non-unsubscribed recipient of the calling account - registering and
// verifying recipients is an hla_/dashboard operation, not reachable with the
// hlk_ integration key this MCP uses. Provide HTMLBody, TextBody, or both.
type SendEmailInput struct {
	To       string `json:"to"`
	Subject  string `json:"subject"`
	HTMLBody string `json:"html_body,omitempty"`
	TextBody string `json:"text_body,omitempty"`
}

// SendEmail sends a transactional email to a verified recipient.
func (c *APIClient) SendEmail(ctx context.Context, input SendEmailInput) (json.RawMessage, error) {
	raw, _, err := c.DoJSON(ctx, http.MethodPost, "/emails", input)
	return raw, err
}

// CreateWidgetInput is the request body for POST /widgets. Requires an hlk_
// integration key with the `widgets` permission flag.
//
// `Content` is forwarded as opaque `json.RawMessage` so new server-side widget
// content fields flow through without an MCP rebuild - the server owns the
// schema.
type CreateWidgetInput struct {
	Slug         string          `json:"slug"`
	Name         string          `json:"name"`
	Content      json.RawMessage `json:"content"`
	PushThrottle *float64        `json:"push_throttle,omitempty"`
	StaleAfter   *float64        `json:"stale_after,omitempty"`
	Target       json.RawMessage `json:"target,omitempty"` // organization keys: who reads it
}

// CreateWidget creates a new widget.
func (c *APIClient) CreateWidget(ctx context.Context, input CreateWidgetInput) (json.RawMessage, error) {
	raw, _, err := c.DoJSON(ctx, http.MethodPost, "/widgets", input)
	return raw, err
}

// ListWidgets returns all widgets owned by the caller.
func (c *APIClient) ListWidgets(ctx context.Context) (json.RawMessage, error) {
	raw, _, err := c.DoJSON(ctx, http.MethodGet, "/widgets", nil)
	return raw, err
}

// GetWidget returns a single widget by slug.
func (c *APIClient) GetWidget(ctx context.Context, slug string) (json.RawMessage, error) {
	if err := ValidateSlug(slug); err != nil {
		return nil, err
	}
	raw, _, err := c.DoJSON(ctx, http.MethodGet, "/widgets/"+slug, nil)
	return raw, err
}

// UpdateWidgetInput is the request body for PATCH /widgets/{slug}. Applied
// with RFC 7396 JSON merge-patch semantics - omitted fields are preserved,
// explicit `null` clears.
type UpdateWidgetInput struct {
	Name         string          `json:"name,omitempty"`
	Content      json.RawMessage `json:"content"`
	PushThrottle *float64        `json:"push_throttle,omitempty"`
	StaleAfter   *float64        `json:"stale_after,omitempty"`
	Target       json.RawMessage `json:"target,omitempty"` // organization keys; null clears it
}

// UpdateWidget partially updates a widget's content.
func (c *APIClient) UpdateWidget(ctx context.Context, slug string, input UpdateWidgetInput) (json.RawMessage, error) {
	if err := ValidateSlug(slug); err != nil {
		return nil, err
	}
	raw, _, err := c.DoJSON(ctx, http.MethodPatch, "/widgets/"+slug, input)
	return raw, err
}

// DeleteWidget removes a widget by slug.
func (c *APIClient) DeleteWidget(ctx context.Context, slug string) error {
	if err := ValidateSlug(slug); err != nil {
		return err
	}
	_, _, err := c.DoJSON(ctx, http.MethodDelete, "/widgets/"+slug, nil)
	return err
}

// CreateMuteInput is the request body for POST /app/mutes. Left-out optional
// fields are not sent, so the server defaults apply (mode silent, no end).
// Schedule is forwarded opaque, so the server refuses a window missing a field
// instead of the client filling it with 0.
type CreateMuteInput struct {
	Target    string          `json:"target"`
	AppliesTo string          `json:"applies_to"`
	Label     string          `json:"label,omitempty"`
	Mode      string          `json:"mode,omitempty"`
	Until     string          `json:"until,omitempty"`
	Schedule  json.RawMessage `json:"schedule,omitempty"`
}

// ListMutes returns the account's mutes, oldest first.
func (c *APIClient) ListMutes(ctx context.Context) (json.RawMessage, error) {
	raw, _, err := c.DoJSON(ctx, http.MethodGet, "/app/mutes", nil)
	return raw, err
}

// CreateMute mutes a source, an activity slug or * on every device of the account.
func (c *APIClient) CreateMute(ctx context.Context, input CreateMuteInput) (json.RawMessage, error) {
	raw, _, err := c.DoJSON(ctx, http.MethodPost, "/app/mutes", input)
	return raw, err
}

// DeleteMute removes one of the account's mutes.
func (c *APIClient) DeleteMute(ctx context.Context, id string) error {
	if id == "" {
		return errors.New("mute_id is required: take it from list_mutes")
	}
	_, _, err := c.DoJSON(ctx, http.MethodDelete, "/app/mutes/"+url.PathEscape(id), nil)
	return err
}

var keyIDPattern = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// integrationKeyPath rejects anything but a hyphenated UUID before it is
// spliced into the path.
func integrationKeyPath(id string) (string, error) {
	if !keyIDPattern.MatchString(id) {
		return "", fmt.Errorf("invalid key id %q: must be a UUID from list_integration_keys", id)
	}
	return "/integrations/keys/" + id, nil
}

// IntegrationKeyFields are the settable fields of an integration key. Nil
// fields are omitted: on create the server default applies, on update the
// stored value stays. Permissions maps a resource to its level; a resource
// left out gets none on create and keeps its stored level on update. A
// non-nil slug list pointing at an empty slice is sent as [] and removes that
// restriction, which is different from omitting it.
// ExpiresAt is sent verbatim when set: an RFC 3339 string, or null to remove
// the expiry on update.
type IntegrationKeyFields struct {
	Permissions   map[string]string `json:"permissions,omitempty"`
	ActivitySlugs *[]string         `json:"activity_slugs,omitempty"`
	WidgetSlugs   *[]string         `json:"widget_slugs,omitempty"`
	ExpiresAt     json.RawMessage   `json:"expires_at,omitempty"`
}

// IsZero reports whether no field is set.
func (f IntegrationKeyFields) IsZero() bool {
	return len(f.Permissions) == 0 && f.ActivitySlugs == nil && f.WidgetSlugs == nil && len(f.ExpiresAt) == 0
}

// CreateIntegrationKeyInput is the request body for POST /integrations/keys.
// Only the account's default key may call it, and the new key cannot have a
// permission above the default key's own.
type CreateIntegrationKeyInput struct {
	Name string `json:"name"`
	IntegrationKeyFields
}

// UpdateIntegrationKeyInput is the request body for PATCH /integrations/keys/{id}.
type UpdateIntegrationKeyInput struct {
	Name *string `json:"name,omitempty"`
	IntegrationKeyFields
}

// IsZero reports whether no field is set.
func (u UpdateIntegrationKeyInput) IsZero() bool {
	return u.Name == nil && u.IntegrationKeyFields.IsZero()
}

// CreateIntegrationKey creates a key; the response carries its secret once.
func (c *APIClient) CreateIntegrationKey(ctx context.Context, input CreateIntegrationKeyInput) (json.RawMessage, error) {
	raw, _, err := c.DoJSON(ctx, http.MethodPost, "/integrations/keys", input)
	return raw, err
}

// ListIntegrationKeys lists the account's active keys, without secrets.
func (c *APIClient) ListIntegrationKeys(ctx context.Context) (json.RawMessage, error) {
	raw, _, err := c.DoJSON(ctx, http.MethodGet, "/integrations/keys", nil)
	return raw, err
}

// RevokeIntegrationKey revokes a key.
func (c *APIClient) RevokeIntegrationKey(ctx context.Context, id string) error {
	path, err := integrationKeyPath(id)
	if err != nil {
		return err
	}
	_, _, err = c.DoJSON(ctx, http.MethodDelete, path, nil)
	return err
}

// UpdateIntegrationKey changes a key's scope, slug restriction or capabilities
// (PATCH /integrations/keys/{key_id}).
func (c *APIClient) UpdateIntegrationKey(ctx context.Context, id string, input UpdateIntegrationKeyInput) (json.RawMessage, error) {
	path, err := integrationKeyPath(id)
	if err != nil {
		return nil, err
	}
	raw, _, err := c.DoJSON(ctx, http.MethodPatch, path, input)
	return raw, err
}

// RollIntegrationKey replaces a key's secret; the response carries the new
// one once. The endpoint takes no body.
func (c *APIClient) RollIntegrationKey(ctx context.Context, id string) (json.RawMessage, error) {
	path, err := integrationKeyPath(id)
	if err != nil {
		return nil, err
	}
	raw, _, err := c.DoJSON(ctx, http.MethodPost, path+"/roll", nil)
	return raw, err
}
