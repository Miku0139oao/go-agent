package llm

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"strings"
)

// SSEEvent is one server-sent event: the (optional) event name and the
// concatenated data payload (multi-line data fields joined with "\n").
type SSEEvent struct {
	Event string
	Data  string
}

// ReadSSE parses a text/event-stream from r, invoking handle for each complete
// event. It uses bufio.Reader.ReadString rather than bufio.Scanner so that
// arbitrarily long data lines never hit Scanner's 64KiB token limit.
//
// It handles CRLF line endings, multi-line data fields, comment lines
// (": ..."), blank-line event dispatch, and stops cleanly at end of stream.
// The "[DONE]" sentinel is delivered to handle like any other data payload;
// callers decide whether to act on it.
//
// ReadSSE returns ctx.Err() if ctx is cancelled, handle's error if it returns
// one, or nil on clean end-of-stream.
func ReadSSE(ctx context.Context, r io.Reader, handle func(SSEEvent) error) error {
	if r == nil {
		return fmt.Errorf("llm: ReadSSE: nil reader")
	}
	br := bufio.NewReader(r)

	var (
		eventName string
		dataLines []string
		hasData   bool
	)

	dispatch := func() error {
		if !hasData {
			eventName, dataLines, hasData = "", dataLines[:0], false
			return nil
		}
		ev := SSEEvent{Event: eventName, Data: strings.Join(dataLines, "\n")}
		eventName, dataLines, hasData = "", dataLines[:0], false
		return handle(ev)
	}

	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		line, readErr := br.ReadString('\n')
		if len(line) > 0 {
			// Strip the trailing newline and any CR (handles \r\n).
			line = strings.TrimSuffix(line, "\n")
			line = strings.TrimSuffix(line, "\r")

			switch {
			case line == "":
				if err := dispatch(); err != nil {
					return err
				}
			case strings.HasPrefix(line, ":"):
				// Comment / keep-alive; ignore.
			default:
				field, value, _ := strings.Cut(line, ":")
				// A single leading space after the colon is part of the
				// framing, not the value.
				value = strings.TrimPrefix(value, " ")

				switch field {
				case "event":
					eventName = value
				case "data":
					dataLines = append(dataLines, value)
					hasData = true
				case "id", "retry":
					// Accepted but unused.
				}
			}
		}

		if readErr != nil {
			if readErr == io.EOF {
				// Dispatch a final event if the stream did not end on a
				// blank line.
				if err := dispatch(); err != nil {
					return err
				}
				return nil
			}
			return readErr
		}
	}
}

// isDoneSentinel reports whether a data payload is the OpenAI-style
// end-of-stream marker.
func isDoneSentinel(data string) bool {
	return strings.TrimSpace(data) == "[DONE]"
}
