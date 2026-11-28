// JSON frames, the second protocol this transport speaks.
//
// A host that dials an endpoint whose path is /hosts talks to the Hub: one
// Durable Object in front of a GitHub App's webhook, holding one WebSocket per
// host and writing one text frame per delivery to each of them. The wire is
// documented in the receiver's repository, docs/HUB.md, and both ends are
// required to read it: two implementations inventing a frame is how this fails.
//
// The transport stays deliberately thin. A frame is decoded into the same
// Event the MQTT path builds, and everything above it — validity, coverage,
// the refresh a wake triggers — is shared code that knows nothing about the
// protocol that produced the Event. That is the whole point of teaching this
// package a second wire: a wake means the same thing whichever door it came
// through.
package broker

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"time"

	"github.com/gorilla/websocket"
)

// framesPath is the one path that means JSON frames. Everything else keeps
// meaning MQTT, so an existing mosquitto configuration needs no change.
const framesPath = "/hosts"

// The frame types on this wire. `event` carries an envelope; `ping` and `pong`
// are the heartbeat the Hub's runtime answers without waking the object. A
// host sends ping and ignores pong, so a heartbeat costs the Hub nothing.
const (
	frameEvent = "event"
	framePing  = "ping"
)

// framesHeartbeat is how often a host says something, and framesDeadAfter is
// how long it waits for any frame before deciding the socket is dead. Three
// missed heartbeats survive one lost frame and one slow round trip without
// declaring an outage, and a socket that is only waiting for deliveries would
// otherwise be indistinguishable from one the edge has already dropped.
const (
	framesHeartbeat = 30 * time.Second
	framesDeadAfter = 90 * time.Second
)

// framesPing is the heartbeat's exact bytes. The Hub's auto-response matches a
// whole text frame, so any whitespace here would stop matching and wake the
// object on every beat.
var framesPing = []byte(`{"type":"ping"}`)

// frame is one text frame from the Hub. The envelope's fields are embedded, so
// a delivery decodes straight into an Event and the only thing this struct adds
// is the discriminator. Unknown keys are ignored, which is what lets the Hub
// add one later without breaking an older host.
type frame struct {
	Type string `json:"type"`
	Event
}

// usesFrames reports whether a resolved endpoint names the Hub's JSON frames.
// It is a property of the path and of nothing else: no header, no scheme and no
// environment variable can turn an MQTT endpoint into a frames endpoint.
func usesFrames(endpoint string) bool {
	u, err := url.Parse(endpoint)
	if err != nil {
		return false
	}
	return u.Path == framesPath
}

// Frames reports whether this configuration speaks the Hub's JSON frames
// rather than MQTT. The daemon asks it to describe the transport it is actually
// running, instead of naming a topic the frames path never subscribes to.
func (c Config) Frames() bool { return usesFrames(c.Endpoint) }

// decodeEvent is the one decoder both protocols use. MQTT delivers the envelope
// as a message payload and the Hub delivers it as a text frame with a `type`
// key; once the bytes are in hand the two are the same document. Keeping one
// decoder is what makes "a frame becomes the same Event the MQTT path builds" a
// fact rather than two functions that happen to agree today.
func decodeEvent(payload []byte) (Event, bool) {
	var evt Event
	if err := json.Unmarshal(payload, &evt); err != nil {
		return Event{}, false
	}
	return evt, true
}

// decodeFrame turns one text frame into an Event, and says whether it was a
// delivery at all: a pong, or anything else that is not type `event`, is not.
func decodeFrame(payload []byte) (Event, string, bool) {
	var f frame
	if err := json.Unmarshal(payload, &f); err != nil {
		return Event{}, "", false
	}
	if f.Type != frameEvent {
		return Event{}, f.Type, false
	}
	// The envelope's five fields sat at the top level, so they decoded into the
	// embedded Event above. Only `type` was consumed by the discriminator.
	return f.Event, f.Type, true
}

// connectFrames opens one Hub session: it dials with the host's bearer token,
// reports the connection live, then reads until the session ends.
//
// The token is the host's identity on this wire, and the Hub stores only its
// SHA-256, so there is nothing to send on connect beyond the handshake itself —
// no hello, no subscribe, no registry message. An endpoint that names /hosts
// without a token is a configuration error and is reported as one, rather than
// dialled and refused: a 401 from the Hub would look exactly like a revoked
// token, and the two want different fixes.
func connectFrames(ctx context.Context, endpoint, token string, onConnect func(), onEvent func(Event)) error {
	if token == "" {
		return fmt.Errorf("endpoint %s speaks the Hub's JSON frames, which authenticate a host with a token: set %s", endpoint, envToken)
	}

	header := http.Header{}
	header.Set("Authorization", "Bearer "+token)
	dialer := websocket.Dialer{HandshakeTimeout: 15 * time.Second}
	conn, resp, err := dialer.DialContext(ctx, endpoint, header)
	if err != nil {
		// The handshake response is the only place a refusal's status is
		// legible, and a 401 is the one status worth naming: it says the token
		// is unknown or revoked, which no amount of retrying fixes.
		if resp != nil {
			return fmt.Errorf("connect: %w (handshake answered %s)", err, resp.Status)
		}
		return fmt.Errorf("connect: %w", err)
	}
	defer func() { _ = conn.Close() }()

	// The Hub writes nothing on connect, so a healthy session is silent until
	// either a delivery or a pong arrives. onConnect therefore means "the
	// handshake was accepted", which is the same moment the MQTT path means by
	// "the subscription was confirmed".
	onConnect()

	sessionCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	go heartbeat(sessionCtx, conn)
	go func() {
		<-sessionCtx.Done()
		// Unblocks the read below the moment ctx is cancelled, so a shutdown
		// does not wait for the next frame.
		_ = conn.Close()
	}()

	for {
		_ = conn.SetReadDeadline(time.Now().Add(framesDeadAfter))
		kind, data, err := conn.ReadMessage()
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return fmt.Errorf("read: %w", err)
		}
		if kind != websocket.TextMessage {
			// The wire is text frames only. A binary frame is not a delivery and
			// not a heartbeat, so it is ignored rather than guessed at.
			continue
		}
		evt, kindName, ok := decodeFrame(data)
		if !ok {
			// A pong is the expected case and needs no log line: it is the
			// heartbeat working. Anything else is worth one, because a frame
			// this host does not understand is a version mismatch between the
			// two ends of a wire both are required to read.
			if kindName != "pong" {
				log.Printf("[degraded] broker: ignoring a frame of type %q (expected %q)", kindName, frameEvent)
			}
			continue
		}
		onEvent(evt)
	}
}

// heartbeat says something every framesHeartbeat, so the edge keeps the socket
// and a dead one is noticed. The Hub's runtime answers each ping with a pong
// without waking the object, which is why the text pair exists at all.
func heartbeat(ctx context.Context, conn *websocket.Conn) {
	ticker := time.NewTicker(framesHeartbeat)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := conn.WriteMessage(websocket.TextMessage, framesPing); err != nil {
				// The reader sees the same failure and ends the session; there
				// is nothing to report twice.
				return
			}
		}
	}
}
