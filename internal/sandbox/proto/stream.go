package proto

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/gorilla/websocket"
	"github.com/sourcegraph/jsonrpc2"
)

// ErrMessageTooLarge is what a read fails with when a peer sends a
// message over the cap in force. The connection is then dropped.
var ErrMessageTooLarge = errors.New("message over the size cap")

// wsStream adapts a WebSocket to jsonrpc2.ObjectStream. It is the
// library's own adapter plus what the protocol needs: a message size cap,
// and deadlines that follow progress. A side that hears nothing for
// SilenceTimeoutSeconds drops the socket, but a large file crossing a slow
// link is not silence: each chunk read or written pushes the deadline out,
// so a transfer is only cut when it stalls.
type wsStream struct {
	conn    *websocket.Conn
	silence time.Duration
	// limit, when set, is asked for the cap as each message starts to
	// arrive. It lets Kit hold a runner to MaxControlBytes except while
	// a file read is outstanding.
	limit func() int64
	// activity, when set, is called as bytes arrive.
	activity func()
}

// NewStream wraps conn for jsonrpc2.NewConn. Both sides ping every
// PingIntervalSeconds, so a healthy socket is never silent for long.
func NewStream(conn *websocket.Conn) jsonrpc2.ObjectStream {
	return NewLimitedStream(conn, nil, nil)
}

// NewLimitedStream is NewStream with a per-message cap chosen by limit,
// never above MaxMessageBytes (nil means MaxMessageBytes), and an optional
// callback for every chunk that arrives.
func NewLimitedStream(conn *websocket.Conn, limit func() int64, activity func()) jsonrpc2.ObjectStream {
	conn.SetReadLimit(MaxMessageBytes)
	return &wsStream{conn: conn, silence: SilenceTimeoutSeconds * time.Second, limit: limit, activity: activity}
}

// chunk is how much is read or written between deadline extensions.
const chunk = 64 << 10

func (s *wsStream) WriteObject(obj any) error {
	raw, err := json.Marshal(obj)
	if err != nil {
		return err
	}
	if err := s.conn.SetWriteDeadline(time.Now().Add(s.silence)); err != nil {
		return err
	}
	w, err := s.conn.NextWriter(websocket.TextMessage)
	if err != nil {
		return err
	}
	for len(raw) > 0 {
		n := min(len(raw), chunk)
		if _, err := w.Write(raw[:n]); err != nil {
			return err
		}
		raw = raw[n:]
		if err := s.conn.SetWriteDeadline(time.Now().Add(s.silence)); err != nil {
			return err
		}
	}
	return w.Close()
}

func (s *wsStream) ReadObject(v any) error {
	if err := s.conn.SetReadDeadline(time.Now().Add(s.silence)); err != nil {
		return err
	}
	_, r, err := s.conn.NextReader()
	if err != nil {
		return err
	}
	limit := int64(MaxMessageBytes)
	if s.limit != nil {
		limit = min(limit, s.limit())
	}
	raw, err := io.ReadAll(io.LimitReader(progressReader{s, r}, limit+1))
	if err != nil {
		return err
	}
	if int64(len(raw)) > limit {
		return fmt.Errorf("%w (%d bytes allowed)", ErrMessageTooLarge, limit)
	}
	return json.Unmarshal(raw, v)
}

// progressReader pushes the read deadline out as a message arrives.
type progressReader struct {
	s *wsStream
	r io.Reader
}

func (p progressReader) Read(b []byte) (int, error) {
	n, err := p.r.Read(b)
	if n > 0 {
		_ = p.s.conn.SetReadDeadline(time.Now().Add(p.s.silence))
		if p.s.activity != nil {
			p.s.activity()
		}
	}
	return n, err
}

func (s *wsStream) Close() error { return s.conn.Close() }
