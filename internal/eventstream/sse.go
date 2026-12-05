// Package eventstream subscribes to GitHub Event Streams: the public preview
// in which GitHub pushes pull-request change notifications over Server-Sent
// Events. A change on a watched pull request arrives as an event instead of
// waiting for the next poll.
//
// Like the broker transport, it is never a replacement for the fetch itself.
// An event only ever means "something happened on this pull request, read it
// now": this package never derives PR or CI state from an event, because a
// stream delivers nothing that happened while it was not open — there is no
// replay — and a watcher that inferred state from the stream would let an
// event missed during a reconnect read as "nothing changed". State always
// comes from the hub's authoritative fetch; the stream only decides when
// that fetch runs. See docs.github.com, "Using GitHub Event Streams".
package eventstream

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
)

// sseFrame is one Server-Sent Events frame: the fields a stream sends before
// a blank line delimits it. Only the fields GitHub uses are kept.
type sseFrame struct {
	ID    string
	Event string
	Data  string
}

// readSSEFrame reads one frame from r. It returns io.EOF when the stream
// ended between frames, and io.ErrUnexpectedEOF when it ended inside one.
// Comment lines (heartbeats, which start with ':') are skipped and do not
// make a frame; the blank line rule is the SSE specification's.
func readSSEFrame(r *bufio.Reader) (sseFrame, error) {
	var f sseFrame
	var data []string
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			if errors.Is(err, io.EOF) {
				// A final line without its newline still counts, per the
				// specification; anything after it is the end of the stream.
				if line == "" {
					if f.Event != "" || len(data) > 0 {
						f.Data = strings.Join(data, "\n")
						return f, nil
					}
					return sseFrame{}, io.EOF
				}
			} else {
				return sseFrame{}, err
			}
		}
		line = strings.TrimRight(line, "\r\n")
		switch {
		case line == "":
			if f.Event == "" && len(data) == 0 && f.ID == "" {
				continue // blank keep-alive between frames
			}
			f.Data = strings.Join(data, "\n")
			return f, nil
		case strings.HasPrefix(line, ":"):
			continue // a heartbeat comment
		default:
			field, value, _ := strings.Cut(line, ":")
			value = strings.TrimPrefix(value, " ")
			switch field {
			case "id":
				f.ID = value
			case "event":
				f.Event = value
			case "data":
				data = append(data, value)
			}
		}
		if err != nil { // io.EOF after a partial line: deliver it, then stop
			f.Data = strings.Join(data, "\n")
			if f.Event != "" || len(data) > 0 {
				return f, nil
			}
			return sseFrame{}, io.EOF
		}
	}
}

// retryAfter parses a Retry-After header, which GitHub sends as seconds.
// An absent or unparsable value is zero, meaning "no instruction".
func retryAfter(v string) int {
	n, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil || n < 0 {
		return 0
	}
	return n
}

// truncate shortens a message quoted from a remote response, so a body that
// is not the frame or error document expected cannot flood a log line.
func truncate(s string) string {
	const max = 200
	if len(s) <= max {
		return s
	}
	return s[:max] + "…"
}

// statusError is one non-2xx response from the Event Streams API, carrying
// what a caller needs to classify it: the status, the server's message, and
// its Retry-After instruction.
type statusError struct {
	Status     int
	Message    string
	RetryAfter int // seconds; 0 when the server gave none
	Op         string
}

func (e *statusError) Error() string {
	msg := strings.TrimSpace(e.Message)
	if msg == "" {
		msg = httpText(e.Status)
	}
	return fmt.Sprintf("event streams: %s: GitHub answered %d: %s", e.Op, e.Status, truncate(msg))
}

func httpText(status int) string {
	if t := statusText(status); t != "" {
		return t
	}
	return fmt.Sprintf("status %d", status)
}

func statusText(status int) string {
	switch status {
	case 400:
		return "bad request"
	case 401:
		return "bad credentials"
	case 403:
		return "forbidden"
	case 404:
		return "not found"
	case 422:
		return "unprocessable content"
	case 429:
		return "too many requests"
	case 500:
		return "internal server error"
	case 503:
		return "service unavailable"
	case 504:
		return "gateway timeout"
	}
	return ""
}
