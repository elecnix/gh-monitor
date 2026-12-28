// Package hub multiplexes one fetch loop per monitored identity across many
// consumers. Each consumer maintains its own baseline snapshot so that
// consumption by one consumer never suppresses delivery to another — the core
// requirement behind gh-monitor issues #34 and #32.
//
// The hub is target-kind agnostic: one poller serves any identity (pull
// request, ref, commit, issue, workflow run, or whole repository), and a
// per-kind trait table says how to distill that kind's raw payload into a
// status, how to fingerprint it for idle backoff, and which fetch tiers it
// honours. The per-poll diff behaviour lives in the monitor package's
// consumers the in-process loops used to share before they were deleted —
// one event vocabulary, one code path (issue #76).
package hub

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"math/rand"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/elecnix/gh-monitor/backend"
	"github.com/elecnix/gh-monitor/internal/monitor"
	"github.com/elecnix/gh-monitor/internal/resolver"
)

// FetchFunc returns the current raw payload for one identity at the given
// query tier (see monitor.QueryTier). The hub shares this single fetch across
// every consumer; each consumer then distills it into its own status with its
// own snapshot options (so per-consumer IgnoredBots are honored) before
// diffing against its own baseline. The tier lets the poller shed low-priority
// surfaces (annotations, reviews, comments) as the shared GraphQL budget runs
// low, keeping status + check outcomes alive.
//
// The concrete type depends on the identity's target kind. Most kinds cross
// this boundary as the wire payload, because their distillation reads the
// subscriber's snapshot options and so has to happen once per subscriber
// here rather than once at the fetch:
//
//	pr     *monitor.PullRequest
//	ref    *monitor.RefQueryResponse
//	commit *monitor.CommitQueryResponse
//	issue  *monitor.IssueQueryResponse
//	repo   *monitor.RepoQueryResponse
//
// A kind whose distillation reads no snapshot options crosses as the
// distilled status instead: the fetch is the only holder of the wire
// payload, so it performs the distillation itself and the hub never learns
// the payload's type (issue #140). `run` is the first such kind:
//
//	run    *monitor.RunStatus
type FetchFunc func(ctx context.Context, id resolver.Identity, tier monitor.QueryTier) (any, error)

// RulesetFunc returns the required status checks for a repository. It is called
// once per PR poller (not per consumer) — rulesets rarely change
// mid-monitoring. When nil, the hub does not compute AwaitingChecks (the
// feature is disabled). It is never called for non-PR kinds: no other kind
// consumes ruleset data.
type RulesetFunc func(owner, repo string) (*monitor.RulesetChecks, error)

// FailedRunLogFetcher fetches the failed-run log snippet for one workflow run.
// It is injected because the fetch goes through the gh CLI, whose client lives
// with the caller (the daemon); without it, failed-run notifications carry no
// log snippet.
type FailedRunLogFetcher func(owner, repo string, runID int) (string, error)

// RESTFallbackFunc reads a pull request over REST when its GraphQL budget is
// spent (issue #123). prev is the poller's last payload for the PR, or nil. It
// returns a payload of the same type the FetchFunc returns for a PR, filled
// the way a monitor.TierStatus fetch is.
type RESTFallbackFunc func(ctx context.Context, id resolver.Identity, prev any) (any, error)

// Option configures optional Hub behaviour.
type Option func(*Hub)

// WithFailedRunLogFetcher installs the daemon-side failed-run log fetcher used
// by run-target subscribers. See FailedRunLogFetcher.
func WithFailedRunLogFetcher(fn FailedRunLogFetcher) Option {
	return func(h *Hub) { h.failedLogs = fn }
}

// WithRESTFallback lets PR pollers read state, mergeability, head commit and
// check outcomes over REST while GraphQL is rate limited. Without it, an
// exhausted GraphQL budget leaves a PR watch degraded until the reset.
func WithRESTFallback(fn RESTFallbackFunc) Option {
	return func(h *Hub) { h.restFallback = fn }
}

// WithPRReadLog records the coverage of each successful PR read, once per
// fetch, even when no events are emitted. The writer must be safe for
// concurrent use by different pollers.
func WithPRReadLog(w io.Writer) Option {
	return func(h *Hub) { h.prReadLog = w }
}

// Count unresolved threads in the response before subscriber filtering.
// A cheaper query that omitted the field did not see a count of zero.
func (h *Hub) logPRRead(id resolver.Identity, tier monitor.QueryTier, raw any) {
	pr, ok := raw.(*monitor.PullRequest)
	if h.prReadLog == nil || !ok || pr == nil {
		return
	}
	count := "unread"
	if tier.HasReviews() {
		n := 0
		for _, thread := range pr.ReviewThreads.Nodes {
			if !thread.IsResolved {
				n++
			}
		}
		count = strconv.Itoa(n)
	}
	_, _ = fmt.Fprintf(h.prReadLog, "gh-monitor: %s: tier=%s unresolved_threads=%s\n", labelFor(keyOf(id), id), tier, count)
}

// WithIdleCeiling overrides the idle-backoff ceiling every poller uses —
// the idlePollCeiling preference (issue #90). It replaces
// monitor.MaxIdleInterval for all targets, broker-healthy or not; a value
// <= 0 keeps the built-in default.
func WithIdleCeiling(ceiling time.Duration) Option {
	return func(h *Hub) { h.idleCeiling = ceiling }
}

// WithPauseWhenBrokerHealthy arms pollWhenBrokerHealthy: false (issue #90).
// While set, timer-driven fetching suspends for the repositories the broker
// demonstrably covers — scheduled API spend exists only as insurance against
// event loss, and a repository with a live wake path needs none. Repositories
// the broker does not cover keep polling normally; see BrokerCoverage for why
// health alone may not speak for them. A degrade resumes polling immediately
// (SetBrokerHealth wakes every poller on the transition), and while paused the
// timer still ticks at roughly the base interval so a missed transition — or a
// lapse in coverage — is noticed within one tick.
func WithPauseWhenBrokerHealthy(pause bool) Option {
	return func(h *Hub) { h.pauseWhenBrokerHealthy = pause }
}

// DefaultWakeDebounce is the window the daemon gives WithWakeDebounce.
const DefaultWakeDebounce = 30 * time.Second

// WithWakeDebounce lets each poller fetch on a wake at most once per window.
// Wakes that arrive inside the window are merged into one trailing fetch at
// its end, so no event goes unread. A broker check_run or check_suite event
// names a repository and no PR, so it wakes every poller watching that
// repository; one CI run posts dozens of them, and without a window each
// one cost every poller a full read. Zero, the default, fetches on every
// wake.
func WithWakeDebounce(window time.Duration) Option {
	return func(h *Hub) { h.wakeDebounce = window }
}

// Hub owns one poller goroutine per identity and fans each fetched snapshot
// out to every subscribed consumer. It is safe for concurrent use.
type Hub struct {
	fetch      FetchFunc
	rulesetFn  RulesetFunc
	failedLogs FailedRunLogFetcher
	interval   time.Duration
	budget     *monitor.BudgetGuard
	// restFallback reads a PR over REST while GraphQL is rate limited; nil
	// disables REST mode.
	restFallback RESTFallbackFunc
	prReadLog    io.Writer
	// idleCeiling is the configured idle-backoff ceiling (idlePollCeiling,
	// issue #90); 0 means monitor.MaxIdleInterval.
	idleCeiling            time.Duration
	pauseWhenBrokerHealthy bool
	wakeDebounce           time.Duration

	// onFetch observes every fetch the hub performs (issue #122). It is nil
	// when nobody is watching. The observer is called with the target, the
	// tier, and whether the read changed anything — a poll that finds
	// nothing changed delivers no update, so only the hub itself can say
	// that it looked and found nothing.
	onFetch FetchObserver

	// onWatch observes poller start and stop, which is how a per-target
	// backend acquires and releases its own resources. Nil when nobody asks.
	onWatch WatchObserver

	// backendFor names the wake path that serves a target right now. The
	// first poll of a watch is the fetch Subscribe runs on attach, which no
	// event woke, so its updates would otherwise read as "polling" even when
	// an event stream is already carrying the target. Nil reads as polling.
	backendFor func(t backend.Target) string

	// beforeAttach, when set, runs in Subscribe just before the consumer is
	// attached to its poller. Tests use it to hold Subscribe at the point
	// where a poller started too early would already have polled.
	beforeAttach func()

	// now is the clock pacing reads; tests replace it.
	now func() time.Time

	// slotMu guards nextSlot, the earliest moment the next paced timer
	// fetch may start (see grantTurn).
	slotMu   sync.Mutex
	nextSlot time.Time

	mu      sync.Mutex
	pollers map[pollerKey]*poller

	// resumes holds watchers' baselines carried over from a predecessor
	// daemon (issue #73 handoff), keyed by the watcher's ResumeID, until the
	// watcher reconnects and claims it.
	resumes map[string]resumeEntry
	// attachSeq orders subscriptions: a later attach owns a ResumeID's stash,
	// so a late write from the image it replaced cannot overwrite it.
	attachSeq uint64

	// brokerMu guards the optional broker-transport health flag and its
	// extended idle-poll ceiling. See SetBrokerHealth and SetBrokerIdleCap.
	brokerMu      sync.RWMutex
	brokerHealthy bool
	// brokerSeen is set once the transport has connected, which tells a
	// reconnect from the first connect.
	brokerSeen    bool
	brokerIdleCap time.Duration // 0 = broker integration not enabled
	// brokerCoverage answers which repositories the wake path actually
	// reaches. nil means "unknown", which covers nothing — see brokerCovers.
	brokerCoverage BrokerCoverage
}

// WatchObserver is told when a poller starts and stops, with the identity the
// poller serves. A backend that needs one stream per watched target — the
// daemon's Event Streams manager holds one per pull request — keys its
// resources off these edges; the hub is the only place that knows when a
// target acquires and loses its last consumer.
//
// The observer runs on whichever goroutine started or stopped the poller, so
// it must not block: the daemon's implementation only starts or cancels a
// stream.
type WatchObserver func(id resolver.Identity, watching bool)

// BackendNamer names the wake path that serves a target at this moment — the
// same value an update's Backend carries. The hub asks it when a watch
// attaches, so the first poll names its backend: the fetch behind it is the
// subscription's initial read, not an event, but it is the higher-priority
// path that will serve everything after it.
type BackendNamer func(t backend.Target) string

// SetBackendNamer installs the namer used for a watch's first poll.
func (h *Hub) SetBackendNamer(fn BackendNamer) {
	h.mu.Lock()
	h.backendFor = fn
	h.mu.Unlock()
}

// servingBackend names the wake path a watch on t is served by, for the first
// poll's stamp.
func (h *Hub) servingBackend(t backend.Target) string {
	h.mu.Lock()
	fn := h.backendFor
	h.mu.Unlock()
	if fn != nil {
		if name := fn(t); name != "" {
			return name
		}
	}
	return backend.BackendPolling
}

// SetWatchObserver installs the observer told when a poller starts and stops.
// Pass nil to remove it. Call before the first Subscribe to see every edge.
func (h *Hub) SetWatchObserver(fn WatchObserver) {
	h.mu.Lock()
	h.onWatch = fn
	h.mu.Unlock()
}

// FetchObserver is notified after every fetch the hub performs (issue #122).
//
// It reports the target that was read, the tier it was read at, whether the
// read changed anything, and the backend whose wake made the fetch run. The observer runs on the poller's goroutine, so
// an implementation must not block: the daemon's writes to the event log are
// a single append under a lock, and a slow disk slows the poller down.
//
// An observer must be safe for concurrent use: several pollers fetch at once.
type FetchObserver func(target backend.Target, tier monitor.QueryTier, changed bool, backendName string, at time.Time)

// WithFetchObserver installs the observer notified after every fetch. Pass
// nil to remove it.
func WithFetchObserver(fn FetchObserver) Option {
	return func(h *Hub) { h.onFetch = fn }
}

// SetFetchObserver installs the observer notified after every fetch, or
// removes it when fn is nil. It exists for the daemon, which learns whether
// the operator turned the event log on only after building the hub.
func (h *Hub) SetFetchObserver(fn FetchObserver) {
	h.mu.Lock()
	h.onFetch = fn
	h.mu.Unlock()
}

// BrokerCoverage reports whether changes to a given repository actually reach
// this daemon through the broker's wake path.
//
// It exists because broker health and broker coverage are different facts and
// only the second one licenses skipping a poll. One connected socket carries
// many repositories' events, and being connected says nothing about which
// repositories publish to it: an org-scoped webhook feeding the broker leaves
// every repository outside that org with no wake path at all, however healthy
// the transport looks. Suppressing those repositories' polling on the strength
// of the connection alone would leave them with neither path — the exact
// "absence read as success" failure the broker transport exists to prevent.
//
// Implementations must be safe for concurrent use. See broker.Coverage for the
// daemon's implementation, which derives coverage from delivered events.
type BrokerCoverage interface {
	Covers(owner, repo string) bool
}

// pollerKey identifies a single poller. Every field a resolver.Identity can
// distinguish on is part of the key: a ref named "main" and a PR numbered 7
// in the same repo are different pollers even though they share owner/repo.
// Owner and repo are lower-cased because GitHub resolves them
// case-insensitively: PrizmalAI/x#1 and PrizmalAi/x#1 are one pull request, and
// a key that told them apart polled it once per spelling.
type pollerKey struct {
	kind   backend.Kind
	owner  string
	repo   string
	number int
	ref    string
	sha    string
	runID  int
}

// keyOf derives a poller key from a resolved identity.
func keyOf(id resolver.Identity) pollerKey {
	kind := backend.Kind(id.Target)
	if kind == "" {
		kind = backend.KindPR
	}
	return pollerKey{
		kind:   kind,
		owner:  strings.ToLower(id.Owner),
		repo:   strings.ToLower(id.Repo),
		number: id.Number,
		ref:    id.Ref,
		sha:    id.CommitSHA,
		runID:  id.RunID,
	}
}

// New creates a Hub. interval is the cadence between background fetches; a
// poller also fetches immediately on start. If interval <= 0 it defaults to
// 60s. rulesetFn is called once when a PR poller starts to determine required
// status checks; pass nil to disable ruleset-aware monitoring. budget, when
// non-nil, makes every poller stretch its cadence as the shared GraphQL
// budget runs low (advisory; rate-limit errors keep their hard backoff).
// Options configure the rest (see Option).
func New(fetch FetchFunc, rulesetFn RulesetFunc, interval time.Duration, budget *monitor.BudgetGuard, opts ...Option) *Hub {
	if interval <= 0 {
		interval = 60 * time.Second
	}
	h := &Hub{
		fetch:     fetch,
		rulesetFn: rulesetFn,
		interval:  interval,
		budget:    budget,
		pollers:   make(map[pollerKey]*poller),
		resumes:   make(map[string]resumeEntry),
		now:       time.Now,
	}
	for _, opt := range opts {
		opt(h)
	}
	return h
}

// snapshotOptionsFor turns a watch's options into the snapshot options every
// consumer of that watch distills with.
//
// The annotation filters are PARSED here rather than taken as strings, so
// "none" keeps meaning "report no annotations" on the far side of the wire:
// a filter that reached the daemon as a bare list of names would lose the
// distinction between "these checks" and "no checks at all". An empty option
// leaves the filter unset, which is the default — every check, every level
// the caller asked for.
//
// Both the watch path and the one-shot read go through here, so the two can
// never drift apart in what they filter.
func snapshotOptionsFor(opts backend.WatchOptions) monitor.SnapshotOptions {
	snapOpts := monitor.SnapshotOptions{IgnoredBots: opts.IgnoredAuthors}
	if len(opts.AnnotationLevels) > 0 {
		if levels, err := monitor.ParseAnnotationLevels(strings.Join(opts.AnnotationLevels, ",")); err == nil {
			snapOpts.AnnotationLevels = levels
		}
	}
	if len(opts.AnnotationChecks) > 0 || len(opts.AnnotationExcludeChecks) > 0 {
		if checks, err := monitor.ParseAnnotationChecks(strings.Join(opts.AnnotationChecks, ",")); err == nil {
			excluded := monitor.ParseAnnotationExclude(strings.Join(opts.AnnotationExcludeChecks, ","))
			// ExcludedNames: the deny list travels in its own accessor, because
			// Names() is the allow list and would exclude exactly what was allowed.
			snapOpts.AnnotationChecks = monitor.NewAnnotationFilter(checks.Names(), excluded.ExcludedNames())
		}
	}
	return snapOpts
}

// Subscribe registers a consumer for the target named by t and returns a
// channel of updates plus a cancel function. The consumer receives the
// poller's current snapshot immediately (as a first-poll against an empty
// baseline — or against opts.Baseline when resuming a named instance), then
// deltas on every subsequent fetch. Each consumer keeps its own baseline and
// its own snapshot filters, so one consumer never affects another.
//
// The hub emits backend.Update, not rendered notifications: it shares a fetch,
// it does not decide how anything reads. Rendering belongs to whoever owns the
// user's templates, which is the process the operator ran.
//
// cancel() detaches the consumer; the underlying poller stops once its last
// consumer leaves. cancel is idempotent and safe to call from multiple
// goroutines.
func (h *Hub) Subscribe(ctx context.Context, t backend.Target, opts backend.WatchOptions) (<-chan backend.Update, func()) {
	identity := monitor.IdentityOf(t)
	key := keyOf(identity)
	traits := traitsFor(key.kind)

	// A caller's baseline is the watcher's last known state, at least the head
	// sha. One that carries no observation (a status of another shape, or an
	// empty one) is not a baseline: restoring it would diff the next fetch
	// against an empty status and report the target's whole state as changed,
	// including a new commit for an unchanged head. The watch starts fresh
	// instead, and its first poll is not an event.
	if opts.Baseline != "" && !baselineObserved(key.kind, opts.Baseline) {
		opts.Baseline = ""
	}
	// callerBaselineWon records that the subscription resumes from the
	// watcher's own last known state. That state is newer than any snapshot
	// this poller cached: the watch was served through another path in
	// between, which is why the baseline exists. The cache must not be
	// delivered to it, or the older snapshot is diffed against the newer
	// baseline and a head the watcher already saw is reported again as new
	// (Cite, PR #262). The next fetch is the first observation it needs.
	callerBaselineWon := opts.Baseline != "" && baselineApplied(key.kind)

	h.mu.Lock()
	p := h.pollers[key]
	if p == nil {
		p = newPoller(h, identity, h.interval)
		h.pollers[key] = p
	}
	// A poller restored from a handoff already exists but has not started;
	// whether fresh or restored, it starts with its first subscriber. The
	// goroutine is launched only once that subscriber is attached (below): the
	// poller broadcasts a tier-shed notice on its first poll, and nothing
	// replays a notice to a subscriber that attached afterwards (issue #190).
	start := !p.started
	p.started = true
	h.mu.Unlock()

	// The consumer only needs enough run configuration to diff and to stamp
	// the updates it emits; templates never reach the daemon.
	ro := monitor.RunOptions{Identity: identity}
	ro.Prefs.RetriggerComments = opts.RepeatUnresolved

	snapOpts := snapshotOptionsFor(opts)

	sub := &sub{
		distill:    traits.distill(t, opts),
		handle:     traits.consumer(h, ro, opts),
		cursorOf:   traits.cursorOf,
		snapOpts:   snapOpts,
		snapshotCh: make(chan snapshot, 1),
		noticeWake: make(chan struct{}, 1),
		out:        make(chan backend.Update, 16),
		done:       make(chan struct{}),
		resumeID:   opts.ResumeID,
		target:     t,
		watchOpts:  opts,
		hub:        h,
	}

	// A newer subscription of a ResumeID owns that ID's stash, which is what
	// keeps a late stash from an older, still-attached subscription of the
	// same watch from overwriting the successor's fresher baseline (issue
	// #216). The sequence is assigned before the claim below, so the claim
	// records this subscription as the owner.
	h.mu.Lock()
	h.attachSeq++
	sub.seq = h.attachSeq
	h.mu.Unlock()

	// A watcher reconnecting after a daemon handoff claims the baseline its
	// predecessor's daemon held for it, so it resumes diffing where it left
	// off instead of replaying what it already reported (issue #73).
	if opts.ResumeID != "" {
		// takeResume locks h.mu itself: several watchers reconnecting at once
		// after a handoff is the normal case, and an unsynchronised delete is a
		// fatal map race that takes the whole daemon down. It also drops the
		// stash either way: whichever baseline wins below is the one a later
		// reconnect must resume from.
		raw, claimed := h.takeResume(opts.ResumeID)
		switch {
		case callerBaselineWon:
			// The caller's baseline is the watcher's last known state, and a
			// watch served through another path (the covered sub-daemon) sees
			// states this daemon's stash never did. Restoring the older stash
			// over it would report what the watcher already saw as new, the
			// false new-commit of the 2026-12-04 handoff. Seat the newer
			// baseline so the next bare reconnect resumes from it too.
			h.stashResumeAs(sub, json.RawMessage(opts.Baseline))
		case claimed && len(raw) > 0:
			st := newStatusForKind(key.kind)
			if err := json.Unmarshal(raw, st); err == nil && statusObserved(st) {
				sub.handle.restore(st)
				// The claimant owns the ID from here: re-seat the baseline it
				// claimed under this subscription's sequence, so a late stash
				// from the image this one replaced cannot win (issue #216).
				h.stashResumeAs(sub, raw)
			}
		}
	}
	go sub.loop()

	if h.beforeAttach != nil {
		h.beforeAttach()
	}

	// The serving path names the backlog handed over below: it is the path
	// the watch will be carried by, not necessarily the one that ran the last
	// fetch. Resolved before the poller's lock so the two never nest.
	servingVia := h.servingBackend(t)

	// Use the poller's cached ruleset (fetched once on first run).
	p.mu.Lock()
	// Start at the poller's current tier. A poller restored from a handoff
	// may already be at TierFull, in which case applyTier never fires for
	// this sub — and distilling its snapshots at the zero tier would silently
	// shed comments and reviews exactly as if the budget had run out.
	sub.setSnapOpts(func(o *monitor.SnapshotOptions) {
		if p.ruleset != nil && p.ruleset.Error == "" {
			o.RulesetChecks = p.ruleset
		}
		o.Tier = p.tier
	})
	p.subs[sub] = struct{}{}
	// A watcher that joins while the poller reads over REST gets the mode
	// notice too, since the switch happened before it subscribed.
	if p.restNotice != nil {
		sub.notify(backend.Update{Target: monitor.TargetOf(p.identity), Event: *p.restNotice, At: time.Now()})
	}
	if p.latest != nil && !callerBaselineWon {
		select {
		case sub.snapshotCh <- snapshot{raw: p.latest, via: servingVia}:
		default:
		}
	}
	p.mu.Unlock()

	// The poller starts only once its first subscriber is attached, never
	// before: run() fetches at once, so starting it earlier raced that first
	// fetch against the registration above. A poller broadcasts a fetch error
	// to whoever is attached when it happens, and nothing replays a degraded
	// notice afterwards — unlike a snapshot, which Subscribe hands over from
	// p.latest — so a first fetch that failed with no subscriber attached
	// degraded silently and stayed silent until the error backoff expired (up
	// to 300s). That is exactly the blindness the degraded broadcast exists to
	// announce.
	if start {
		h.mu.Lock()
		obs := h.onWatch
		h.mu.Unlock()
		if obs != nil {
			obs(identity, true)
		}
		go p.run()
	}

	var once sync.Once
	cancel := func() {
		once.Do(func() { h.detach(key, p, sub) })
	}
	// Also detach when the caller's context is cancelled.
	go func() {
		select {
		case <-ctx.Done():
			cancel()
		case <-sub.done:
		}
	}()
	return sub.out, cancel
}

// SubscribePR registers a consumer for the pull request named by t. It is a
// thin wrapper over Subscribe, kept because it reads better at call sites
// that only ever watch pull requests.
func (h *Hub) SubscribePR(ctx context.Context, t backend.Target, opts backend.WatchOptions) (<-chan backend.Update, func()) {
	return h.Subscribe(ctx, t, opts)
}

// Refresh triggers one immediate fetch+fanout for the poller backing the
// given identity, bypassing the interval timer. It is a no-op (returning
// nil) if no consumer is currently subscribed to that identity. The fetch
// runs on the poller goroutine, so Refresh returns as soon as the fetch is
// queued, not when it completes.
func (h *Hub) Refresh(id resolver.Identity) error {
	key := keyOf(id)
	h.mu.Lock()
	p := h.pollers[key]
	h.mu.Unlock()
	if p == nil {
		return nil
	}
	wakeOnce(p.wake)
	return nil
}

// RefreshVia is Refresh, recording on every update the fetch produces that
// the named backend's event asked for it. It is how an Event Streams event
// and a broker event each stamp the updates they wake, so a log can say which
// backend served each one.
func (h *Hub) RefreshVia(via string, id resolver.Identity) error {
	key := keyOf(id)
	h.mu.Lock()
	p := h.pollers[key]
	h.mu.Unlock()
	if p == nil {
		return nil
	}
	p.requestFetch(via)
	return nil
}

// requestFetch queues a wake that names the backend asking for it. A wake
// already queued loses to the first one: the poller records that backend
// before it fetches, and a second wake arriving before the fetch starts
// would race the record for no benefit — one fetch serves both.
func (p *poller) requestFetch(via string) {
	p.mu.Lock()
	if p.pendingVia == "" {
		p.pendingVia = via
	}
	p.mu.Unlock()
	wakeOnce(p.wake)
}

// RefreshPR is Refresh restricted (by name) to pull-request identities.
func (h *Hub) RefreshPR(id resolver.Identity) error { return h.Refresh(id) }

// RefreshRepo wakes every currently-subscribed poller for owner/repo, whatever
// kind each watches. It exists for broker events that name a repository but no
// specific target — check_run and check_suite events are keyed by commit SHA,
// not PR number, so there is nothing to filter client-side by (the module
// README's pr_number guidance only applies when an event carries one).
// Refreshing every actively-watched target in that repository is still far
// cheaper than the polling this transport replaces, and it stays
// authoritative: nothing is inferred from the fact the event fired, only that
// a fetch should run now instead of waiting for the next tick.
func (h *Hub) RefreshRepo(owner, repo string) { h.RefreshRepoVia("", owner, repo) }

// RefreshRepoVia is RefreshRepo naming the backend whose event asked for the
// read, so the updates it wakes are stamped with it.
func (h *Hub) RefreshRepoVia(via, owner, repo string) {
	h.mu.Lock()
	var keys []pollerKey
	for k := range h.pollers {
		if k.owner == owner && k.repo == repo {
			keys = append(keys, k)
		}
	}
	h.mu.Unlock()
	for _, k := range keys {
		_ = h.RefreshVia(via, resolver.Identity{
			Owner: k.owner, Repo: k.repo, Target: string(k.kind),
			Number: k.number, Ref: k.ref, CommitSHA: k.sha, RunID: k.runID,
		})
	}
}

// Once performs a single fetch of the target and emits its current actionable
// state — the hub's equivalent of the deleted in-process WatchOnce paths. It fetches
// once at the full tier, distills with the caller's snapshot options, diffs
// against opts.Baseline (empty means an empty baseline, which is a
// first-poll), and closes the returned channel when done. No poller is
// started and nothing is cached: a Once never affects a concurrent Subscribe,
// and vice versa.
func (h *Hub) Once(ctx context.Context, t backend.Target, opts backend.WatchOptions) <-chan backend.Update {
	identity := monitor.IdentityOf(t)
	traits := traitsFor(keyOf(identity).kind)

	ro := monitor.RunOptions{Identity: identity}
	ro.Prefs.RetriggerComments = opts.RepeatUnresolved

	snapOpts := snapshotOptionsFor(opts)
	if h.rulesetFn != nil && keyOf(identity).kind == backend.KindPR {
		if rs, err := h.rulesetFn(identity.Owner, identity.Repo); err == nil && rs != nil && rs.Error == "" {
			snapOpts.RulesetChecks = rs
		}
	}

	out := make(chan backend.Update, 16)
	go func() {
		defer close(out)
		h.mu.Lock()
		fetch := h.fetch
		h.mu.Unlock()

		// fetchTier is the tier the read actually ran at. It is tracked
		// separately from snapOpts.Tier (the tier the snapshot is distilled
		// at) because the two differ: a read that falls back to REST ran at
		// the status tier, and a read that succeeded on the first try ran at
		// the full tier. The observer must be told the tier that was paid
		// for, not the zero value of the snapshot's tier field.
		fetchTier := monitor.TierFull
		raw, err := fetch(ctx, identity, monitor.TierFull)
		if err != nil && monitor.IsRateLimitError(err) && keyOf(identity).kind == backend.KindPR && h.restFallback != nil {
			// GraphQL is rate limited: answer from REST, as a poller would,
			// and say so before the events.
			resetAt := time.Time{}
			if h.budget != nil {
				resetAt, _ = h.budget.GraphQLExhausted(identity.Host, time.Now())
			}
			if restRaw, restErr := h.restFallback(ctx, identity, nil); restErr == nil && restRaw != nil {
				raw, err = restRaw, nil
				snapOpts.Tier = monitor.TierStatus
				fetchTier = monitor.TierStatus
				out <- backend.Update{
					Target: monitor.TargetOf(identity),
					Event:  restModeNotice(labelFor(keyOf(identity), identity), resetAt, time.Time{}),
					At:     time.Now(),
					Source: backend.SourceHub,
				}
			}
		}
		if err != nil {
			// A one-shot read has no next poll to recover on, so a fetch
			// error is the answer: report it as degraded and stop. The
			// blind-surface list tells the caller which guarantees this one
			// read failed to deliver (issue #98).
			out <- backend.Update{
				Target: monitor.TargetOf(identity),
				Event: backend.Event{
					Type:             backend.EventDegraded,
					DegradedSurface:  "graphql",
					DegradedMessage:  err.Error(),
					DegradedSurfaces: blindSurfaces(keyOf(identity).kind),
				},
				At:     time.Now(),
				Source: backend.SourceHub,
			}
			return
		}
		h.logPRRead(identity, fetchTier, raw)
		// A one-shot read is a fetch too, and it is the most expensive one
		// a watch makes: it runs at the full tier, and it is the backlog
		// every routed watch pays for (issue #122). The observer is told
		// about it like any other fetch, so the log shows the cost.
		//
		// A one-shot read has no previous observation to compare against,
		// so it always counts as a change: it learned the target's state.
		h.mu.Lock()
		onFetch := h.onFetch
		h.mu.Unlock()
		servingVia := h.servingBackend(t)
		if onFetch != nil {
			onFetch(monitor.TargetOf(identity), fetchTier, true, servingVia, time.Now())
		}

		distill := traits.distill(t, opts)
		handle := traits.consumer(h, ro, opts)
		cursorOf := traits.cursorOf
		via := servingVia
		emit := func(u backend.Update) {
			if cursorOf != nil {
				u.Cursor = cursorOf(raw)
			}
			u.Source = backend.SourceHub
			u.Backend = via
			select {
			case out <- u:
			case <-ctx.Done():
			}
		}
		add, flush := backend.Batch(emit)
		handle.consume(distill(raw, snapOpts), add)
		flush()
	}()
	return out
}

// SetBrokerIdleCap enables broker-aware cadence stretching: for a repository
// the broker covers (healthy transport per SetBrokerHealth, and coverage per
// SetBrokerCoverage), a poller's idle backoff is allowed to grow past
// monitor.MaxIdleInterval up to cap instead — polling becomes a rare safety
// net because a real change now wakes the poller immediately via
// Refresh/RefreshRepo. A poller whose repository is not covered keeps the
// normal ceiling: nothing will wake it early, so nothing may lengthen its
// blind window. Call once at daemon startup, before any broker events arrive.
// cap <= 0 disables the override entirely.
func (h *Hub) SetBrokerIdleCap(cap time.Duration) {
	h.brokerMu.Lock()
	h.brokerIdleCap = cap
	h.brokerMu.Unlock()
}

// SetBrokerCoverage installs the oracle that decides, per repository, whether
// the broker wake path is actually answering for it. Call once at daemon
// startup, before any broker events arrive.
//
// Until one is installed — and for every repository an installed one does not
// vouch for — the hub treats coverage as absent and keeps polling normally,
// whatever the transport's health. Unknown coverage must never read as full
// coverage: that reading is what let a single connected broker silence
// repositories it had never carried an event for.
func (h *Hub) SetBrokerCoverage(c BrokerCoverage) {
	h.brokerMu.Lock()
	h.brokerCoverage = c
	h.brokerMu.Unlock()
}

// brokerCovers reports whether the broker wake path is currently answering for
// owner/repo: the transport is healthy *and* coverage vouches for that
// specific repository. It is the single gate for every cadence decision the
// broker is allowed to influence, so health can never speak for a repository
// coverage says nothing about.
func (h *Hub) brokerCovers(owner, repo string) bool {
	h.brokerMu.RLock()
	healthy, coverage := h.brokerHealthy, h.brokerCoverage
	h.brokerMu.RUnlock()
	return healthy && coverage != nil && coverage.Covers(owner, repo)
}

// BrokerCovers reports whether the broker wake path is currently answering
// for a repository: its transport healthy and its coverage vouching for that
// repository. A frontend that falls back from another wake path uses it to
// say whether the broker or plain polling now serves a watch.
func (h *Hub) BrokerCovers(owner, repo string) bool { return h.brokerCovers(owner, repo) }

// SetBrokerHealth records the broker transport's connection state. It tells no
// subscriber: a connection that drops and heals within seconds is not news, and
// a notice per drop taught readers to ignore the one that matters (issue #268).
// The daemon announces an outage that lasts through BroadcastNotice.
//
// The silence holds because no change is lost to it. Every transition reads:
//
//   - Losing the connection wakes every poller, so the safety net re-engages
//     now rather than at a tick scheduled while the wake path looked live. With
//     pollWhenBrokerHealthy: false (issue #90) that tick can be arbitrarily far
//     away. nextDelay stops honouring the extended idle cap on its next call.
//   - Regaining it wakes the pollers whose repositories the broker covers. An
//     event sent while the connection was down is not replayed, and those are
//     the pollers that would otherwise wait for one. The first connect of a
//     daemon has no gap to close, so it wakes nobody.
//
// The poller's wake debounce spaces these reads when the connection flaps.
//
// Health is necessary but never sufficient for suppressing a poll: a healthy
// transport only affects the cadence of repositories SetBrokerCoverage vouches
// for.
func (h *Hub) SetBrokerHealth(healthy bool) {
	h.brokerMu.Lock()
	changed := h.brokerHealthy != healthy
	reconnected := changed && healthy && h.brokerSeen
	h.brokerHealthy = healthy
	h.brokerSeen = h.brokerSeen || healthy
	h.brokerMu.Unlock()
	switch {
	case changed && !healthy:
		h.wakePollers(func(*poller) bool { return true })
	case reconnected:
		h.wakePollers(func(p *poller) bool { return h.brokerCovers(p.key.owner, p.key.repo) })
	}
}

// wakePollers queues a refresh wake on every active poller that want accepts.
// The sends do not block: a poller in the middle of a fetch picks the wake up on
// its next loop iteration.
func (h *Hub) wakePollers(want func(*poller) bool) {
	h.mu.Lock()
	pollers := make([]*poller, 0, len(h.pollers))
	for _, p := range h.pollers {
		pollers = append(pollers, p)
	}
	h.mu.Unlock()
	for _, p := range pollers {
		if want(p) {
			wakeOnce(p.wake)
		}
	}
}

// BrokerHealthy reports the broker transport's last-known health and its
// configured extended idle cap (0 when SetBrokerIdleCap was never called,
// meaning the override never applies even if healthy is true).
func (h *Hub) BrokerHealthy() (healthy bool, idleCap time.Duration) {
	h.brokerMu.RLock()
	defer h.brokerMu.RUnlock()
	return h.brokerHealthy, h.brokerIdleCap
}

// BroadcastNotice sends one notice to every subscriber of every active
// poller. The daemon uses it for the broker transport's outage and recovered
// notices (issue #223), which say that a watch is served by polling for the
// time being, and when that ended. The notice is a degraded-type update that
// carries only its text.
func (h *Hub) BroadcastNotice(notice string) {
	h.broadcastAll(monitor.Event{
		Type:   monitor.EventDegraded,
		Notice: notice,
	})
}

// broadcastAll fans an event out to every subscriber of every active
// poller — used for hub-wide notices (a broker outage) rather than a single
// poller's own degraded/tier-shed broadcasts.
func (h *Hub) broadcastAll(ev monitor.Event) {
	h.mu.Lock()
	pollers := make([]*poller, 0, len(h.pollers))
	for _, p := range h.pollers {
		pollers = append(pollers, p)
	}
	h.mu.Unlock()
	for _, p := range pollers {
		p.broadcast(ev)
	}
}

// Stop tears down every poller. It is safe to call multiple times.
func (h *Hub) Stop() {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, p := range h.pollers {
		p.stop()
	}
	h.pollers = map[pollerKey]*poller{}
}

// detach removes a subscriber from its poller and stops the poller when it has
// no consumers left.
func (h *Hub) detach(key pollerKey, p *poller, s *sub) {
	close(s.done)
	h.stashResume(s)
	var empty bool
	p.mu.Lock()
	delete(p.subs, s)
	empty = len(p.subs) == 0
	p.mu.Unlock()
	if !empty {
		return
	}
	p.stop()
	h.mu.Lock()
	removed := h.pollers[key] == p
	if removed {
		delete(h.pollers, key)
	}
	obs := h.onWatch
	h.mu.Unlock()
	if removed && obs != nil {
		obs(p.identity, false)
	}
}

// stashResume records a watcher's baseline under its ResumeID, so a watcher
// that comes back with the same ID resumes diffing where it stopped. It runs
// after every batch a watcher was shown and once more when it detaches.
//
// A resident watch replaces itself with an upgraded binary while the daemon
// keeps running (issue #216), so the reconnect lands on THIS daemon, not a
// successor. The resume table was populated only by a handoff adoption, and
// the daemon can notice a dropped connection late: without a stash from the
// batch itself, the reconnecting watcher looked like a fresh one and ran a
// second first poll over what it had already reported.
func (h *Hub) stashResume(s *sub) {
	if s.resumeID == "" {
		return
	}
	s.mu.Lock()
	st := s.handle.baseline()
	s.mu.Unlock()
	if st == nil {
		return
	}
	b, err := json.Marshal(st)
	if err != nil || len(b) == 0 {
		return
	}
	h.stashResumeAs(s, b)
}

// stashResumeAs records baseline for s, unless a newer subscription of the
// same ResumeID already owns it. Subscription sequence decides: the watch
// image that replaced this one attached later, so its baseline is the one a
// future reconnect must resume from (issue #216).
func (h *Hub) stashResumeAs(s *sub, baseline json.RawMessage) {
	if s.resumeID == "" || len(baseline) == 0 {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if cur, ok := h.resumes[s.resumeID]; ok && cur.ownerSeq > s.seq {
		return
	}
	h.resumes[s.resumeID] = resumeEntry{
		state: ResumeState{
			ResumeID: s.resumeID,
			Target:   s.target,
			Options:  s.watchOpts,
			Baseline: baseline,
		},
		expires:  time.Now().Add(resumeTTL),
		ownerSeq: s.seq,
	}
}

// ---------------------------------------------------------------------------
// Per-kind traits
// ---------------------------------------------------------------------------

// kindTraits tells the hub everything kind-specific about a target: how to
// distill a raw payload into a per-consumer status, how to build that
// consumer's diff engine, how to fingerprint a raw payload for idle backoff,
// and which fetch tiers the kind's queries honour. Everything else — poller
// lifecycle, fan-out, backoff, degraded broadcasts — is shared.
type kindTraits struct {
	// distill returns the per-subscriber distillation. It may close over the
	// target and watch options (repo targets clip by the subscriber's cursor
	// position; PR targets carry annotation levels and ruleset checks).
	distill func(t backend.Target, opts backend.WatchOptions) func(raw any, snapOpts monitor.SnapshotOptions) backend.Status

	// consumer builds the subscriber's diff engine — one of the monitor
	// package's per-kind consumers — wrapped in a kind-agnostic handle. The
	// handle's consume closure returns true when the target reached a
	// terminal state; its baseline accessors exist for the upgrade handoff
	// (issue #73).
	consumer func(h *Hub, ro monitor.RunOptions, opts backend.WatchOptions) consumerHandle

	// fingerprint covers every field the kind's diff can fire on. It runs on
	// the poller's raw payload once per fetch.
	fingerprint func(raw any) string

	// tiered reports whether the kind's fetch honours query tiers.
	tiered bool

	// inFlight, when non-nil, reports whether what the last fetch produced
	// shows work that has not finished: a check on the head commit, or the
	// workflow run itself. A kind without checks leaves it nil.
	inFlight func(fetched any) bool

	// cursorOf, when non-nil, extracts the opaque resume token an update
	// should carry so the client can persist its cursor (repo targets:
	// the latest createdAt in the response).
	cursorOf func(raw any) string
}

// consumerHandle is one subscriber's diff engine: the consume closure over a
// typed monitor consumer, plus the baseline access the upgrade handoff needs
// (issue #73) — baseline reads the last state shown to this watcher, restore
// seeds it so a reconnecting watcher resumes where its predecessor's stream
// left off instead of replaying what it already reported.
type consumerHandle struct {
	consume  func(curr backend.Status, emit func(backend.Update)) bool
	baseline func() backend.Status
	restore  func(backend.Status)
}

// newHandle wraps a constructed typed consumer into a consumerHandle,
// optionally seeding its baseline from stored JSON (the WatchOptions.Baseline
// resume path, issue #32).
func newHandle[S any, P interface {
	*S
	backend.Status
}](c interface {
	Consume(P, func(backend.Update)) bool
	RestoreBaseline(P)
	Snapshot() P
}, baseline string) consumerHandle {
	if baseline != "" {
		var stored S
		if err := json.Unmarshal([]byte(baseline), &stored); err == nil {
			c.RestoreBaseline(&stored)
		}
	}
	return consumerHandle{
		consume:  consumeVia(c),
		baseline: func() backend.Status { return c.Snapshot() },
		restore:  func(st backend.Status) { c.RestoreBaseline(st.(P)) },
	}
}

// newStatusForKind returns the zero-valued distilled status for a kind, so a
// handoff-carried baseline (JSON) can be decoded without knowing the kind at
// the call site.
func newStatusForKind(kind backend.Kind) backend.Status {
	switch kind {
	case backend.KindRef, backend.KindCommit:
		return &monitor.RefStatus{}
	case backend.KindIssue:
		return &monitor.IssueStatus{}
	case backend.KindRun:
		return &monitor.RunStatus{}
	case backend.KindRepo:
		return &monitor.RepoStatus{}
	default:
		return &monitor.PRStatus{}
	}
}

// baselineApplied reports whether the consumer for kind is seeded from
// WatchOptions.Baseline. The run and repo diff engines are not: their watches
// carry no caller baseline today, so a non-empty one there must not displace
// the resume stash either (Cite, PR #262).
func baselineApplied(kind backend.Kind) bool {
	switch kind {
	case backend.KindRun, backend.KindRepo:
		return false
	default:
		return true
	}
}

// statusObserved reports whether a decoded baseline carries an observation of
// the target: its identifying state is set. A status that decoded but observed
// nothing is not a baseline; restoring it would diff the next fetch against an
// empty status and report the whole target as changed (the false new-commit
// after the 2026-12-04 handoff). Kinds whose status carries no head keep their
// previous behaviour.
func statusObserved(st backend.Status) bool {
	switch v := st.(type) {
	case *monitor.PRStatus:
		return v.LastCommit.Oid != ""
	case *monitor.RefStatus:
		return v.Oid != ""
	default:
		return true
	}
}

// baselineObserved decodes a caller-supplied baseline for kind and reports
// whether it carries an observation. A baseline this build cannot decode is
// not one it can resume from.
func baselineObserved(kind backend.Kind, baseline string) bool {
	st := newStatusForKind(kind)
	if err := json.Unmarshal([]byte(baseline), st); err != nil {
		return false
	}
	return statusObserved(st)
}

// zeroFetched returns a zero value of whatever a fetch for this kind
// produces: for most kinds the wire payload the hub still receives, for a
// kind that distils at the source (run) the status itself. A handoff-carried
// snapshot (JSON) decodes into it.
func zeroFetched(kind backend.Kind) any {
	switch kind {
	case backend.KindRef:
		return &monitor.RefQueryResponse{}
	case backend.KindCommit:
		return &monitor.CommitQueryResponse{}
	case backend.KindIssue:
		return &monitor.IssueQueryResponse{}
	case backend.KindRepo:
		return &monitor.RepoQueryResponse{}
	case backend.KindRun:
		// The run fetch already distilled: what crosses the boundary is the
		// status, so the same zero value newStatusForKind names serves both
		// tables (issue #140).
		return newStatusForKind(kind)
	default: // backend.KindPR
		return &monitor.PullRequest{}
	}
}

// traitsFor returns the trait table for a target kind. The per-kind pieces
// are named package functions (below) rather than inline closures so each
// appears exactly once — the duplicate-code detector reads this table, and
// so should you.
func traitsFor(kind backend.Kind) kindTraits {
	switch kind {
	case backend.KindRef:
		return kindTraits{
			distill:     plainDistill(distillRef),
			consumer:    refCommitConsumer,
			fingerprint: fingerprintRefResp,
			tiered:      true,
			inFlight:    refChecksInFlight,
		}
	case backend.KindCommit:
		return kindTraits{
			distill:     plainDistill(distillCommit),
			consumer:    refCommitConsumer,
			fingerprint: fingerprintCommitResp,
			tiered:      true,
			inFlight:    commitChecksInFlight,
		}
	case backend.KindIssue:
		return kindTraits{
			distill: snapDistill(distillIssue),
			consumer: func(_ *Hub, ro monitor.RunOptions, opts backend.WatchOptions) consumerHandle {
				return newHandle(monitor.NewIssueConsumer(ro), opts.Baseline)
			},
			fingerprint: fingerprintIssueResp,
		}
	case backend.KindRun:
		return kindTraits{
			// A run's distillation reads no snapshot options, so the fetch
			// already did it (issue #140). There is nothing here to derive
			// per subscriber.
			distill: snapDistill(alreadyDistilled),
			consumer: func(h *Hub, ro monitor.RunOptions, _ backend.WatchOptions) consumerHandle {
				c := monitor.NewRunConsumer(ro)
				// The failed-run log snippet is fetched through the gh CLI,
				// which lives on the daemon side of the wire; the consumer
				// only needs the distilled detail.
				c.FailedLogDetail = h.failedRunLogDetail(ro.Identity)
				return newHandle(c, "")
			},
			fingerprint: fingerprintRunStatus,
			inFlight:    runInFlight,
		}
	case backend.KindRepo:
		return kindTraits{
			distill:     repoDistill,
			consumer:    repoConsumerHandle,
			fingerprint: fingerprintRepoResp,
			cursorOf:    repoCursor,
		}
	default: // backend.KindPR
		return kindTraits{
			distill: snapDistill(distillPR),
			consumer: func(_ *Hub, ro monitor.RunOptions, opts backend.WatchOptions) consumerHandle {
				return newHandle(monitor.NewPRConsumer(ro), opts.Baseline)
			},
			fingerprint: func(raw any) string {
				return monitor.Fingerprint(raw.(*monitor.PullRequest))
			},
			tiered:   true,
			inFlight: prChecksInFlight,
		}
	}
}

// plainDistill adapts a distillation that ignores the snapshot options (all
// kinds except PR and issue) to the trait signature.
func plainDistill(fn func(raw any) backend.Status) func(backend.Target, backend.WatchOptions) func(any, monitor.SnapshotOptions) backend.Status {
	return snapDistill(func(raw any, _ monitor.SnapshotOptions) backend.Status {
		return fn(raw)
	})
}

// snapDistill adapts a distillation that reads the subscriber's snapshot
// options (PR: annotation levels; issue: ignored bots) to the trait
// signature.
func snapDistill(fn func(raw any, snapOpts monitor.SnapshotOptions) backend.Status) func(backend.Target, backend.WatchOptions) func(any, monitor.SnapshotOptions) backend.Status {
	return func(_ backend.Target, _ backend.WatchOptions) func(any, monitor.SnapshotOptions) backend.Status {
		return fn
	}
}

func distillRef(raw any) backend.Status {
	return monitor.SnapshotRef(raw.(*monitor.RefQueryResponse).Repository.Ref)
}

func distillCommit(raw any) backend.Status {
	return monitor.SnapshotCommit(raw.(*monitor.CommitQueryResponse).Repository.Object)
}

func distillIssue(raw any, snapOpts monitor.SnapshotOptions) backend.Status {
	return monitor.SnapshotIssue(raw.(*monitor.IssueQueryResponse).Repository.Issue,
		monitor.SnapshotOptions{IgnoredBots: snapOpts.IgnoredBots})
}

// alreadyDistilled is the distillation for a kind whose fetch ships the
// distilled status rather than a wire payload (issue #140): the status is
// what arrived, and a kind in that position reads no snapshot options, so
// there is nothing to re-derive per subscriber.
func alreadyDistilled(fetched any, _ monitor.SnapshotOptions) backend.Status {
	return fetched.(backend.Status)
}

func distillPR(raw any, snapOpts monitor.SnapshotOptions) backend.Status {
	return monitor.Snapshot(raw.(*monitor.PullRequest), snapOpts)
}

// repoDistill distills a repo response, clipping it to the subscriber's
// cursor position first. An empty Since means "no cursor": everything is
// surfaced. A named instance with no cursor passes "now" as its Since, so
// it starts from where it was created.
func repoDistill(t backend.Target, opts backend.WatchOptions) func(any, monitor.SnapshotOptions) backend.Status {
	since := opts.Since
	return func(raw any, _ monitor.SnapshotOptions) backend.Status {
		resp := raw.(*monitor.RepoQueryResponse)
		if since != "" {
			resp = monitor.ClipRepoResponse(resp, since)
		}
		return monitor.SnapshotRepo(resp)
	}
}

// refCommitConsumer builds the diff engine shared by ref and commit targets:
// both distill to a RefStatus and diff with the same rules. A caller-supplied
// baseline (WatchOptions.Baseline — e.g. the --baseline OID an agent observed
// before starting the watch) seeds it, so the first fetch diffs against that
// observation instead of going silent.
func refCommitConsumer(_ *Hub, ro monitor.RunOptions, opts backend.WatchOptions) consumerHandle {
	return newHandle(monitor.NewRefConsumer(ro), opts.Baseline)
}

// repoConsumerHandle builds the diff engine for a repository watch.
func repoConsumerHandle(_ *Hub, ro monitor.RunOptions, _ backend.WatchOptions) consumerHandle {
	return newHandle(monitor.NewRepoConsumer(ro), "")
}

// consumeVia adapts one of the monitor package's typed consumers to the
// kind-agnostic consume closure the trait table stores. P exists only to
// tell the compiler that *S really is a backend.Status.
func consumeVia[S any, P interface {
	*S
	backend.Status
}](c interface {
	Consume(P, func(backend.Update)) bool
}) func(backend.Status, func(backend.Update)) bool {
	return func(curr backend.Status, emit func(backend.Update)) bool {
		return c.Consume(curr.(P), emit)
	}
}

func fingerprintRefResp(raw any) string {
	return monitor.FingerprintRef(monitor.SnapshotRef(raw.(*monitor.RefQueryResponse).Repository.Ref))
}

func fingerprintCommitResp(raw any) string {
	return monitor.FingerprintRef(monitor.SnapshotCommit(raw.(*monitor.CommitQueryResponse).Repository.Object))
}

func fingerprintIssueResp(raw any) string {
	return monitor.FingerprintIssue(monitor.SnapshotIssue(raw.(*monitor.IssueQueryResponse).Repository.Issue,
		monitor.SnapshotOptions{}))
}

// fingerprintRunStatus fingerprints the status the run fetch already
// distilled — no re-derivation from a payload the hub never receives
// (issue #140).
func fingerprintRunStatus(fetched any) string {
	return monitor.FingerprintRun(fetched.(*monitor.RunStatus))
}

func fingerprintRepoResp(raw any) string {
	return monitor.FingerprintRepo(monitor.SnapshotRepo(raw.(*monitor.RepoQueryResponse)))
}

// The inFlight traits adapt each kind's payload to the one definition of a
// check in flight, monitor.ChecksInFlight, through the adapters the verdict
// already uses. A response that found no ref or no commit has no checks.

func prChecksInFlight(raw any) bool {
	return monitor.ChecksInFlight(monitor.HeadCommitViewOf(raw.(*monitor.PullRequest)))
}

func refChecksInFlight(raw any) bool {
	ref := raw.(*monitor.RefQueryResponse).Repository.Ref
	if ref == nil {
		return false
	}
	return monitor.ChecksInFlight(monitor.HeadCommitViewOfSuites(ref.Target.CheckSuites, ref.Target.Status))
}

func commitChecksInFlight(raw any) bool {
	c := raw.(*monitor.CommitQueryResponse).Repository.Object
	if c == nil {
		return false
	}
	return monitor.ChecksInFlight(monitor.HeadCommitViewOfSuites(c.CheckSuites, c.Status))
}

// runInFlight reports a workflow run that has not completed. The run fetch
// ships the distilled status (issue #140), so that is what is read.
func runInFlight(fetched any) bool {
	return !fetched.(*monitor.RunStatus).IsTerminal()
}

// repoCursor extracts the opaque resume token a repo update carries: the
// latest createdAt in the response, so the client can advance its cursor
// exactly as runRepo's AdvanceCursor did.
func repoCursor(raw any) string {
	return monitor.LatestRepoCreatedAt(raw.(*monitor.RepoQueryResponse))
}

// failedRunLogDetail builds the failed-run log snippet fetcher a run consumer
// needs, bound to the hub's injected FailedRunLogFetcher (WithFailedRunLogFetcher).
// Without one, failed-run notifications carry no log snippet — degraded, not
// broken.
//
// When the snippet is truncated, its marker line names the exact command that
// fetches the full failed-step log (monitor.FailedLogHint), resolved against
// the identity being watched so the command is copy-pasteable — including the
// host for enterprise identities.
func (h *Hub) failedRunLogDetail(id resolver.Identity) func(runID int) string {
	return func(runID int) string {
		if h.failedLogs == nil {
			return ""
		}
		out, err := h.failedLogs(id.Owner, id.Repo, runID)
		if err != nil {
			fmt.Fprintf(os.Stderr, "gh-monitor: failed-run log fetch error: %v\n", err)
			return ""
		}
		return monitor.SummarizeFailedLog(out, monitor.MaxFailedLogLines, monitor.FailedLogHint(id, runID))
	}
}

// ---------------------------------------------------------------------------
// Poller
// ---------------------------------------------------------------------------

// poller owns one fetch loop for one identity and broadcasts each fetched
// snapshot to its subscribers.
type poller struct {
	hub      *Hub
	identity resolver.Identity
	key      pollerKey
	traits   kindTraits
	interval time.Duration
	budget   *monitor.BudgetGuard
	ruleset  *monitor.RulesetChecks // fetched once at PR poller start; nil until fetched

	// floorUntil is the reset a rate-limit floor pause waits for, zero while
	// polling runs (holdForFloor). Guarded by mu.
	floorUntil time.Time

	// started records that run() is going. A poller restored from a handoff
	// (issue #73) exists before any subscriber does; it starts, like a fresh
	// one, when its first subscriber arrives. Guarded by hub.mu.
	started bool

	// lastRefresh is when the last fetch attempt started, in unix nanos, and
	// lastCost the points it was estimated to spend (float bits). Atomic so
	// the hub can read every poller without taking its lock.
	lastRefresh atomic.Int64
	lastCost    atomic.Uint64

	mu          sync.Mutex
	latest      any               // what the last successful fetch produced: a wire payload, or a status for a kind that distils at the source
	noChange    int               // consecutive fingerprint-unchanged fetches; drives idle backoff
	tier        monitor.QueryTier // last fetched tier; drives shed notices
	errBackoff  time.Duration     // consecutive-failure backoff; doubles per failed fetch, resets on success
	restNotice  *monitor.Event    // the mode notice while the poller reads PR state over REST (issue #123); nil in GraphQL mode
	lastGraphQL time.Time         // when the last successful GraphQL fetch completed; the start of a REST-mode window
	restFrom    time.Time         // the start of the current REST-mode window, from restWindowStart when REST mode began
	// watchingSince is when this poller began watching its target. It is
	// the earliest moment the poller could have observed anything, so it
	// bounds a REST-mode window that opens before any GraphQL read succeeded
	// (issue #265). Set once in newPoller; never changes.
	watchingSince time.Time
	subs          map[*sub]struct{}

	// degradation owns what this poller can currently promise its
	// subscribers: the degraded episodes in flight and the blind window they
	// leave behind. The poller asks it for a notice and broadcasts whatever
	// comes back; it never builds one itself.
	degradation *degradation

	// via is the backend whose wake caused the fetch in flight, recorded
	// before it starts so the fan-out can stamp it on every update it
	// produces. Guarded by mu.
	via string
	// pendingVia is the backend named by a wake that has not been fetched
	// yet. run consumes it when it starts the fetch. Guarded by mu.
	pendingVia string

	wake  chan struct{}
	stopc chan struct{}
	once  sync.Once
}

// snapshot is one fetched payload with the wake path that made the fetch run,
// so the consumer can say which backend served each update it derives.
type snapshot struct {
	raw any
	via string
}

// runPollInterval is the base cadence of a workflow-run poller (issue #121).
// A run is bounded and usually lasts minutes, so the daemon's 300s default
// would report its completion minutes late.
const runPollInterval = 60 * time.Second

func newPoller(h *Hub, id resolver.Identity, interval time.Duration) *poller {
	key := keyOf(id)
	if key.kind == backend.KindRun && interval > runPollInterval {
		interval = runPollInterval
	}
	return &poller{
		hub:      h,
		identity: id,
		key:      key,
		traits:   traitsFor(key.kind),
		interval: interval,
		budget:   h.budget,
		// A poller starts at the full tier, and its subscribers start with
		// it: a zero-valued tier reads as TierStatus, whose shed surfaces
		// would make every fresh watch report comments and review threads as
		// shed when nothing was. run() re-states it before the first fetch;
		// it is set here so a subscriber that attaches before run starts
		// reads the tier the first fetch will actually run at.
		tier:          monitor.TierFull,
		watchingSince: time.Now(),
		degradation:   newDegradation(key.kind),
		subs:          make(map[*sub]struct{}),
		wake:          make(chan struct{}, 1),
		stopc:         make(chan struct{}),
	}
}

// run fetches ruleset (PR only) once, then fetches immediately and on every
// tick or wake, until stop. The cadence backs off like the in-process loop's
// idleInterval: after three consecutive polls whose fingerprint is unchanged,
// the delay doubles up to the idle ceiling (idlePollCeiling when configured,
// otherwise 300s — issue #90), so a quiet target watched through the shared
// daemon costs the same GraphQL as one watched in-process. A wake
// (new subscriber, an explicit Refresh, or a broker degrade while pausing is
// armed) resets the backoff and fetches immediately.
//
// With pollWhenBrokerHealthy: false and the broker covering this repository,
// timer ticks carry no fetch at all — the loop just re-arms near the base
// interval until the pause lifts. Wakes always fetch: event-driven updates are
// the path this policy trusts.
func (p *poller) run() {
	// Fetch the branch ruleset once at startup (PR targets only — no other
	// kind consumes ruleset data) — unless a predecessor daemon handed one
	// over (issue #73). Rulesets rarely change mid-monitoring; a consumer
	// that needs a refresh can restart.
	if p.key.kind == backend.KindPR && p.hub.rulesetFn != nil && p.ruleset == nil {
		rs, err := p.hub.rulesetFn(p.identity.Owner, p.identity.Repo)
		if err != nil {
			// Log but continue — the poller still works without ruleset data.
			fmt.Fprintf(os.Stderr, "gh-monitor: ruleset fetch error: %v\n", err)
		}
		if rs != nil && rs.Error == "" {
			p.mu.Lock()
			p.ruleset = rs
			// Update all existing subscribers with the ruleset.
			for s := range p.subs {
				s.setSnapOpts(func(o *monitor.SnapshotOptions) { o.RulesetChecks = rs })
			}
			p.mu.Unlock()
		}
	}
	// The tier transition detector starts from the full-monitoring baseline:
	// a first poll at the full tier announces nothing (nothing was shed), but
	// a first poll that already runs shed must say so loudly — a watcher that
	// never learns annotations were dropped would read their absence as
	// all-clear.
	p.mu.Lock()
	p.tier = monitor.TierFull
	p.mu.Unlock()
	// The first fetch is the watch's first poll. It is not itself event-driven,
	// but it is the read the serving path's catch-up owes it, so it is stamped
	// with that path rather than with the schedule.
	p.fetchWithVia(p.hub.servingBackend(monitor.TargetOf(p.identity)))
	delay := p.nextDelay()
	timer := time.NewTimer(delay)
	defer timer.Stop()
	// The wake debounce (WithWakeDebounce): lastWake is when the last
	// wake-driven fetch ran, and trailing fires the fetch that serves the
	// wakes merged since.
	var (
		lastWake     time.Time
		trailing     *time.Timer
		trailingC    <-chan time.Time
		trailingVia  string
		wakeDebounce = p.hub.wakeDebounce
	)
	defer func() {
		if trailing != nil {
			trailing.Stop()
		}
	}()
	for {
		select {
		case <-p.stopc:
			return
		case <-trailingC:
			trailing, trailingC = nil, nil
			lastWake = time.Now()
			p.fetchWithVia(trailingVia)
			trailingVia = ""
			delay = p.nextDelay()
			timer.Reset(delay)
		case <-timer.C:
			if !p.timerPollPaused() {
				if ok, wait := p.hub.grantTurn(p); !ok {
					timer.Reset(wait)
					continue
				}
				p.fetchOnce()
			}
			delay = p.nextDelay()
			timer.Reset(delay)
		case <-p.wake:
			// A fresh subscriber wants the current state promptly; drop any
			// accumulated idle backoff so it gets one now, then a normal
			// cadence. A wake that named a backend fetches on its behalf;
			// any other wake is the schedule catching up.
			p.mu.Lock()
			p.noChange = 0
			via := p.pendingVia
			p.pendingVia = ""
			p.mu.Unlock()
			if trailing != nil {
				// A trailing fetch is armed, perhaps already due while a
				// fetch ran past the window: this wake joins it, so the two
				// never read the PR back to back.
				if trailingVia == "" {
					trailingVia = via
				}
				continue
			}
			if wakeDebounce > 0 && !lastWake.IsZero() {
				if since := time.Since(lastWake); since < wakeDebounce {
					// Inside the window: merge into the trailing fetch. The
					// first backend to ask names it, as requestFetch does.
					if trailingVia == "" {
						trailingVia = via
					}
					if trailing == nil {
						trailing = time.NewTimer(wakeDebounce - since)
						trailingC = trailing.C
					}
					continue
				}
			}
			lastWake = time.Now()
			p.fetchWithVia(via)
			delay = p.nextDelay()
			timer.Reset(delay)
		}
	}
}

// nextDelay returns the delay before the next timer tick, and — via the
// caller in run — whether that tick should fetch at all.
//
// The cadence is the jittered idle-interval for the current noChange count,
// stretched by the advisory GraphQL budget when the guard reports the budget
// low. Jitter de-phases pollers that subscribed at the same moment, so a
// fleet attaching many watchers at once does not burst requests in phase.
//
// Ceiling selection: idlePollCeiling when configured (WithIdleCeiling,
// issue #90), otherwise monitor.MaxIdleInterval; when the broker covers this
// poller's repository (and an idle cap was configured via SetBrokerIdleCap)
// the extended cap wins instead — a real change now arrives as an immediate
// wake instead of waiting for the next tick, so the periodic poll only has to
// serve as a rare safety net. The moment the broker degrades or this
// repository's coverage lapses, this reads the normal ceiling again on the
// very next call — no stale extended wait survives a lost wake path.
//
// When pausing is armed (pollWhenBrokerHealthy: false) and the broker covers
// this repository, the tick carries no fetch: the returned delay shrinks to
// roughly the base interval so degradation is noticed within one tick, and run
// skips the fetch itself. Tier-shedding and budget-guard stretching continue
// to apply underneath whenever polling does run.
func (p *poller) nextDelay() time.Duration {
	p.mu.Lock()
	noChange := p.noChange
	interval := p.interval
	floorUntil := p.floorUntil
	p.mu.Unlock()

	if !floorUntil.IsZero() {
		// Paused under the rate-limit floor: the next tick is the reset,
		// spread over one interval so the fleet's catch-up reads do not
		// land together.
		if wait := floorUntil.Sub(p.hub.now()); wait > 0 {
			return wait + spreadAfterReset(interval)
		}
	}

	ceiling := p.hub.effectiveIdleCeiling()
	_, brokerCap := p.hub.BrokerHealthy()
	if brokerCap > 0 && p.hub.brokerCovers(p.key.owner, p.key.repo) {
		ceiling = brokerCap
	}

	if p.timerPollPaused() {
		// Paused: no fetch rides on this tick, so keep it cheap and short —
		// just often enough to notice a degrade without the transition wake.
		return monitor.Jittered(interval)
	}

	if p.key.kind == backend.KindRun {
		// A run ends on its own, so a quiet stretch is not a reason to
		// back off: the wait that matters is the one before completion.
		ceiling = interval
	}
	d := monitor.Jittered(monitor.IdleIntervalCapped(interval, noChange, ceiling))
	// A run of consecutive fetch failures backs the cadence off exactly as
	// the in-process loops did: the error backoff dominates the idle backoff
	// until a fetch succeeds again, so a hard-down GitHub is polled at
	// doubling delays up to the same 300s ceiling rather than at full rate.
	// A target with work in flight is exempt: see retryAtBaseIntervalLocked.
	p.mu.Lock()
	errBackoff := p.errBackoff
	retryAtBase := p.retryAtBaseIntervalLocked()
	p.mu.Unlock()
	switch {
	case retryAtBase:
		d = monitor.Jittered(interval)
	case errBackoff > d:
		d = monitor.Jittered(errBackoff)
	}
	if p.budget != nil {
		// The budget pace replaces the idle interval once it is longer, and
		// may exceed the idle ceiling: near exhaustion the right wait is the
		// time until the reset.
		pace, stretched := p.hub.paceInterval()
		if pace > ceiling {
			ceiling = pace
		}
		paced := pace > d
		if paced {
			d = pace
		}
		if d > ceiling {
			d = ceiling
		}
		if paced && stretched {
			// A pace that runs to the reset is a wait every poller shares:
			// spread the reads after it. A shorter stretch is already
			// spaced by grantTurn.
			if reset, ok := p.budget.GraphQLResetAt(p.hub.now()); ok && d >= reset.Sub(p.hub.now()) {
				d += spreadAfterReset(interval)
			}
		}
	}
	return d
}

// retryAtBaseIntervalLocked reports whether a failed fetch must be retried at
// the poller's base interval, with the error backoff set aside. It is true
// while fetches are failing and the last successful snapshot shows checks, or
// a workflow run, still in flight (issue #231).
//
// A target with checks in flight is the one thing a watcher is guaranteed to
// be waiting on, so a failing GitHub must not hide it. A failed fetch leaves
// the snapshot as it was, so the poller cannot see that the checks have since
// finished, and each further failure would double the wait before it looks
// again, up to 300s. A target with nothing in flight keeps that ceiling.
//
// The rule replaces the error backoff and the idle backoff only. The budget
// pace is applied after it in nextDelay and may still stretch the wait, and
// grantTurn still spaces the fetches: a spent budget is a wait GitHub imposes,
// which a retry cannot shorten. The caller holds p.mu.
func (p *poller) retryAtBaseIntervalLocked() bool {
	if p.errBackoff <= 0 || p.latest == nil || p.traits.inFlight == nil {
		return false
	}
	return p.traits.inFlight(p.latest)
}

// paceInterval returns the per-poller interval the shared GraphQL budget
// allows, and whether it is longer than the base interval.
func (h *Hub) paceInterval() (time.Duration, bool) {
	if h.budget == nil {
		return h.interval, false
	}
	n, cost := 0, 0.0
	h.mu.Lock()
	for _, p := range h.pollers {
		if p.traits.tiered {
			n++
			cost += math.Float64frombits(p.lastCost.Load())
		}
	}
	h.mu.Unlock()
	if n == 0 {
		return h.interval, false
	}
	return h.budget.Pace(h.now(), h.interval, n, cost/float64(n))
}

// grantTurn decides whether p may run a timer fetch now. While the budget is
// ample every poller runs on its own timer. Once the pace is stretched, the
// hub spaces fetches interval/N apart and gives each slot to the due poller
// whose last refresh is oldest, so no target starves. A denied poller
// re-arms for the returned wait. Wake-driven fetches skip this gate.
func (h *Hub) grantTurn(p *poller) (bool, time.Duration) {
	pace, stretched := h.paceInterval()
	if !stretched {
		return true, 0
	}
	now := h.now()
	h.mu.Lock()
	self := -1
	cands := make([]monitor.PollCandidate, 0, len(h.pollers))
	for _, q := range h.pollers {
		if !q.traits.tiered || q.timerPollPaused() {
			continue
		}
		// A poller restored from a handoff (issue #73) sits in the map before
		// its first subscriber starts it, and a poller that has not fetched
		// yet holds lastRefresh zero. Zero reads as 1970 to OldestDue, so a
		// poller in either state would be the oldest due candidate forever
		// and deny every started poller its slot while the pace is stretched.
		// It has no refresh to space, so leave it out of the order.
		if !q.started || q.lastRefresh.Load() == 0 {
			continue
		}
		if q == p {
			self = len(cands)
		}
		cands = append(cands, monitor.PollCandidate{
			ID:          len(cands),
			LastRefresh: time.Unix(0, q.lastRefresh.Load()),
			Interval:    pace,
		})
	}
	h.mu.Unlock()
	if self < 0 {
		return true, 0
	}
	gap := pace / time.Duration(len(cands))
	h.slotMu.Lock()
	defer h.slotMu.Unlock()
	if now.Before(h.nextSlot) {
		return false, monitor.Jittered(h.nextSlot.Sub(now))
	}
	if id, ok := monitor.OldestDue(now, cands); ok && id != self {
		return false, monitor.Jittered(gap)
	}
	h.nextSlot = now.Add(gap)
	return true, 0
}

// effectiveIdleCeiling returns the configured idle-backoff ceiling, or the
// monitor package's default when idlePollCeiling is unset (issue #90).
func (h *Hub) effectiveIdleCeiling() time.Duration {
	if h.idleCeiling > 0 {
		return h.idleCeiling
	}
	return monitor.MaxIdleInterval
}

// timerPollPaused reports whether timer-driven fetching is currently
// suspended: pauseWhenBrokerHealthy armed (pollWhenBrokerHealthy: false) and
// the broker covering *this poller's repository*, not merely reporting a live
// connection. Wakes never pause — an event-driven refresh always fetches.
//
// Because this is re-read on every tick, a repository whose coverage lapses
// resumes polling within one base interval without needing any transition
// signal — the same self-healing the health degrade gets from wakeAll.
func (p *poller) timerPollPaused() bool {
	if !p.hub.pauseWhenBrokerHealthy {
		return false
	}
	return p.hub.brokerCovers(p.key.owner, p.key.repo)
}

func (p *poller) stop() {
	p.once.Do(func() { close(p.stopc) })
}

// fetchOnce reads the current fetch function under the hub lock, fetches, and
// fans the snapshot out to every subscriber's snapshotCh. Sends are
// non-blocking: a consumer that has not drained its previous snapshot drops
// the intermediate one — acceptable for a polling monitor, which only ever
// observes states at poll boundaries anyway.
func (p *poller) fetchOnce() { p.fetchWithVia(backend.BackendPolling) }

// fetchVia runs one fetch, recording the wake path that caused it so every
// update the fetch produces says which backend served it. A caller with no
// particular wake path — a timer tick, the first read of a watch — names
// polling, which is what the schedule itself is.
func (p *poller) fetchWithVia(via string) {
	if via == "" {
		via = backend.BackendPolling
	}
	p.mu.Lock()
	p.via = via
	p.mu.Unlock()
	floor := p.budget.FloorPause(p.identity.Host, p.hub.now())
	if p.holdForFloor(floor) {
		return
	}
	p.hub.mu.Lock()
	fetch := p.hub.fetch
	p.hub.mu.Unlock()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// Stop the fetch if the poller is stopped.
	go func() {
		select {
		case <-p.stopc:
			cancel()
		case <-ctx.Done():
		}
	}()

	p.lastRefresh.Store(p.hub.now().UnixNano())

	// While the headers of the last GraphQL response say the budget is spent
	// until a reset time, a GraphQL call can only fail. Read over REST
	// without making it.
	if p.canUseREST() {
		// Under the floor, GraphQL is left to the account's other users the
		// same way a spent budget is: the PR is read over REST, which
		// holdForFloor let through only while REST is above the floor.
		if floor.GraphQL.Low {
			p.fetchViaREST(ctx, floor.GraphQL.Until, via)
			return
		}
		if resetAt, exhausted := p.budget.GraphQLExhausted(p.identity.Host, time.Now()); exhausted {
			p.fetchViaREST(ctx, resetAt, via)
			return
		}
	}

	requested := p.selectTier()
	tier := requested
	curr, err := fetch(ctx, p.identity, tier)
	p.budget.Spend(tier)
	if err != nil {
		// A per-query resource-limit error can be beaten by a cheaper query:
		// retry once one tier down. A rate-limit 403 cannot (every query
		// costs points), so a PR watch reads over REST instead, and other
		// kinds fall through to the degraded broadcast.
		if monitor.IsQueryCostError(err) && tier > monitor.TierStatus {
			curr, err = fetch(ctx, p.identity, tier-1)
			// The retry is the read that answered, at one tier down: the
			// record must name the tier that was paid for, not the one
			// that failed (issue #122).
			tier = tier - 1
		}
		if err != nil && monitor.IsRateLimitError(err) && p.canUseREST() {
			resetAt, _ := p.budget.GraphQLExhausted(p.identity.Host, time.Now())
			p.mu.Lock()
			via := p.via
			p.mu.Unlock()
			p.fetchViaREST(ctx, resetAt, via)
			return
		}
		if err != nil || curr == nil {
			// Degrade loudly, once per episode: a fetch error must reach
			// subscribers, never vanish — a silently blind watcher reads as
			// "all clear". The degradation ledger owns the episode dedup, the
			// blind-window bookkeeping and the notice text; this call site
			// only names the surface that failed. The previous snapshot is
			// retained; no inference replaces it.
			p.reportFailure("graphql", err)
			return
		}
	}
	p.leaveRESTMode(tier)
	// Announce the tier that answered. A query-cost retry can drop review
	// threads, and announcing the requested tier before every retry would
	// report a recovery even when the cheaper query is still the only one
	// that succeeds.
	p.mu.Lock()
	changed := tier != p.tier
	p.mu.Unlock()
	if changed && p.traits.tiered {
		p.applyTier(tier, tier != requested)
	}
	// The poll's cost is its tier's base plus whatever the read spent beyond
	// it — the follow-up pages that read review threads older than the newest
	// 25 (issue #252), or check suites older than the newest 50, whichever
	// kind this poller watches. Recorded so the pacer plans for this poller's
	// real spend, and spent so it is not counted as another consumer's.
	var extra float64
	if e, ok := curr.(interface{ ExtraGraphQLPoints() float64 }); ok {
		extra = e.ExtraGraphQLPoints()
	}
	p.lastCost.Store(math.Float64bits(p.budget.PollCost(tier) + extra))
	p.budget.SpendPoints(extra)
	p.mu.Lock()
	p.lastGraphQL = time.Now()
	p.mu.Unlock()
	p.deliver(curr, tier)
}

// reportFailure hands a failed fetch of the given API surface to the poller's
// degradation ledger and backs off the cadence. The ledger answers whether
// this failure is new information; a repeat of the last broadcast for the same
// surface returns nothing and stays silent.
func (p *poller) reportFailure(surface string, err error) {
	if ev, announce := p.degradation.fail(surface, err); announce {
		p.broadcast(ev)
	}
	p.mu.Lock()
	p.errBackoff = monitor.NextErrBackoff(p.errBackoff, p.interval)
	p.mu.Unlock()
}

// spreadAfterReset returns a random offset in [0, interval) for a poller
// whose wait ends at a budget reset. Every poller of every daemon on the
// account waits for the same reset, so without it they all read in the same
// second and spend the new window's first minutes at once. Spread over one
// interval, they resume at the cadence they keep afterwards.
func spreadAfterReset(interval time.Duration) time.Duration {
	if interval <= 0 {
		return 0
	}
	return time.Duration(rand.Int63n(int64(interval)))
}

// holdForFloor reports whether this fetch must not run because it would spend
// a budget under monitor.RateFloor, and records the reset to wait for. Every
// fetch passes through it, a wake's included: a broker event that arrives
// while the account's budget is nearly spent would spend the rest.
//
// A REST budget under the floor stops every fetch: the REST fallback, a
// workflow run's read and the annotation counts of a GraphQL read all spend
// it. A GraphQL budget under the floor stops the fetches that need GraphQL; a
// PR watch reads over REST instead (fetchWithVia), and a workflow run needs
// no GraphQL at all.
//
// The pause is announced once when it starts and once when it ends, so a
// paused watch is never mistaken for a quiet one. The first fetch after the
// reset is the catch-up read: it reads every surface again and reports what
// changed during the pause.
func (p *poller) holdForFloor(floor monitor.FloorState) bool {
	var (
		why    monitor.FloorReading
		budget string
	)
	needsGraphQL := p.key.kind != backend.KindRun && !p.canUseREST()
	switch {
	case floor.Core.Low:
		why, budget = floor.Core, "REST"
		if needsGraphQL && floor.GraphQL.Low && floor.GraphQL.Until.After(why.Until) {
			why, budget = floor.GraphQL, "GraphQL"
		}
	case floor.GraphQL.Low && needsGraphQL:
		why, budget = floor.GraphQL, "GraphQL"
	}

	p.mu.Lock()
	wasPaused := !p.floorUntil.IsZero()
	p.floorUntil = why.Until
	p.mu.Unlock()
	switch {
	case why.Low && !wasPaused:
		fmt.Fprintf(os.Stderr, "gh-monitor: %s: %s budget at %d, under the floor of %d: polling paused until %s\n",
			p.label(), budget, why.Remaining, monitor.RateFloor, why.Until.UTC().Format(time.RFC3339))
		p.broadcast(floorPauseNotice(p.label(), budget, why))
	case !why.Low && wasPaused:
		p.broadcast(monitor.Event{
			Type:            monitor.EventDegraded,
			DegradedSurface: "rate-limit-floor",
			Notice:          fmt.Sprintf("✅ polling resumed on %s after the budget reset. This read catches up on the paused window", p.label()),
		})
	}
	return why.Low
}

// floorPauseNotice is the degraded notice that starts a rate-limit floor
// pause on the target at label, caused by budget ("REST" or "GraphQL").
func floorPauseNotice(label, budget string, why monitor.FloorReading) monitor.Event {
	return monitor.Event{
		Type:            monitor.EventDegraded,
		DegradedSurface: "rate-limit-floor",
		DegradedResetAt: why.Until.UTC().Format(time.RFC3339),
		Notice: fmt.Sprintf("⚠️ polling paused on %s: the account's %s budget has %d requests left, under the floor of %d, until %s. Nothing is read until then, so the people and tools sharing the account keep what is left. One catch-up read follows the reset",
			label, budget, why.Remaining, monitor.RateFloor, why.Until.Local().Format("15:04 MST")),
	}
}

// canUseREST reports whether this poller can read its target over REST when
// GraphQL is rate limited: a PR target, with a fallback wired.
func (p *poller) canUseREST() bool {
	return p.key.kind == backend.KindPR && p.hub.restFallback != nil
}

func (p *poller) inRESTMode() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.restNotice != nil
}

// fetchViaREST reads the PR over REST and delivers the result like a
// TierStatus GraphQL fetch: comments, review threads, reviews and annotations
// keep their last-known values and read as shed. The first REST read after
// GraphQL mode says so, with the reset time when the headers gave one.
func (p *poller) fetchViaREST(ctx context.Context, resetAt time.Time, via string) {
	p.mu.Lock()
	prev := p.latest
	p.mu.Unlock()
	curr, err := p.hub.restFallback(ctx, p.identity, prev)
	if err != nil || curr == nil {
		if err == nil {
			err = fmt.Errorf("REST read returned no pull request")
		}
		p.reportFailure("rest", fmt.Errorf("GraphQL is rate limited and the REST read failed: %w", err))
		return
	}

	if !p.inRESTMode() {
		p.mu.Lock()
		from := p.restWindowStart()
		p.mu.Unlock()
		ev := restModeNotice(p.label(), resetAt, from)
		p.setTier(monitor.TierStatus)
		p.mu.Lock()
		p.restNotice = &ev
		p.restFrom = from
		p.mu.Unlock()
		fmt.Fprintf(os.Stderr, "gh-monitor: %s: GraphQL rate limited, reading PR state over REST\n", p.label())
		p.broadcast(ev)
	}
	// A REST read sees what a TierStatus GraphQL read sees: state, merge,
	// head commit and check outcomes, with the rest shed.
	p.mu.Lock()
	p.via = via
	p.mu.Unlock()
	p.deliver(curr, monitor.TierStatus)
}

// restWindowStart is the start of a REST-mode window opening now: the last
// successful GraphQL read when there was one, otherwise the moment the poller
// began watching. A watch whose first fetch is already refused has observed
// nothing before it existed, so its start is the honest lower bound, and no
// earlier time is invented (issue #265). The caller holds p.mu.
func (p *poller) restWindowStart() time.Time {
	if !p.lastGraphQL.IsZero() {
		return p.lastGraphQL
	}
	return p.watchingSince
}

// restModeSurface is the degraded_surface of the notices that start and end
// REST mode, so a consumer can pair them. It is not "graphql": the first REST
// read ends an earlier GraphQL failure with a recovery notice for that surface,
// while REST mode goes on.
const restModeSurface = "rest-mode"

// restModeNotice is the degraded notice that starts REST mode for the PR at
// label. It lists what REST cannot read and, when the headers gave one, the
// time the GraphQL budget resets. from is the last successful GraphQL read,
// or the watch's start when none succeeded yet (restWindowStart), which
// starts the window where those surfaces go unwatched (issue #99): the moment
// the poller found GraphQL refused comes later. A zero from leaves
// degraded_from empty; only the one-shot read passes one, because it has no
// earlier observation and no recovery to close a window.
//
// The notice also says that a merge or close read over REST ends the watch.
// GraphQL still refuses at that point, so no catch-up read of comments and
// reviews can run, and a caller that needs them backfills from degraded_from.
func restModeNotice(label string, resetAt, from time.Time) monitor.Event {
	shed := monitor.TierStatus.ShedSurfaces()
	ev := monitor.Event{
		Type:             monitor.EventDegraded,
		DegradedSurface:  restModeSurface,
		DegradedSurfaces: shed.Names(),
	}
	until := ""
	if !resetAt.IsZero() {
		until = " until " + resetAt.Local().Format("15:04 MST")
		ev.DegradedResetAt = resetAt.UTC().Format(time.RFC3339)
	}
	since := ""
	if !from.IsZero() {
		ev.DegradedFrom = from.UTC().Format(time.RFC3339)
		since = " since " + ev.DegradedFrom
	}
	ev.Notice = fmt.Sprintf("⚠️ reading PR state over REST because GraphQL is exhausted%s on %s: state, merge, head commit and check outcomes remain watched, and %s are not watched%s until GraphQL answers again. A merge or close read over REST ends the watch without a GraphQL catch-up read, so backfill those surfaces from REST if completeness matters",
		until, label, shed, since)
	return ev
}

// leaveRESTMode ends REST mode after a successful GraphQL fetch at tier: the
// subscribers go back to that tier and hear that GraphQL answers again. It
// does nothing in GraphQL mode.
//
// The notice declares the REST-mode window like the #99 recovery notice. This
// fetch reports comments, threads and reviews still present, late, but a
// change that started and ended inside the window, or anything past the
// query's last 25 comments or threads, was not observed.
func (p *poller) leaveRESTMode(tier monitor.QueryTier) {
	p.mu.Lock()
	wasREST := p.restNotice != nil
	from := p.restFrom
	p.restNotice = nil
	p.restFrom = time.Time{}
	p.mu.Unlock()
	if !wasREST {
		return
	}
	p.setTier(tier)
	ev := monitor.Event{Type: monitor.EventDegraded, DegradedSurface: restModeSurface}
	msg := fmt.Sprintf("✅ reading PR state over GraphQL again on %s", p.label())
	if !from.IsZero() {
		ev.DegradedFrom = from.UTC().Format(time.RFC3339)
		ev.DegradedTo = time.Now().UTC().Format(time.RFC3339)
		msg += fmt.Sprintf(". Comments, review threads, reviews and annotations between %s and %s are read late. Changes that began and ended in that window, and anything past the last 25 comments or threads, were not observed, so backfill from REST if completeness matters",
			ev.DegradedFrom, ev.DegradedTo)
	}
	if shed := tier.ShedSurfaces(); len(shed) > 0 {
		msg += fmt.Sprintf(". The GraphQL budget is still low, so %s stay unwatched until it recovers", shed)
	} else {
		msg += ". Resuming full monitoring"
	}
	ev.Notice = msg
	fmt.Fprintf(os.Stderr, "gh-monitor: %s: GraphQL answers again, leaving REST mode\n", p.label())
	p.broadcast(ev)
}

// setTier records tier as the poller's tier and every PR subscriber's
// snapshot tier, without a notice.
func (p *poller) setTier(tier monitor.QueryTier) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.tier = tier
	if p.key.kind == backend.KindPR {
		for s := range p.subs {
			s.setSnapOpts(func(o *monitor.SnapshotOptions) { o.Tier = tier })
		}
	}
}

// deliver ends any degraded episode, then records curr — what the fetch
// produced — as the latest observation and sends it to every subscriber.
//
// It also reports the fetch to the hub's observer (issue #122): the tier the
// read ran at, and whether it found anything different. The fingerprint
// comparison it already makes for the idle backoff is exactly the "did
// anything change" answer, so the observation costs one string compare.
func (p *poller) deliver(curr any, tier monitor.QueryTier) {
	p.hub.logPRRead(p.identity, tier, curr)
	// A successful fetch ends every degraded episode this poller has in
	// flight: announce the recovery before the fresh snapshot, so a
	// consumer never reads the outage as ongoing past this point. The ledger
	// renders each recovery notice, gap declaration included — absence is not
	// success, so it must never read as an all-clear (issues #99, #102).
	for _, ev := range p.degradation.success(p.label(), time.Now()) {
		p.broadcast(ev)
	}
	p.mu.Lock()
	p.errBackoff = 0
	p.mu.Unlock()
	// Track fingerprint changes so run() can idle-back off a quiet target the
	// way the in-process loop does. Errors leave noChange untouched: a fetch
	// that failed tells us nothing about whether the target changed.
	prevFp := ""
	p.mu.Lock()
	if p.latest != nil {
		prevFp = p.traits.fingerprint(p.latest)
	}
	changed := p.traits.fingerprint(curr) != prevFp
	if changed {
		p.noChange = 0
	} else {
		p.noChange++
	}
	p.latest = curr
	snap := snapshot{raw: curr, via: p.via}
	for s := range p.subs {
		select {
		case s.snapshotCh <- snap:
		default:
		}
	}
	p.mu.Unlock()
	// The observer runs outside the lock: it writes to the event log, and a
	// disk that stalls must not hold the poller's state.
	p.hub.mu.Lock()
	fn := p.hub.onFetch
	p.hub.mu.Unlock()
	if fn != nil {
		p.mu.Lock()
		backendName := p.via
		p.mu.Unlock()
		fn(monitor.TargetOf(p.identity), tier, changed, backendName, p.degradation.lastSuccess())
	}
}

// selectTier returns the fetch tier for the next poll: TierFull when no
// BudgetGuard is wired, otherwise derived from the advisory GraphQL budget —
// clamped to what the kind's queries can actually shed. Ref/commit targets
// carry no comments or reviews, so their only meaningful step is dropping
// annotations (matching runRef); issue/run/repo queries have no tiers at all.
func (p *poller) selectTier() monitor.QueryTier {
	if !p.traits.tiered {
		return monitor.TierFull
	}
	tier := monitor.TierFull
	if p.budget != nil {
		if remaining, limit, ok := p.budget.GraphQLRemaining(time.Now()); ok {
			tier = monitor.TierForRemaining(remaining, limit)
		}
	}
	if p.key.kind == backend.KindRef || p.key.kind == backend.KindCommit {
		if tier == monitor.TierNoReviews || tier == monitor.TierStatus {
			tier = monitor.TierNoAnnotations
		}
	}
	return tier
}

// applyTier records a tier change. PR targets update every subscriber's
// snapshot options (so ShedSurfaces flow into their snapshots) and broadcast
// a loud notice naming what is no longer being watched (or that full
// monitoring has resumed). Ref/commit targets surface checks only, so — like
// runRef — the shed is logged, not notified. A watcher that quietly shed
// surfaces would turn a missing signal into an apparent all-clear.
func (p *poller) applyTier(tier monitor.QueryTier, retried bool) {
	p.setTier(tier)

	if p.key.kind == backend.KindRef || p.key.kind == backend.KindCommit {
		if tier == monitor.TierNoAnnotations {
			fmt.Fprintf(os.Stderr, "gh-monitor: %s: graphql budget low, dropping annotations from polls\n",
				p.label())
		}
		return
	}

	shed := tier.ShedSurfaces()
	var msg string
	if retried {
		msg = fmt.Sprintf("⚠️ GraphQL budget on %s: the query exceeded its resource limit. The retry did not read %s", p.label(), shed)
	} else if len(shed) > 0 {
		msg = fmt.Sprintf("⚠️ GraphQL budget low on %s: no longer watching %s until the budget recovers; PR status and check outcomes remain watched",
			p.label(), shed)
	} else {
		msg = fmt.Sprintf("✅ GraphQL budget recovered on %s: resuming full monitoring", p.label())
	}
	p.broadcast(monitor.Event{Type: monitor.EventDegraded, Notice: msg})
}

// broadcast fans a loop-level event out to every subscriber. It never blocks
// on a slow consumer and never drops a notice: each subscriber queues it (see
// sub.notify). A notice is not repeated later, because the degradation ledger
// announces an episode once (issue #66), so a dropped declaration would leave
// the blind window undeclared for its whole length (issue #264).
func (p *poller) broadcast(ev monitor.Event) {
	u := backend.Update{
		Target: monitor.TargetOf(p.identity),
		Event:  ev,
		At:     time.Now(),
		Source: backend.SourceHub,
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for s := range p.subs {
		s.notify(u)
	}
}

// label renders the identity for notifications, in the same shape the
// renderer's degradedLabel uses for each kind.
func (p *poller) label() string {
	return labelFor(p.key, p.identity)
}

// labelFor renders an identity of the given key's kind for notifications.
func labelFor(k pollerKey, id resolver.Identity) string {
	switch k.kind {
	case backend.KindRef:
		return fmt.Sprintf("%s/%s@%s", id.Owner, id.Repo, id.Ref)
	case backend.KindCommit:
		sha := id.CommitSHA
		if len(sha) > 7 {
			sha = sha[:7]
		}
		return fmt.Sprintf("%s/%s@%s", id.Owner, id.Repo, sha)
	case backend.KindRun:
		return fmt.Sprintf("%s/%s run #%d", id.Owner, id.Repo, id.RunID)
	case backend.KindRepo:
		return fmt.Sprintf("%s/%s", id.Owner, id.Repo)
	default:
		return fmt.Sprintf("%s/%s#%d", id.Owner, id.Repo, id.Number)
	}
}

// ---------------------------------------------------------------------------
// Subscriber
// ---------------------------------------------------------------------------

// sub is one consumer's handle: its own distillation (raw payload → status
// with this consumer's snapshot options), its own diff engine (a consume
// closure over one of the monitor package's per-kind consumers), a buffered
// snapshot inbox, a queue of loop-level notices (degraded / tier-shed), and
// an output channel of updates.
type sub struct {
	// mu guards handle and snapOpts, the state mutated after creation: loop's
	// Consume, ExportState's baseline read and takeResume's restore on the
	// handoff path change handle, and the poller changes snapOpts when the
	// ruleset or the tier changes (see setSnapOpts).
	mu         sync.Mutex
	distill    func(raw any, snapOpts monitor.SnapshotOptions) backend.Status
	handle     consumerHandle
	cursorOf   func(raw any) string
	snapOpts   monitor.SnapshotOptions
	snapshotCh chan snapshot
	// noticeMu guards notices, the loop-level notices waiting for loop to
	// send them. noticeWake (capacity 1) tells loop the queue is not empty.
	noticeMu   sync.Mutex
	notices    []backend.Update
	noticeWake chan struct{}
	out        chan backend.Update
	done       chan struct{}
	resumeID   string
	target     backend.Target
	watchOpts  backend.WatchOptions
	hub        *Hub
	// seq is this subscription's position in the attach order. A stash from a
	// subscription with a lower seq than the ResumeID's current owner loses
	// (issue #216).
	seq uint64
}

// loop owns the consumer's diff goroutine. It reads raw payloads from the
// poller, distills each with the consumer's own SnapshotOptions (so
// IgnoredBots stay per-consumer), diffs against the consumer's own baseline,
// and emits notifications until done is closed or the target reaches a
// terminal state (merged/closed PR, closed issue, completed run), at which
// point it closes the output channel so daemon clients get a clean EOF.
// setSnapOpts changes the consumer's snapshot options under its lock, since
// loop reads them from another goroutine.
func (s *sub) setSnapOpts(change func(*monitor.SnapshotOptions)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	change(&s.snapOpts)
}

// wakeOnce signals ch without blocking. ch has capacity 1, so a signal
// already pending covers this one: the reader drains all queued work per
// signal.
func wakeOnce(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

// notify queues a loop-level notice for loop to send, without blocking the
// poller. The queue has no fixed bound, because a bounded one has to drop a
// notice when it is full, and no later notice repeats a dropped one (issue
// #264). Its growth is bounded in practice: every notice is a state change
// (an episode starting or ending, a tier or mode change, a broker
// transition), never one per poll, and a consumer that stops reading for good
// ends its watch, which closes done.
func (s *sub) notify(u backend.Update) {
	s.noticeMu.Lock()
	s.notices = append(s.notices, u)
	s.noticeMu.Unlock()
	wakeOnce(s.noticeWake)
}

// sendNotices sends every queued notice to out, oldest first. It returns
// false when done closed before all of them were sent.
func (s *sub) sendNotices() bool {
	s.noticeMu.Lock()
	pending := s.notices
	s.notices = nil
	s.noticeMu.Unlock()
	for _, u := range pending {
		// Loop-level notices (degraded, tier-shed) pass straight through.
		u.Source = backend.SourceHub
		select {
		case s.out <- u:
		case <-s.done:
			return false
		}
	}
	return true
}

func (s *sub) loop() {
	for {
		select {
		case snap, ok := <-s.snapshotCh:
			// The poller queues a notice before it hands over the snapshot
			// that follows it, so sending the queue first keeps the order:
			// a recovery notice reaches the consumer before the fresh
			// snapshot, never after it (issues #99, #102).
			if !s.sendNotices() {
				close(s.out)
				return
			}
			if !ok {
				close(s.out)
				return
			}
			raw := snap.raw
			emit := func(u backend.Update) {
				// Every update this hub delivers was paid for with a fetch
				// (issue #122): the source says so, so a log can tell a
				// hub-served update from one a sub-daemon delivered. The
				// backend says why that fetch ran — a timer tick, a broker
				// wake, or an Event Streams event.
				u.Source = backend.SourceHub
				u.Backend = snap.via
				select {
				case s.out <- u:
				case <-s.done:
				}
			}
			if s.cursorOf != nil {
				cursor := s.cursorOf(raw)
				inner := emit
				emit = func(u backend.Update) {
					u.Cursor = cursor
					inner(u)
				}
			}
			s.mu.Lock()
			snapOpts := s.snapOpts
			s.mu.Unlock()
			curr := s.distill(raw, snapOpts)
			// One poll's diff goes out as one batch, so a --until watch
			// can print the rest of the batch that fired it (issue #116).
			add, flush := backend.Batch(emit)
			s.mu.Lock()
			terminal := s.handle.consume(curr, add)
			s.mu.Unlock()
			flush()
			// Keep the baseline this watcher has been shown, so it can come
			// back under the same ResumeID even while this subscription is
			// still attached: a self-replaced watch reconnects long before the
			// daemon notices that the old connection is gone (issue #216).
			s.hub.stashResume(s)
			if terminal {
				close(s.out)
				return
			}
		case <-s.noticeWake:
			if !s.sendNotices() {
				close(s.out)
				return
			}
		case <-s.done:
			close(s.out)
			return
		}
	}
}
