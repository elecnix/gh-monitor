package backend

import (
	"encoding/json"
	"fmt"
	"sync"
	"time"
)

// Status is the distilled state of a Target at one observation. The concrete
// types are per-kind (a pull request status, an issue status, and so on);
// this interface exists so an Update can carry any of them.
//
// A Status is optional on an Update. A backend that is told a specific thing
// changed, without re-reading the whole target, leaves it nil — the renderer
// then works from the Event alone.
type Status interface {
	// TargetKind reports which kind of target this status describes.
	TargetKind() Kind
}

// Update is one delivered observation: what changed, and the state it was
// observed in.
type Update struct {
	// ID is a stable identity for this update. When two Updates carry the
	// same non-empty ID the second is a redelivery and is dropped, so a
	// backend with at-least-once delivery does not notify twice. An empty ID
	// disables deduplication for that update.
	ID string `json:"id,omitempty"`

	// Target is the thing this update is about.
	Target Target `json:"target"`

	// Event is the change itself.
	Event Event `json:"event"`

	// Source names the serving path this update came from: the polling hub,
	// or the name of the sub-daemon that served it (issue #122). It is empty
	// when the producing backend does not say — a backend that cannot
	// distinguish its paths leaves it unset rather than claiming one.
	//
	// It exists because the two paths cost different things and fail
	// differently: a hub-served update was paid for with an API poll, while
	// a sub-daemon-served one arrived through a webhook. A log that does not
	// say which one delivered an update cannot answer "did the hub spend a
	// poll on this?" or "did the sub-daemon see this?".
	Source string `json:"source,omitempty"`

	// Backend names the wake path that made the producing fetch run:
	// BackendEventStreams when a GitHub Event Streams event (or a stream that
	// just opened) triggered it, BackendBroker when a webhook broker's wake
	// did, and BackendPolling for a timer tick or the first read of a watch.
	// It is empty on notices, which no fetch produced.
	//
	// Source says which process delivered an update; Backend says why the
	// read behind it happened. A watch can be served by Event Streams and
	// still see a conversation comment through a poll, because Event Streams
	// sends no event for one, and the log has to be able to say so.
	Backend string `json:"backend,omitempty"`

	// Status is the target's state at observation time, or nil when the
	// backend does not have one.
	Status Status `json:"-"`

	// Cursor is an opaque resume token. When non-empty a caller may pass it
	// back as WatchOptions.Since to resume from this point.
	Cursor string `json:"cursor,omitempty"`

	// At is when the change was observed.
	At time.Time `json:"at"`

	// Terminal marks the target as finished — a merged or closed pull
	// request, a completed run, a closed issue. The Source closes its channel
	// after delivering a terminal update.
	Terminal bool `json:"terminal,omitempty"`

	// More reports that another update from the same observation follows
	// this one: one poll's diff arrives as a batch, and every update in the
	// batch but the last carries More. A --until watch uses it to print the
	// rest of the batch that fired it before it exits. A Source that never
	// sets it delivers each update as a batch of its own.
	More bool `json:"more,omitempty"`

	// RawStatus holds the encoded Status when an Update arrives from an
	// external backend and no decoder is registered for its kind. It lets a
	// consumer pass the payload through rather than lose it silently.
	RawStatus json.RawMessage `json:"status,omitempty"`
}

// WatchOptions configures a Watch call. Every field is advisory: a backend
// that cannot honour one ignores it rather than failing.
type WatchOptions struct {
	// Since is an opaque cursor from a previous Update. Empty means "start
	// from now" — deliver changes from this moment on. For repo targets it is
	// the createdAt cursor: items created at or before it are suppressed
	// before distillation, and every update the backend emits carries the new
	// position in Update.Cursor. PR and issue targets ignore it; resume for
	// those kinds goes through Baseline.
	Since string `json:"since,omitempty"`

	// Kinds narrows the event types the caller cares about. Empty means all.
	// A backend may deliver more than requested; the caller filters again.
	Kinds []EventType `json:"kinds,omitempty"`

	// Interval is the caller's preferred cadence. A backend that polls uses
	// it; one that does not ignores it.
	//
	// The gh-monitor shared-poller daemon ignores it, and cannot honour it: a
	// poller is shared by every watcher on a target, so its cadence is the
	// hub's own, fixed at construction (hub.New) from the daemon's --interval
	// and the pollInterval preference. Honouring a per-watch value would
	// retune every other watcher's poll rate. A watch served by a running
	// daemon therefore gets that daemon's cadence; the client says so on
	// stderr rather than let the caller believe this value was applied.
	Interval time.Duration `json:"interval,omitempty"`

	// Timeout stops the watch after this duration. Zero means run until the
	// target is terminal or the context is cancelled.
	//
	// Ownership is every relay boundary on the path, not one layer: a Source
	// that shares polling across subscribers (the gh-monitor daemon's hub)
	// cannot enforce it, because it outlives any single watch. Each boundary
	// that forwards this stream — hubSource.Watch on the daemon side, a mux
	// fallback or sub-daemon handoff, and the client's own loop — closes the
	// channel when the deadline passes, and the client is the one that reports
	// the timeout and maps it to an exit code. Applying it at several layers
	// is deliberate: the client must not depend on any one of them still
	// working (a sub-daemon that lost its broker connection keeps a stream
	// open past the deadline).
	Timeout time.Duration `json:"timeout,omitempty"`

	// Once asks for the target's current actionable state rather than an
	// ongoing watch: deliver what is true now, then close the channel. A
	// Source that cannot distinguish the two should emit its current state
	// and close, which is the useful approximation.
	Once bool `json:"once,omitempty"`

	// IgnoredAuthors drops activity by these logins before it is reported.
	IgnoredAuthors []string `json:"ignored_authors,omitempty"`

	// AnnotationLevels limits which check-annotation severities are reported
	// (for example "warning", "failure"). Empty means the backend's default.
	AnnotationLevels []string `json:"annotation_levels,omitempty"`

	// AnnotationChecks limits which check runs' annotations are reported
	// (for example "dupdelta"). Empty means every check. It is the
	// per-check-name counterpart of AnnotationLevels, and the two apply
	// together: an annotation survives only when its level AND its check
	// name pass.
	AnnotationChecks []string `json:"annotation_checks,omitempty"`

	// AnnotationExcludeChecks names check runs whose annotations must not be
	// reported, whatever the allow list says. It exists because an allow list is
	// a single point of failure: one typo and the watch goes silent without
	// anyone noticing, so the operator needs a way to say "everything except
	// this" that cannot silently match nothing.
	AnnotationExcludeChecks []string `json:"annotation_exclude_checks,omitempty"`

	// RepeatUnresolved asks for still-open items to be re-reported on every
	// observation rather than only when they first appear.
	RepeatUnresolved bool `json:"repeat_unresolved,omitempty"`

	// ResumeID identifies one continuous watch across reconnects. A client
	// that re-establishes a dropped stream re-sends the same ID, and a backend
	// that kept the watcher's state (the shared-poller daemon, across an
	// upgrade handoff) resumes from the baseline it saw last instead of
	// replaying everything it currently knows. Empty means the watch has no
	// history to resume.
	ResumeID string `json:"resume_id,omitempty"`

	// Baseline is a JSON-encoded Status from a previous watch — the
	// per-instance cursor snapshot (issue #32). When set, the backend diffs
	// its first observation against this baseline instead of an empty one, so
	// a restart delivers only what changed while offline. Empty means start
	// from an empty baseline. A backend whose kind has no baseline concept
	// ignores it.
	Baseline string `json:"baseline,omitempty"`
}

// ---------------------------------------------------------------------------
// Status decoding for updates that arrive encoded
// ---------------------------------------------------------------------------

var (
	statusMu       sync.RWMutex
	statusDecoders = map[Kind]func([]byte) (Status, error){}
)

// RegisterStatusDecoder teaches this package how to decode a Status of the
// given kind from JSON, so Updates that arrive from an external backend carry
// a usable Status rather than opaque bytes. The built-in status types
// register themselves; an out-of-tree backend with its own status types may
// register those too.
func RegisterStatusDecoder(k Kind, decode func([]byte) (Status, error)) {
	statusMu.Lock()
	defer statusMu.Unlock()
	statusDecoders[k] = decode
}

// DecodeStatus decodes raw into the Status type registered for k. It returns
// a nil Status and no error when no decoder is registered — an unknown status
// shape is a reason to render from the Event alone, not to drop the update.
func DecodeStatus(k Kind, raw []byte) (Status, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, nil
	}
	statusMu.RLock()
	decode := statusDecoders[k]
	statusMu.RUnlock()
	if decode == nil {
		return nil, nil
	}
	st, err := decode(raw)
	if err != nil {
		return nil, fmt.Errorf("decode %s status: %w", k, err)
	}
	return st, nil
}

// MarshalJSON encodes the Update with its Status inlined, so the wire form is
// a single self-contained object.
func (u Update) MarshalJSON() ([]byte, error) {
	type alias Update // avoid recursing into this method
	out := alias(u)
	if u.Status != nil {
		raw, err := json.Marshal(u.Status)
		if err != nil {
			return nil, fmt.Errorf("encode status: %w", err)
		}
		out.RawStatus = raw
	}
	return json.Marshal(out)
}

// UnmarshalJSON decodes an Update, resolving RawStatus into a typed Status
// when a decoder is registered for the target's kind. When none is, RawStatus
// is preserved so the payload is passed through rather than lost.
func (u *Update) UnmarshalJSON(data []byte) error {
	type alias Update
	var in alias
	if err := json.Unmarshal(data, &in); err != nil {
		return err
	}
	*u = Update(in)
	st, err := DecodeStatus(u.Target.Kind, u.RawStatus)
	if err != nil {
		return err
	}
	if st != nil {
		u.Status = st
		u.RawStatus = nil
	}
	return nil
}
