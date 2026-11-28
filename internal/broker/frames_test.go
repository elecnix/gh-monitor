package broker

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The envelope the Hub writes, as it appears on both wires. The only difference
// between them is the `type` discriminator, which is exactly the claim the test
// below checks: one delivery, two protocols, one Event.
const deliveryEnvelope = `{"source":"github","repository_owner":"elecnix","repository_name":"your-attention","event_type":"pull_request","pr_number":42}`

// TestFrames_DeliveryFrameBecomesTheSameEventTheMQTTPathBuilds is the whole
// point of teaching this transport a second protocol. A frame from the Hub and
// an MQTT message carrying the same envelope must produce the same Event, field
// for field, because everything above this package — validity, coverage, the
// refresh a wake triggers — must not be able to tell which door it came through.
//
// It drives a real WebSocket against a real server, so the bearer header, the
// silent handshake and the pong that is not a delivery are all exercised rather
// than mocked.
func TestFrames_DeliveryFrameBecomesTheSameEventTheMQTTPathBuilds(t *testing.T) {
	want, ok := decodeEvent([]byte(deliveryEnvelope))
	require.True(t, ok)
	require.True(t, want.Valid(), "the fixture must be a valid wake, or the comparison proves nothing")

	var (
		mu        sync.Mutex
		present   string
		received  []Event
		connected int
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		present = r.Header.Get("Authorization")
		mu.Unlock()
		conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		// The Hub says nothing on connect. A pong is the first thing a healthy
		// session usually produces, and it must not read as a wake.
		_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"pong"}`))
		_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"event",`+strings.TrimPrefix(deliveryEnvelope, `{`)))
		// Hold the session open until the client goes away.
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	}))
	defer server.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- connectFrames(ctx, strings.Replace(server.URL, "http://", "ws://", 1)+framesPath, "host-token",
			func() {
				mu.Lock()
				connected++
				mu.Unlock()
			},
			func(evt Event) {
				mu.Lock()
				received = append(received, evt)
				mu.Unlock()
				cancel()
			})
	}()

	select {
	case err := <-done:
		require.True(t, errors.Is(err, context.Canceled), "a cancelled session returns context.Canceled, got %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("the delivery frame never arrived")
	}

	mu.Lock()
	defer mu.Unlock()
	assert.Equal(t, "Bearer host-token", present, "the host token belongs in the handshake's Authorization header")
	assert.Equal(t, 1, connected, "onConnect fires once, when the handshake is accepted")
	require.Len(t, received, 1, "the pong must not be delivered as an event")
	assert.Equal(t, want, received[0], "a frame and an MQTT message carrying the same envelope produce one Event")
}

// The path is the whole switch. An endpoint that says /mqtt keeps the MQTT
// transport it has always had, which is what lets one host move to the Hub
// while every other host stays pointed at mosquitto.
func TestUsesFrames_OnlyTheHostsPath(t *testing.T) {
	for _, tc := range []struct {
		endpoint string
		want     bool
	}{
		{"wss://hooks-edge.marchildon.net/hosts", true},
		{"ws://127.0.0.1:9001/hosts", true},
		{"wss://hooks-edge.marchildon.net/mqtt", false},
		{"ws://127.0.0.1:9001", false},
		{"ws://127.0.0.1:9001/custom", false},
	} {
		assert.Equal(t, tc.want, usesFrames(tc.endpoint), tc.endpoint)
	}
}

// An endpoint that names /hosts without a token is a misconfiguration, not a
// refusal: it is reported before a socket is opened, because the Hub's bare 401
// would be indistinguishable from a revoked token, and the two want different
// fixes.
func TestConnectFrames_RefusesToDialWithoutAToken(t *testing.T) {
	err := connectFrames(context.Background(), "wss://example.invalid/hosts", "", func() { t.Fatal("connected") }, func(Event) { t.Fatal("event") })
	require.Error(t, err)
	assert.Contains(t, err.Error(), envToken)
}

// A refused handshake names its status and never the token: a 401 is the one
// answer worth putting in a log line, because it says the credential is unknown
// or revoked and that retrying cannot help.
func TestConnectFrames_NamesTheHandshakeStatusAndNotTheToken(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer server.Close()
	const token = "a-secret-that-must-not-be-logged"

	err := connectFrames(context.Background(), strings.Replace(server.URL, "http://", "ws://", 1)+framesPath, token,
		func() { t.Fatal("connected") }, func(Event) { t.Fatal("event") })
	require.Error(t, err)
	assert.Contains(t, err.Error(), "401")
	assert.NotContains(t, err.Error(), token)
}

// A frame that is well-formed JSON but not a delivery is ignored, not guessed
// at: an unreadable frame must never look like a wake for some repository.
func TestDecodeFrame_RejectsWhatIsNotADelivery(t *testing.T) {
	for _, tc := range []struct{ name, payload string }{
		{"pong", `{"type":"pong"}`},
		{"no type", deliveryEnvelope},
		{"not json", `{`},
	} {
		_, _, ok := decodeFrame([]byte(tc.payload))
		assert.False(t, ok, tc.name)
	}
	// And the envelope still decodes through the same path MQTT uses.
	evt, kind, ok := decodeFrame([]byte(`{"type":"event",` + strings.TrimPrefix(deliveryEnvelope, `{`)))
	require.True(t, ok)
	assert.Equal(t, frameEvent, kind)
	var fromMQTT Event
	require.NoError(t, json.Unmarshal([]byte(deliveryEnvelope), &fromMQTT))
	assert.Equal(t, fromMQTT, evt)
}
