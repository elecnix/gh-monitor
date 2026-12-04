package backend

import "context"

// Capability names one half of the backend surface. A backend registers the
// capabilities it implements and nothing else.
type Capability string

const (
	// CapSource means the backend delivers Updates (notifications).
	CapSource Capability = "source"
	// CapReader means the backend returns the current Status (queries).
	CapReader Capability = "reader"
	// CapCoverage means the backend reports, per repository, whether it is
	// receiving events for it. The daemon routes a repository's watches to
	// the backend only while it reports the repository as covered.
	CapCoverage Capability = "coverage"
)

// Source delivers Updates for a Target. It is the notification capability.
type Source interface {
	// Watch returns a channel of Updates for t. The channel is closed when
	// the target reaches a terminal state, the timeout elapses, or ctx is
	// cancelled. An error is returned only when the watch could not be
	// started at all; a failure afterwards is delivered as an EventDegraded
	// update instead, because a watcher that goes quiet must never read as
	// all-clear.
	Watch(ctx context.Context, t Target, opts WatchOptions) (<-chan Update, error)
}

// Reader returns the current Status of a Target. It is the query capability,
// used by `--once` and by any Source that discovers state by reading it.
type Reader interface {
	Read(ctx context.Context, t Target) (Status, error)
}

// Provider is what a backend implements to register itself. It registers only
// the capabilities it has, for only the kinds it covers.
type Provider interface {
	// Name identifies the backend in `gh monitor backends`, in --backend, and
	// in diagnostics.
	Name() string
	// Register adds this backend's capabilities to the registry.
	Register(*Registry) error
}

// SourceHub is the Update.Source value for an update the polling hub
// delivered. The hub is the daemon's own shared poller: an update it
// delivered was paid for with an API fetch.
//
// A sub-daemon-served update carries the sub-daemon's own name instead, so
// the two serving paths are told apart in a log (issue #122).
const SourceHub = "hub"

// The Update.Backend values: the wake path behind the fetch that produced an
// update. Every watch is served by the first of them that works, in this
// order, and falls back down the list when one stops working.
const (
	// BackendEventStreams is a fetch woken by GitHub Event Streams.
	BackendEventStreams = "event-streams"
	// BackendBroker is a fetch woken by a webhook broker, or an update a
	// webhook-driven sub-daemon delivered.
	BackendBroker = "broker"
	// BackendPolling is a fetch the poll timer ran, or the first read of a
	// watch.
	BackendPolling = "polling"
)

// SourceFunc adapts a plain function to the Source interface.
type SourceFunc func(ctx context.Context, t Target, opts WatchOptions) (<-chan Update, error)

// Watch implements Source.
func (f SourceFunc) Watch(ctx context.Context, t Target, opts WatchOptions) (<-chan Update, error) {
	return f(ctx, t, opts)
}

// ReaderFunc adapts a plain function to the Reader interface.
type ReaderFunc func(ctx context.Context, t Target) (Status, error)

// Read implements Reader.
func (f ReaderFunc) Read(ctx context.Context, t Target) (Status, error) { return f(ctx, t) }
