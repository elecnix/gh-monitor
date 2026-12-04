package eventstream

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// defaultAPIBase is the GitHub REST API Event Streams answers on. It is a
// field on Client so tests can point the client at an httptest server.
const defaultAPIBase = "https://api.github.com"

// defaultIdleTimeout is how long a stream may say nothing before it is
// declared dead. GitHub sends a heartbeat comment within 15 seconds of the
// last event or comment, so a minute of silence is four missed heartbeats: a
// connection a middlebox has dropped without closing, which would otherwise
// read as a healthy stream delivering no events.
const defaultIdleTimeout = time.Minute

// eventTypes is every pull-request event type GitHub sends. A subscription
// names them all, because a watcher that skipped one would go blind to that
// class of change on a watch it believed was event-driven.
var eventTypes = []string{
	"com.github.pull_request.check_suite.status.changed.v1",
	"com.github.pull_request.head.changed.v1",
	"com.github.pull_request.merge_conflict.v1",
	"com.github.pull_request.review.submitted.v1",
	"com.github.pull_request.state.changed.v1",
}

// Event is one delivered change, as far as this package reads it. The api_url
// is carried for logs; nothing here fetches it, because the hub's own read is
// the authority and the event only says when to run it.
type Event struct {
	Type       string
	ID         string
	APIURL     string
	Conclusion string
}

// cloudEvent is the JSON in an SSE frame's data field: a CloudEvent whose
// subject fields are the event's own. Only the fields this package reads are
// kept; GitHub may add more during the preview.
type cloudEvent struct {
	ID   string `json:"id"`
	Type string `json:"type"`
	Data struct {
		APIURL     string `json:"api_url"`
		Conclusion string `json:"conclusion"`
	} `json:"data"`
}

// streamEnd is the payload of the github.stream.end event, which GitHub sends
// as the last event of a stream it ended on purpose.
type streamEnd struct {
	Outcome string `json:"outcome"`
	Reason  string `json:"reason"`
	// Data is where some preview responses nest the same fields.
	Data struct {
		Outcome string `json:"outcome"`
		Reason  string `json:"reason"`
	} `json:"data"`
}

// Outcome is how a stream ended.
type Outcome int

const (
	// OutcomeDropped means the stream ended without a github.stream.end
	// event: the connection broke, or went silent past the idle timeout. The
	// subscription is still there and the stream must be reopened.
	OutcomeDropped Outcome = iota
	// OutcomeReconnect means GitHub asked the stream to be reopened on the
	// same subscription.
	OutcomeReconnect
	// OutcomeSubscriptionEnded means the subscription expired or access to
	// the pull request was lost. The subscription must be recreated.
	OutcomeSubscriptionEnded
)

// StreamEnd describes how a stream ended.
type StreamEnd struct {
	Outcome Outcome
	// Reason is the server's optional explanation. New reasons may appear in
	// the preview, so callers act on Outcome, never on Reason.
	Reason string
	// Err is why the transport ended, when it broke rather than being
	// closed (nil for an end event, a dropped connection without detail, or
	// the caller's own cancellation).
	Err error
}

// Subscription is one Event Streams subscription, as the API describes it.
type Subscription struct {
	// ID is the subscription's identifier. GitHub sends it as a number or a
	// string depending on the endpoint generation; it is kept as sent.
	ID          json.RawMessage `json:"id"`
	ResourceURL string          `json:"resource_url"`
	EventTypes  []string        `json:"event_types"`
	CreatedAt   time.Time       `json:"created_at"`
	ExpiresAt   time.Time       `json:"expires_at"`
	URL         string          `json:"url"`
	EventsURL   string          `json:"events_url"`
}

// idString renders the subscription id for a URL path, whichever JSON type
// the server chose.
func (s Subscription) idString() string {
	raw := strings.TrimSpace(string(s.ID))
	raw = strings.Trim(raw, `"`)
	return raw
}

// TokenFunc returns the token to authenticate with. fresh asks for a token
// obtained after the last one, for the one refresh a 401 earns: a cached
// token that GitHub refused must not be handed back to it.
type TokenFunc func(ctx context.Context, fresh bool) (string, error)

// Client calls the Event Streams REST API and opens its streams.
type Client struct {
	// BaseURL is the REST API root; defaultAPIBase when empty.
	BaseURL string
	// Token supplies the credential. Required.
	Token TokenFunc
	// IdleTimeout is how long a stream may stay silent before it is declared
	// dead; defaultIdleTimeout when zero.
	IdleTimeout time.Duration
	// HTTP is the client used for REST calls; a default one when nil.
	HTTP *http.Client
	// StreamHTTP is the client used to open streams. Its Timeout stays zero
	// — a stream lives as long as the subscription — and its Transport is
	// HTTP/2-capable so the read is a pushed stream rather than a polled
	// body. Nil means a client with no timeout.
	StreamHTTP *http.Client
}

func (c *Client) base() string {
	if c.BaseURL != "" {
		return strings.TrimRight(c.BaseURL, "/")
	}
	return defaultAPIBase
}

func (c *Client) httpClient() *http.Client {
	if c.HTTP != nil {
		return c.HTTP
	}
	return &http.Client{Timeout: 30 * time.Second}
}

func (c *Client) streamClient() *http.Client {
	if c.StreamHTTP != nil {
		return c.StreamHTTP
	}
	return &http.Client{}
}

func (c *Client) idleTimeout() time.Duration {
	if c.IdleTimeout > 0 {
		return c.IdleTimeout
	}
	return defaultIdleTimeout
}

// Probe asks GitHub whether Event Streams is enabled for this token's
// account. It is the cheapest read the API offers — the active-subscription
// list — so the check costs one request. A 403 is "not enabled" (the
// documented answer for an account outside the preview); any other error is
// transient until proven otherwise and is returned as one.
func (c *Client) Probe(ctx context.Context) error {
	return c.do(ctx, http.MethodGet, "/event-subscriptions", nil, nil)
}

// Subscribe creates a subscription for the pull request, or returns the one
// that already exists for the same pull request and event types. The
// subscription is created by the call, so the caller owes a Delete when it
// stops watching; until then it expires on its own after 24 hours.
func (c *Client) Subscribe(ctx context.Context, owner, repo string, number int) (Subscription, error) {
	body := map[string]any{
		"resource_url": fmt.Sprintf("https://github.com/%s/%s/pull/%d", owner, repo, number),
		"event_types":  eventTypes,
	}
	var sub Subscription
	if err := c.do(ctx, http.MethodPost, "/event-subscriptions", body, &sub); err != nil {
		return Subscription{}, err
	}
	return sub, nil
}

// Delete removes a subscription. Deleting does not close an open stream, so
// the caller closes the stream first.
func (c *Client) Delete(ctx context.Context, id string) error {
	if strings.TrimSpace(id) == "" {
		return nil
	}
	return c.do(ctx, http.MethodDelete, "/event-subscriptions/"+url.PathEscape(id), nil, nil)
}

// do runs one REST call, refreshing the token and retrying once when GitHub
// answers 401: an expired credential is the documented case for a fresh one,
// and a second 401 ends the attempt. A non-2xx answer becomes a *statusError
// carrying the status, message and Retry-After, which is what every caller
// classifies on.
func (c *Client) do(ctx context.Context, method, path string, body, out any) error {
	err := c.doOnce(ctx, method, path, body, out, false)
	if statusOf(err) != http.StatusUnauthorized {
		return err
	}
	return c.doOnce(ctx, method, path, body, out, true)
}

// statusOf returns the HTTP status of a statusError, or 0.
func statusOf(err error) int {
	var se *statusError
	if errors.As(err, &se) {
		return se.Status
	}
	return 0
}

func (c *Client) doOnce(ctx context.Context, method, path string, body, out any, freshToken bool) error {
	var reader io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return fmt.Errorf("event streams: encode %s: %w", path, err)
		}
		reader = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base()+path, reader)
	if err != nil {
		return fmt.Errorf("event streams: %s %s: %w", method, path, err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	token, err := c.token(ctx, freshToken)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("User-Agent", "gh-monitor")

	resp, err := c.httpClient().Do(req)
	if err != nil {
		return fmt.Errorf("event streams: %s %s: %w", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	payload, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return fmt.Errorf("event streams: %s %s: read response: %w", method, path, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return newStatusError(opName(method, path), resp, payload)
	}
	if out != nil && len(payload) > 0 {
		if err := json.Unmarshal(payload, out); err != nil {
			return fmt.Errorf("event streams: %s %s: decode response: %w", method, path, err)
		}
	}
	return nil
}

func (c *Client) token(ctx context.Context, fresh bool) (string, error) {
	if c.Token == nil {
		return "", fmt.Errorf("event streams: no token source configured")
	}
	return c.Token(ctx, fresh)
}

// newStatusError builds the error for one refused response, reading the
// message GitHub puts in the body and its Retry-After instruction.
func newStatusError(op string, resp *http.Response, payload []byte) *statusError {
	e := &statusError{Status: resp.StatusCode, Op: op, RetryAfter: retryAfter(resp.Header.Get("Retry-After"))}
	var doc struct {
		Message string `json:"message"`
	}
	if json.Unmarshal(payload, &doc) == nil {
		e.Message = doc.Message
	}
	return e
}

func opName(method, path string) string {
	switch {
	case method == http.MethodPost && path == "/event-subscriptions":
		return "subscribe"
	case method == http.MethodDelete:
		return "delete subscription"
	case method == http.MethodGet && path == "/event-subscriptions":
		return "probe"
	case method == http.MethodGet:
		return "open stream"
	}
	return method + " " + path
}

// Stream opens the event stream at eventsURL and delivers each event to
// onEvent until the stream ends. A github.stream.end event is reported as the
// return value, with Outcome naming what it asked for; a transport that
// breaks is OutcomeDropped with the error attached. Only the caller's
// cancellation returns a nil StreamEnd: the stream outlived the watch, which
// is not an outcome to act on.
//
// onEvent runs on the reader's goroutine, so it must not block: the events
// only wake a fetch, which is a non-blocking send.
func (c *Client) Stream(ctx context.Context, eventsURL string, onEvent func(Event)) (StreamEnd, error) {
	u, err := url.Parse(eventsURL)
	if err != nil {
		return StreamEnd{Outcome: OutcomeSubscriptionEnded}, fmt.Errorf("event streams: parse events_url: %w", err)
	}
	base, err := url.Parse(c.base())
	if err != nil {
		return StreamEnd{Outcome: OutcomeSubscriptionEnded}, fmt.Errorf("event streams: parse base URL: %w", err)
	}
	// The token authenticates the API host only. An events_url naming
	// another host is refused rather than sent the credential.
	if !strings.EqualFold(u.Host, base.Host) {
		return StreamEnd{Outcome: OutcomeSubscriptionEnded},
			fmt.Errorf("event streams: events_url host %q is not the API host %q; refusing to send the token there", u.Host, base.Host)
	}
	// The stream's own deadline is silence, not elapsed time: a stream may
	// live for the subscription's 24 hours. The watchdog stops it once the
	// idle timeout passes with no frame — heartbeat or event.
	streamCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	watchdog := time.AfterFunc(c.idleTimeout(), cancel)
	defer watchdog.Stop()
	touch := func() { watchdog.Reset(c.idleTimeout()) }

	open := func(freshToken bool) (*http.Response, error) {
		token, err := c.token(ctx, freshToken)
		if err != nil {
			return nil, err
		}
		req, err := http.NewRequestWithContext(streamCtx, http.MethodGet, eventsURL, nil)
		if err != nil {
			return nil, fmt.Errorf("event streams: open stream: %w", err)
		}
		req.Header.Set("Accept", "text/event-stream")
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("User-Agent", "gh-monitor")
		req.Header.Set("Cache-Control", "no-store")
		return c.streamClient().Do(req)
	}

	resp, err := open(false)
	if err == nil && resp.StatusCode == http.StatusUnauthorized {
		// An expired credential earns one refresh, exactly as a REST call
		// does; a token can expire while the daemon idles between reconnects.
		_ = resp.Body.Close()
		resp, err = open(true)
	}
	if err != nil {
		if ctx.Err() != nil {
			return StreamEnd{}, nil
		}
		if streamCtx.Err() != nil {
			return StreamEnd{Outcome: OutcomeDropped, Err: fmt.Errorf("no heartbeat within %s", c.idleTimeout())}, nil
		}
		return StreamEnd{Outcome: OutcomeDropped, Err: fmt.Errorf("event streams: open stream: %w", err)}, nil
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		payload, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		return StreamEnd{Outcome: OutcomeDropped}, newStatusError("open stream", resp, payload)
	}

	// The watchdog measures silence, and a heartbeat is the server's whole
	// way of saying it is alive: reset it on every byte the stream sends, not
	// on complete event frames, or a quiet pull request reconnects once per
	// idle window forever.
	r := bufio.NewReader(&touchReader{r: resp.Body, touch: touch})
	for {
		// Every byte the stream sends proves it alive. ReadRune-level
		// touching would cost more than the timeout it buys; a frame or a
		// comment arrives at least every 15 seconds, so the frame
		// boundaries are frequent enough.
		frame, err := readSSEFrame(r)
		if err != nil {
			if ctx.Err() != nil {
				return StreamEnd{}, nil
			}
			if streamCtx.Err() != nil {
				return StreamEnd{Outcome: OutcomeDropped, Err: fmt.Errorf("no heartbeat within %s", c.idleTimeout())}, nil
			}
			if err == io.EOF {
				return StreamEnd{Outcome: OutcomeDropped}, nil
			}
			return StreamEnd{Outcome: OutcomeDropped, Err: fmt.Errorf("event streams: read stream: %w", err)}, nil
		}
		switch frame.Event {
		case "github.stream.end":
			var end streamEnd
			_ = json.Unmarshal([]byte(frame.Data), &end)
			reason := end.Reason
			if end.Data.Outcome != "" {
				if end.Outcome == "" {
					end.Outcome = end.Data.Outcome
				}
				if reason == "" {
					reason = end.Data.Reason
				}
			}
			// Anything but the documented end is a reconnect: this preview
			// may grow outcomes later, and reading the stream again is the
			// safe answer to an instruction this package cannot read.
			outcome := OutcomeReconnect
			if end.Outcome == "subscription_ended" {
				outcome = OutcomeSubscriptionEnded
			}
			return StreamEnd{Outcome: outcome, Reason: reason}, nil
		default:
			var ce cloudEvent
			if err := json.Unmarshal([]byte(frame.Data), &ce); err != nil {
				// A frame this package cannot read is skipped, not treated
				// as an event: waking a fetch on garbage is noise, and the
				// safety-net poll is still there.
				continue
			}
			typ := ce.Type
			if typ == "" {
				typ = frame.Event
			}
			onEvent(Event{
				Type:       typ,
				ID:         frame.ID,
				APIURL:     ce.Data.APIURL,
				Conclusion: ce.Data.Conclusion,
			})
		}
	}
}

// IsStatus reports whether err is one of the named HTTP statuses. It lets a
// caller outside this package classify an error without naming statusError.
func IsStatus(err error, statuses ...int) bool {
	var se *statusError
	if !errors.As(err, &se) {
		return false
	}
	for _, s := range statuses {
		if se.Status == s {
			return true
		}
	}
	return false
}

// IsDisabled reports whether err is GitHub's "Event Streams is not enabled
// for this account" answer.
func IsDisabled(err error) bool { return IsStatus(err, http.StatusForbidden) }

// touchReader calls touch whenever the underlying reader produces bytes. It is
// how the idle watchdog hears a heartbeat comment, which never becomes a
// frame of its own.
type touchReader struct {
	r     io.Reader
	touch func()
}

func (t *touchReader) Read(p []byte) (int, error) {
	n, err := t.r.Read(p)
	if n > 0 {
		t.touch()
	}
	return n, err
}
