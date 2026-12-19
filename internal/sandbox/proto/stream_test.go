package proto

import (
	"bytes"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// pipe returns the two ends of a WebSocket: the server's, wrapped as the
// stream under test with a short silence timeout, and the raw client.
func pipe(t *testing.T, limit func() int64) (*wsStream, *websocket.Conn) {
	t.Helper()
	got := make(chan *websocket.Conn, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err == nil {
			got <- ws
		}
	}))
	t.Cleanup(srv.Close)
	client, resp, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	server := <-got
	t.Cleanup(func() { client.Close(); server.Close() })
	s := NewLimitedStream(server, limit, nil).(*wsStream)
	s.silence = 400 * time.Millisecond
	return s, client
}

// sendSlowly writes one JSON string message in pieces with pauses.
func sendSlowly(t *testing.T, c *websocket.Conn, pieces int, pause time.Duration, finish bool) {
	t.Helper()
	w, err := c.NextWriter(websocket.TextMessage)
	if err != nil {
		t.Error(err)
		return
	}
	_, _ = w.Write([]byte(`"`))
	for range pieces {
		// Larger than gorilla's write buffer, so each piece goes out.
		if _, err := w.Write(bytes.Repeat([]byte("x"), 8<<10)); err != nil {
			return
		}
		time.Sleep(pause)
	}
	if finish {
		_, _ = w.Write([]byte(`"`))
		_ = w.Close()
	}
}

// A message that takes longer than the silence timeout to arrive is fine
// as long as it keeps arriving; one that stalls is cut.
func TestStreamDeadlineFollowsProgress(t *testing.T) {
	s, client := pipe(t, nil)
	go sendSlowly(t, client, 12, 100*time.Millisecond, true) // 1.2 s in all, never silent for 400 ms
	var got string
	if err := s.ReadObject(&got); err != nil {
		t.Fatalf("a slow but steady message was cut off: %v", err)
	}
	if len(got) != 12*(8<<10) {
		t.Fatalf("read %d bytes", len(got))
	}

	s, client = pipe(t, nil)
	go sendSlowly(t, client, 1, 2*time.Second, false) // starts, then nothing
	start := time.Now()
	if err := s.ReadObject(&got); err == nil {
		t.Fatal("a stalled message was read")
	}
	if took := time.Since(start); took > 1500*time.Millisecond {
		t.Fatalf("a stalled message held the reader for %s", took)
	}
}

// The cap is asked for per message, and a message over it ends the read.
func TestStreamMessageCap(t *testing.T) {
	limit := int64(1024)
	s, client := pipe(t, func() int64 { return limit })
	send := func(n int) {
		if err := client.WriteJSON(strings.Repeat("x", n)); err != nil {
			t.Error(err)
		}
	}
	var got string
	send(500)
	if err := s.ReadObject(&got); err != nil || len(got) != 500 {
		t.Fatalf("a message under the cap: %d bytes, %v", len(got), err)
	}
	limit = 1 << 20
	send(5000)
	if err := s.ReadObject(&got); err != nil || len(got) != 5000 {
		t.Fatalf("the cap was not re-read for the next message: %v", err)
	}
	limit = 1024
	send(5000)
	if err := s.ReadObject(&got); !errors.Is(err, ErrMessageTooLarge) {
		t.Fatalf("a message over the cap: %v", err)
	}
}

// Writing a large object in chunks produces one well-formed message.
func TestStreamWritesLargeObjects(t *testing.T) {
	s, client := pipe(t, nil)
	want := strings.Repeat("y", 300<<10)
	done := make(chan error, 1)
	go func() { done <- s.WriteObject(want) }()
	var got string
	client.SetReadLimit(MaxMessageBytes)
	if err := client.ReadJSON(&got); err != nil || got != want {
		t.Fatalf("read back %d bytes, %v", len(got), err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}
