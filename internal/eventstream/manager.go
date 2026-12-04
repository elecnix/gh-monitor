package eventstream

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"os"
	"strings"
	"sync"
	"time"
)

// API is the part of *Client the Manager uses, named separately so a test can
// drive every branch of the chain with a fake that never opens a socket.
type API interface {
	Probe(ctx context.Context) error
	Subscribe(ctx context.Context, owner, repo string, number int) (Subscription, error)
	Delete(ctx context.Context, id string) error
	Stream(ctx context.Context, eventsURL string, onEvent func(Event)) (StreamEnd, error)
}

// Status is what an account-level probe established about Event Streams.
type Status int

const (
	// StatusUnknown means no probe has answered yet.
	StatusUnknown Status = iota
	// StatusEnabled means the token's account may use Event Streams.
	StatusEnabled
	// StatusDisabled is GitHub's 403: the account is outside the public
	// preview, or the credential authenticates as an app, which the feature
	// refuses. It is re-probed after the disabled TTL, because a preview
	// rollout can enable an account at any time.
	StatusDisabled
	// StatusUnreachable means the probe failed for a transient reason. It is
	// re-probed sooner than either verdict.
	StatusUnreachable
)

// String renders the status for a log line.
func (s Status) String() string {
	switch s {
	case StatusEnabled:
		return "enabled"
	case StatusDisabled:
		return "disabled"
	case StatusUnreachable:
		return "unreachable"
	default:
		return "unknown"
	}
}

// Default TTLs for the probe verdict. Enabled is re-checked rarely: the
// preview is on for the account, and a revoked preview shows up as 403s on
// real calls, which Record turns into a disabled verdict immediately. A
// disabled account is re-checked hourly, because a rollout grants access
// without notice. A transient failure is retried every ten minutes.
const (
	DefaultEnabledTTL     = 6 * time.Hour
	DefaultDisabledTTL    = time.Hour
	DefaultUnreachableTTL = 10 * time.Minute
)

// Verdict caches one account-level probe result. The probe is one cheap API
// read, and it is what makes the feature invisible to a user whose account
// does not have the preview: without a cached "no", every watch would pay a
// 403 before polling.
type Verdict struct {
	// Token's account, for the log line. Purely descriptive.
	Label string

	// TTLs override the defaults above; zero means the default.
	EnabledTTL     time.Duration
	DisabledTTL    time.Duration
	UnreachableTTL time.Duration

	// Now is the clock; nil means time.Now.
	Now func() time.Time

	mu      sync.Mutex
	status  Status
	detail  string
	checked time.Time
	probing chan struct{} // non-nil while a probe is in flight
	changed chan struct{}
}

// NewVerdict creates an unprobed verdict.
func NewVerdict() *Verdict {
	return &Verdict{changed: make(chan struct{})}
}

func (v *Verdict) clock() time.Time {
	if v.Now != nil {
		return v.Now()
	}
	return time.Now()
}

func (v *Verdict) ttlFor(s Status) time.Duration {
	switch s {
	case StatusEnabled:
		if v.EnabledTTL > 0 {
			return v.EnabledTTL
		}
		return DefaultEnabledTTL
	case StatusDisabled:
		if v.DisabledTTL > 0 {
			return v.DisabledTTL
		}
		return DefaultDisabledTTL
	default:
		if v.UnreachableTTL > 0 {
			return v.UnreachableTTL
		}
		return DefaultUnreachableTTL
	}
}

// Peek reports the cached verdict without probing, how long it stays fresh,
// and a channel closed on the next change. A stale verdict is still
// returned: routing reads it synchronously and must never block on the
// network, so staleness is the caller's to weigh with the TTL.
func (v *Verdict) Peek() (Status, string, time.Duration, <-chan struct{}) {
	v.mu.Lock()
	defer v.mu.Unlock()
	var left time.Duration
	if v.status != StatusUnknown {
		left = time.Until(v.checked.Add(v.ttlFor(v.status)))
		if v.Now != nil {
			left = v.checked.Add(v.ttlFor(v.status)).Sub(v.Now())
		}
	}
	return v.status, v.detail, left, v.changed
}

// Check answers the cached verdict, probing when it is stale or force is
// set. Concurrent callers share one in-flight probe. The probe runs under the
// caller's context, so a shutdown interrupts it.
func (v *Verdict) Check(ctx context.Context, probe func(context.Context) error, force bool) Status {
	v.mu.Lock()
	if !force && v.status != StatusUnknown {
		ttl := v.ttlFor(v.status)
		if v.clock().Before(v.checked.Add(ttl)) {
			s := v.status
			v.mu.Unlock()
			return s
		}
	}
	if wait := v.probing; wait != nil {
		v.mu.Unlock()
		select {
		case <-wait:
		case <-ctx.Done():
			return StatusUnknown
		}
		v.mu.Lock()
		s := v.status
		v.mu.Unlock()
		return s
	}
	done := make(chan struct{})
	v.probing = done
	v.mu.Unlock()

	err := probe(ctx)
	status, detail := StatusEnabled, ""
	if err != nil {
		var se *statusError
		switch {
		case errors.As(err, &se) && se.Status == 403:
			// The documented answer for an account outside the preview.
			status, detail = StatusDisabled, se.Message
		case ctx.Err() != nil:
			// A probe interrupted by shutdown says nothing about the account.
			v.mu.Lock()
			v.probing = nil
			v.mu.Unlock()
			close(done)
			return StatusUnknown
		default:
			status, detail = StatusUnreachable, err.Error()
		}
	}

	v.mu.Lock()
	changed := v.status != status
	v.status, v.detail, v.checked = status, detail, v.clock()
	v.probing = nil
	ch := v.changed
	if changed {
		close(ch)
		v.changed = make(chan struct{})
	}
	v.mu.Unlock()
	close(done)
	return status
}

// Record stores a verdict observed on a real call — a 403 on a subscription
// says "not enabled" without waiting for the next probe, and an answer from
// the API on a stale verdict refreshes it. It reports whether the verdict
// changed, which is what tells a caller to announce a fallback.
func (v *Verdict) Record(status Status, detail string) bool {
	v.mu.Lock()
	defer v.mu.Unlock()
	changed := v.status != status
	v.status, v.detail, v.checked = status, detail, v.clock()
	if changed {
		close(v.changed)
		v.changed = make(chan struct{})
	}
	return changed
}

// Details returns the last verdict's explanation, for a log line.
func (v *Verdict) Details() string {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.detail
}

// Mode is the operator's override for the Event Streams backend.
type Mode int

const (
	// ModeAuto is the default: probe the account and use Event Streams when
	// it answers yes.
	ModeAuto Mode = iota
	// ModeOff disables the backend entirely; the daemon does not even probe.
	ModeOff
	// ModeOn skips a cached "disabled" verdict, probing again on every start
	// of a watch. It does not force a stream onto an account GitHub refuses:
	// a 403 still falls the chain down.
	ModeOn
)

// ModeFromEnv reads GH_MONITOR_EVENT_STREAMS: "auto" (default), "off", or
// "on". An unparsable value reads as auto rather than failing the daemon; the
// variable is an override, not a requirement.
func ModeFromEnv() Mode {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(EnvMode))) {
	case "off", "disable", "disabled", "false", "0":
		return ModeOff
	case "on", "enable", "enabled", "force", "true", "1":
		return ModeOn
	default:
		return ModeAuto
	}
}

// EnvMode names the override variable: GH_MONITOR_EVENT_STREAMS, with values
// auto (default), off, or on.
const EnvMode = "GH_MONITOR_EVENT_STREAMS"

// Manager keeps one Event Streams stream open per watched pull request and
// turns the events it receives into hub wakes.
//
// A watch that cannot get a stream — because the account does not have the
// preview, the stream keeps breaking, or the pull request is not readable —
// cools down for that pull request, and PrefersHub stops routing watches to
// the hub. The routing layer then serves them by its next option: a broker
// sub-daemon, or interval polling. The chain lives in one place (the router's
// preference) and the Manager only says what it can currently do.
type Manager struct {
	// Client is the Event Streams API. Required.
	Client API
	// Verdict caches the account probe, shared with whatever else asks.
	Verdict *Verdict
	// Mode carries the operator's override. ModeOn re-probes past a cached
	// refusal; ModeOff is the daemon's decision not to start a Manager at
	// all, and reads here as auto.
	Mode Mode
	// Wake runs the catch-up fetch that makes a newly opened stream safe —
	// no events are replayed, so a read right after opening catches what
	// happened while nothing was listening.
	Wake func(r Ref)
	// Fallback names the backend that serves a pull request when Event
	// Streams cannot — "broker" when a webhook carries it, "polling"
	// otherwise. Nil reads as "polling". It is consulted when a stream
	// drops, so the log line names the wire actually taking over.
	Fallback func(r Ref) string
	// Log receives one line per backend transition for a watch: the move
	// down the chain when a stream stops serving, and the move back up when
	// one resumes. A quiet, serving stream logs nothing.
	Log func(msg string)
	// Switch is told every backend transition with its parts — the pull
	// request, the backend it moved from and to, and why — so a caller can
	// keep a record stderr cannot outlive. Log receives the sentence.
	Switch func(r Ref, from, to, reason string)

	// RetryMin and RetryMax bound the jittered backoff between reopen
	// attempts; defaults are one second and one minute.
	RetryMin time.Duration
	RetryMax time.Duration
	// FailThreshold is how many consecutive failed attempts move a pull
	// request off the hub path (PrefersHub answers false) so the router can
	// serve it elsewhere; it keeps retrying, so recovery moves it back. The
	// default is three.
	FailThreshold int
	// Cooldown is how long a pull request stays off the hub path after it
	// crosses FailThreshold; the default is five minutes.
	Cooldown time.Duration
	// NotFoundCooldown is how long a 404 on the subscription keeps a pull
	// request off the hub path: the pull request is not readable, or the
	// subscription belongs to someone else. The default is an hour.
	NotFoundCooldown time.Duration
	// LimitCooldown is how long a 422 "Subscription limit exceeded" keeps a
	// pull request off the hub path. The default is ten minutes.
	LimitCooldown time.Duration
	// GraceAfterOpen is how long after a stream opens an event is taken as
	// already covered by the catch-up fetch: the read and the first events
	// race, and one wake serves both. The default is one second.
	GraceAfterOpen time.Duration

	mu      sync.Mutex
	streams map[Ref]*prStream
	// cooldownUntil maps a pull request to the moment it may return to the
	// hub path; an entry in the future is a route-away verdict. It outlives
	// the stream, so a poller that stops and restarts does not read the
	// failure as a fresh chance.
	cooldownUntil map[Ref]time.Time
	// serving is the pull request's last announced state, so only a
	// transition logs a line.
	serving map[Ref]bool
	changed chan struct{}
}

// Ref identifies one watched pull request.
type Ref struct {
	// Host is the GitHub hostname; empty means github.com.
	Host   string
	Owner  string
	Repo   string
	Number int
}

func (r Ref) String() string {
	return fmt.Sprintf("%s/%s#%d", r.Owner, r.Repo, r.Number)
}

// hostEligible reports whether a pull request's host can carry an Event
// Streams subscription: the feature is GitHub.com only.
func (r Ref) hostEligible() bool {
	return r.Host == "" || strings.EqualFold(r.Host, "github.com")
}

// prStream is one pull request's watcher.
type prStream struct {
	key    Ref
	cancel context.CancelFunc
	done   chan struct{}
	// subID is the subscription to delete when the watch stops, guarded by
	// Manager.mu (the watcher sets it, Unwatch reads it).
	subID string
	// downNoted is set once the watcher has said which backend takes over;
	// a watcher that keeps retrying a dead endpoint must not repeat that
	// line on every attempt. Only the watcher's own goroutine touches it,
	// and it is cleared when a stream opens again.
	downNoted bool
}

// NewManager creates a Manager. A nil Verdict gets a fresh, unprobed one.
func NewManager() *Manager {
	return &Manager{
		Verdict:       NewVerdict(),
		streams:       make(map[Ref]*prStream),
		cooldownUntil: make(map[Ref]time.Time),
		serving:       make(map[Ref]bool),
		changed:       make(chan struct{}),
	}
}

// Changed returns a channel closed on the next change to what the Manager can
// serve — a cooldown opening or closing, or the verdict moving. The router
// uses it to re-ask PrefersHub after a watch has already been placed.
func (m *Manager) Changed() <-chan struct{} {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.changed
}

func (m *Manager) signalLocked() {
	close(m.changed)
	m.changed = make(chan struct{})
}

func (m *Manager) now() time.Time {
	if m.Verdict != nil && m.Verdict.Now != nil {
		return m.Verdict.Now()
	}
	return time.Now()
}

// PrefersHub reports whether a watch on the pull request should be served by
// the hub, where this Manager can hold an Event Streams stream for it,
// rather than by a broker sub-daemon or straight polling. It never blocks:
// an unknown verdict reads as "no", and a stale one is re-probed in the
// background so the next placement sees the fresh answer.
func (m *Manager) PrefersHub(r Ref) bool {
	if m == nil || m.Verdict == nil {
		return false
	}
	status, _, _, _ := m.Verdict.Peek()
	if status != StatusEnabled || !r.hostEligible() {
		return false
	}
	k := r
	m.mu.Lock()
	until, cooling := m.cooldownUntil[k]
	m.mu.Unlock()
	return !cooling || !m.now().Before(until)
}

// Watch starts keeping a stream open for the pull request, until ctx ends or
// Unwatch is called. It is safe to call for a watch the Manager already
// holds; the existing stream is kept.
func (m *Manager) Watch(ctx context.Context, r Ref) {
	k := r
	m.mu.Lock()
	if _, ok := m.streams[k]; ok {
		m.mu.Unlock()
		return
	}
	wctx, cancel := context.WithCancel(ctx)
	s := &prStream{key: k, cancel: cancel, done: make(chan struct{})}
	m.streams[k] = s
	m.mu.Unlock()
	go m.watch(wctx, s)
}

// Unwatch stops the stream for the pull request and deletes its subscription.
// The deletion runs after the stream has closed, which is the order the API
// requires: deleting a subscription does not close its open streams.
func (m *Manager) Unwatch(r Ref) {
	k := r
	m.mu.Lock()
	s, ok := m.streams[k]
	if ok {
		delete(m.streams, k)
	}
	delete(m.serving, k)
	m.signalLocked()
	m.mu.Unlock()
	if !ok {
		return
	}
	s.cancel()
	go func() {
		<-s.done
		m.mu.Lock()
		id := s.subID
		m.mu.Unlock()
		if id == "" {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		_ = m.Client.Delete(ctx, id)
	}()
}

// Serving reports whether the pull request currently has a stream open.
func (m *Manager) Serving(r Ref) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.serving[r]
}

// WatchCount reports how many pull requests have a stream held or being
// retried. The daemon logs it; tests read it.
func (m *Manager) WatchCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.streams)
}

func (m *Manager) minBackoff() time.Duration {
	if m.RetryMin > 0 {
		return m.RetryMin
	}
	return time.Second
}

func (m *Manager) maxBackoff() time.Duration {
	if m.RetryMax > 0 {
		return m.RetryMax
	}
	return time.Minute
}

func (m *Manager) failThreshold() int {
	if m.FailThreshold > 0 {
		return m.FailThreshold
	}
	return 3
}

func (m *Manager) notFoundCooldown() time.Duration {
	if m.NotFoundCooldown > 0 {
		return m.NotFoundCooldown
	}
	return time.Hour
}

func (m *Manager) limitCooldown() time.Duration {
	if m.LimitCooldown > 0 {
		return m.LimitCooldown
	}
	return 10 * time.Minute
}

func (m *Manager) grace() time.Duration {
	if m.GraceAfterOpen > 0 {
		return m.GraceAfterOpen
	}
	return time.Second
}

func (m *Manager) fallbackName(r Ref) string {
	if m.Fallback != nil {
		if name := m.Fallback(r); name != "" {
			return name
		}
	}
	return "polling"
}

func (m *Manager) logf(format string, args ...any) {
	if m.Log != nil {
		m.Log(fmt.Sprintf(format, args...))
	}
}

// coolDown keeps a pull request off the hub path until the given moment, and
// reports whether that changed.
func (m *Manager) coolDown(k Ref, until time.Time) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	prev, ok := m.cooldownUntil[k]
	if ok && !until.After(prev) {
		return false
	}
	m.cooldownUntil[k] = until
	m.signalLocked()
	return true
}

// clearCooldown returns a pull request to the hub path, reporting whether it
// was away.
func (m *Manager) clearCooldown(k Ref) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.cooldownUntil[k]; !ok {
		return false
	}
	delete(m.cooldownUntil, k)
	m.signalLocked()
	return true
}

// setServing records the announced state and reports whether it changed.
func (m *Manager) setServing(k Ref, serving bool) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.serving[k] == serving {
		return false
	}
	m.serving[k] = serving
	return true
}

// noteFallback logs the move down the chain once per down episode: one line
// per switch, however many failed attempts it takes to come back.
func (m *Manager) noteFallback(s *prStream, reason string) {
	if s.downNoted {
		return
	}
	s.downNoted = true
	to := m.fallbackName(s.key)
	m.logf("%s", m.fallbackLine(s.key, reason))
	if m.Switch != nil {
		m.Switch(s.key, "event-streams", to, reason)
	}
}

// announce reports that a stream serves the pull request: the line and the
// record for the move back up the chain.
func (m *Manager) announce(k Ref) {
	m.logf("gh-monitor: event streams now serving %s", k)
	if m.Switch != nil {
		m.Switch(k, "", "event-streams", "")
	}
}

// fallbackLine builds the one line a watch logs when Event Streams stops
// serving it: which backend now serves the pull request, and why.
func (m *Manager) fallbackLine(k Ref, reason string) string {
	return fmt.Sprintf("gh-monitor: event streams stopped serving %s (%s); %s now serves it", k, reason, m.fallbackName(k))
}

// watch is one pull request's loop. It keeps a subscription and an open
// stream until the watch stops, backing off over failures. Every open stream
// is preceded by a catch-up fetch, because a stream has no replay.
func (m *Manager) watch(ctx context.Context, s *prStream) {
	k := s.key
	defer func() {
		// A watcher that stops on its own must leave the table, or a later
		// Watch for the same pull request would find a dead entry and never
		// start a stream.
		m.mu.Lock()
		if cur := m.streams[k]; cur == s {
			delete(m.streams, k)
		}
		m.mu.Unlock()
		close(s.done)
	}()
	backoff := m.minBackoff()
	failures := 0
	// openAt is when the current stream opened; an event within GraceAfterOpen
	// is covered by the catch-up fetch that opened it.
	var openAt time.Time

	for {
		if ctx.Err() != nil {
			return
		}
		if !k.hostEligible() {
			// Event Streams is GitHub.com only. This is not a failure of the
			// account's probe, so it is stated once and the watcher waits for
			// its watch to end rather than looping.
			m.setServing(k, false)
			m.noteFallback(s, "GitHub Event Streams is GitHub.com only")
			<-ctx.Done()
			return
		}
		status := m.Verdict.Check(ctx, m.Client.Probe, m.Mode == ModeOn)
		if status != StatusEnabled {
			// The account cannot use Event Streams (or GitHub is not
			// reachable to say). Stay parked until the verdict's TTL asks
			// for a re-probe; nothing this pull request does changes an
			// account-level answer.
			m.setServing(k, false)
			reason := "event streams " + status.String()
			if d := strings.TrimSpace(m.Verdict.Details()); d != "" {
				reason += ": " + d
			}
			m.noteFallback(s, reason)
			var wait time.Duration
			if status == StatusDisabled {
				wait = m.Verdict.ttlFor(StatusDisabled)
			} else {
				wait = m.Verdict.ttlFor(StatusUnreachable)
			}
			_, _, _, changed := m.Verdict.Peek()
			timer := time.NewTimer(wait)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			case <-changed:
				timer.Stop()
			}
			continue
		}

		// (Re)create the subscription first: the stream only needs the
		// subscription, but creating it first means the catch-up read opens
		// after every event it could have missed was already queued on the
		// subscription.
		sub, err := m.Client.Subscribe(ctx, k.Owner, k.Repo, k.Number)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			outcome := m.classify(k, "subscribe", err)
			m.setServing(k, false)
			m.noteFallback(s, err.Error())
			if outcome.stop {
				// GitHub refuses this request on its terms, not on the pull
				// request's: retrying cannot fix it, so this watcher ends and
				// the router serves the pull request by its next option.
				m.coolDown(k, m.now().Add(outcome.cooldown))
				return
			}
			failures++
			if failures >= m.failThreshold() {
				m.coolDown(k, m.now().Add(outcome.cooldown))
			}
			if wait := m.waitBefore(ctx, outcome.retryAfter, backoff); !wait {
				return
			}
			backoff = nextBackoff(backoff, m.maxBackoff())
			continue
		}
		m.setSubscription(s, sub.idString())

		// The catch-up read: no replay exists, so anything that happened
		// before this stream opens is only in the pull request itself. It
		// runs with the subscription in hand, so nothing between the read and
		// the stream is lost. The grace window starts here, at the read, so a
		// change that raced the read but produced its event a moment later
		// is not read twice.
		openAt = m.now()
		// Announce only when this stream starts an episode of serving: the
		// first one, or one that follows a served stream. A reopen that
		// belongs to a run of streams ending at once has not served anything
		// yet, and saying so would turn one flapping pull request into a
		// stream of alternating lines.
		if m.setServing(k, true) && failures == 0 {
			s.downNoted = false
			m.announce(k)
		}
		if m.Wake != nil {
			m.Wake(k)
		}

		end, err := m.Client.Stream(ctx, sub.EventsURL, func(ev Event) {
			// The catch-up fetch already read everything up to a moment
			// after the open; an event that raced it needs no second read.
			if m.now().Sub(openAt) < m.grace() {
				return
			}
			m.Wake(k)
		})
		if ctx.Err() != nil {
			return
		}
		// A stream that ends before it had a chance to serve anything is a
		// failure however it ended: GitHub's expiry and access-loss answer
		// (subscription_ended) is normally honoured by resubscribing at once,
		// but a stream that never stayed open must back off, or a pull
		// request whose access is gone resubscribes in a hot loop and spends
		// the account's subscription calls for nothing.
		served := m.now().Sub(openAt) >= m.grace()
		if served {
			backoff = m.minBackoff()
			failures = 0
		}
		if served {
			// A stream that stayed open is the proof the cooldown was
			// waiting for; a quick end must not clear it, or the next open
			// would erase the cooldown the previous failure just set.
			m.clearCooldown(k)
		}
		if end.Outcome == OutcomeSubscriptionEnded && end.Err == nil && served {
			m.setSubscription(s, "")
			continue
		}
		reason := "the stream dropped"
		if end.Err != nil {
			reason = end.Err.Error()
		} else if end.Reason != "" {
			reason = "the stream ended: " + end.Reason
		} else if end.Outcome == OutcomeSubscriptionEnded {
			reason = "the subscription ended as soon as it opened"
		}
		// A stream that broke or asked to be reopened after serving: say once
		// that something else serves the pull request now, then keep it up.
		// One that ended before it could serve anything stays quiet until the
		// failures add up: that is when the pull request really moves off this
		// path, and one line per move is the promise.
		if served {
			m.setServing(k, false)
			m.noteFallback(s, reason)
		} else {
			failures++
			if failures >= m.failThreshold() {
				m.setServing(k, false)
				m.noteFallback(s, reason)
				m.coolDown(k, m.now().Add(m.streamCooldown()))
			}
		}
		if err != nil && m.classify(k, "stream", err).stop {
			return
		}
		if wait := m.waitBefore(ctx, 0, backoff); !wait {
			return
		}
		backoff = nextBackoff(backoff, m.maxBackoff())
	}
}

// streamCooldown is how long a pull request whose streams keep ending at once
// stays off the hub path. Cooldown is the operator-facing knob for both this
// and the subscribe failures.
func (m *Manager) streamCooldown() time.Duration {
	if m.Cooldown > 0 {
		return m.Cooldown
	}
	return 5 * time.Minute
}

// setSubscription records which subscription the watcher holds, so Unwatch
// can delete it after closing the stream.
func (m *Manager) setSubscription(s *prStream, id string) {
	m.mu.Lock()
	s.subID = id
	m.mu.Unlock()
}

// errOutcome is how one error moves the chain.
type errOutcome struct {
	// stop ends this pull request's watcher; nothing it can do now helps.
	stop bool
	// cooldown is how long the pull request stays off the hub path.
	// Zero keeps it on the hub path, retrying.
	cooldown time.Duration
	// retryAfter is the server's own wait instruction, when it gave one.
	retryAfter time.Duration
}

// classify turns an error into how the chain moves: a 403 disables the
// account's verdict (every watcher falls back at once), a 404 and a limit
// 422 cool this pull request down while it keeps retrying, and anything else
// is transient.
func (m *Manager) classify(k Ref, op string, err error) errOutcome {
	var se *statusError
	if !errors.As(err, &se) {
		return errOutcome{}
	}
	switch se.Status {
	case 403:
		// "Event subscriptions are not enabled for this account", or an
		// app credential: both are permanent until GitHub changes the
		// account. Recording it skips the probe and unblocks every other
		// watcher immediately.
		m.Verdict.Record(StatusDisabled, se.Message)
		return errOutcome{}
	case 404:
		return errOutcome{cooldown: m.notFoundCooldown()}
	case 422:
		if strings.Contains(strings.ToLower(se.Message), "limit exceeded") {
			return errOutcome{cooldown: m.limitCooldown()}
		}
		// An invalid resource_url or event type is a bug in this package,
		// not a property of the pull request; retrying cannot fix it.
		return errOutcome{stop: true, cooldown: m.notFoundCooldown()}
	case 503, 429:
		return errOutcome{retryAfter: time.Duration(se.RetryAfter) * time.Second}
	}
	return errOutcome{}
}

// waitBefore sleeps for d, or for the server's instruction when one was
// given, returning false when the watch stopped. A zero d with no
// instruction is no wait at all.
func (m *Manager) waitBefore(ctx context.Context, retryAfter, d time.Duration) bool {
	if retryAfter > 0 {
		d = retryAfter
	}
	if d <= 0 {
		return ctx.Err() == nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// nextBackoff doubles d up to max, with jitter: a fleet of watchers must not
// hammer GitHub in lockstep after one shared outage.
func nextBackoff(d, max time.Duration) time.Duration {
	d *= 2
	if d > max {
		d = max
	}
	// #nosec G404 -- jitter, not a secret.
	jitter := time.Duration(rand.Int63n(int64(d/4) + 1))
	return d - jitter
}
