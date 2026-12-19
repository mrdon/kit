package proto

import (
	"time"

	"github.com/gorilla/websocket"
	"github.com/sourcegraph/jsonrpc2"
)

// wsStream adapts a WebSocket to jsonrpc2.ObjectStream. It is the
// library's own adapter plus two things the protocol needs: a message
// size cap, and a read deadline that is pushed out on every message, so a
// side that hears nothing for SilenceTimeoutSeconds drops the socket.
type wsStream struct {
	conn    *websocket.Conn
	silence time.Duration
}

// NewStream wraps conn for jsonrpc2.NewConn. Both sides ping every
// PingIntervalSeconds, so a healthy socket is never silent for long.
func NewStream(conn *websocket.Conn) jsonrpc2.ObjectStream {
	conn.SetReadLimit(MaxMessageBytes)
	return &wsStream{conn: conn, silence: SilenceTimeoutSeconds * time.Second}
}

// NewStreamWithSilence is NewStream with a custom silence timeout (tests).
func NewStreamWithSilence(conn *websocket.Conn, silence time.Duration) jsonrpc2.ObjectStream {
	conn.SetReadLimit(MaxMessageBytes)
	return &wsStream{conn: conn, silence: silence}
}

func (s *wsStream) WriteObject(obj any) error {
	if err := s.conn.SetWriteDeadline(time.Now().Add(s.silence)); err != nil {
		return err
	}
	return s.conn.WriteJSON(obj)
}

func (s *wsStream) ReadObject(v any) error {
	if err := s.conn.SetReadDeadline(time.Now().Add(s.silence)); err != nil {
		return err
	}
	return s.conn.ReadJSON(v)
}

func (s *wsStream) Close() error { return s.conn.Close() }
