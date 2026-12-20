package runner

import (
	"context"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/sourcegraph/jsonrpc2"

	"github.com/mrdon/kit/internal/sandbox/proto"
)

func TestOutbox_RunsEachRequestOnce(t *testing.T) {
	o := newOutbox()
	ctx := context.Background()
	var runs atomic.Int32
	fn := func() (any, *jsonrpc2.Error) {
		runs.Add(1)
		return map[string]int{"n": int(runs.Load())}, nil
	}
	var wg sync.WaitGroup
	results := make([]string, 8)
	for i := range results {
		wg.Go(func() {
			raw, e := o.do(ctx, "s", "req-1", "h1", fn)
			if e != nil {
				t.Error(e)
			}
			results[i] = string(raw)
		})
	}
	wg.Wait()
	if runs.Load() != 1 {
		t.Fatalf("ran %d times, want 1", runs.Load())
	}
	for _, r := range results {
		if r != `{"n":1}` {
			t.Fatalf("a repeat got %q, want the first run's result", r)
		}
	}
	// The same id in another session is another request.
	if _, e := o.do(ctx, "other", "req-1", "h1", fn); e != nil || runs.Load() != 2 {
		t.Fatalf("another session's request: %v, runs %d", e, runs.Load())
	}
}

func TestOutbox_RefusesAnIDReusedForADifferentRequest(t *testing.T) {
	o := newOutbox()
	ctx := context.Background()
	ran := false
	if _, e := o.do(ctx, "s", "req-1", "h1", func() (any, *jsonrpc2.Error) { return "first", nil }); e != nil {
		t.Fatal(e)
	}
	_, e := o.do(ctx, "s", "req-1", "h2", func() (any, *jsonrpc2.Error) { ran = true; return "second", nil })
	if e == nil || e.Code != proto.CodeReplayMismatch || ran {
		t.Fatalf("a reused id with different params: err %v, ran %v", e, ran)
	}
	if _, e := o.replay(ctx, proto.ReplayParams{SessionID: "s", ID: "req-1", Hash: "h2"}); e == nil || e.Code != proto.CodeReplayMismatch {
		t.Fatalf("replay with the wrong hash = %v", e)
	}
}

func TestOutbox_ReplayStates(t *testing.T) {
	o := newOutbox()
	ctx := context.Background()
	res, e := o.replay(ctx, proto.ReplayParams{SessionID: "s", ID: "never", Hash: "h"})
	if e != nil || res.State != proto.ReplayUnknown {
		t.Fatalf("replay of a request never received = %+v, %v", res, e)
	}
	if _, e := o.do(ctx, "s", "ok", "h", func() (any, *jsonrpc2.Error) { return "out", nil }); e != nil {
		t.Fatal(e)
	}
	_, _ = o.do(ctx, "s", "bad", "h", func() (any, *jsonrpc2.Error) { return nil, rpcErr(proto.CodeTooLarge, "too big") })
	res, e = o.replay(ctx, proto.ReplayParams{SessionID: "s", ID: "ok", Hash: "h"})
	if e != nil || res.State != proto.ReplayDone || string(res.Result) != `"out"` || res.ID != "ok" || res.Hash != "h" {
		t.Fatalf("replay of a finished request = %+v, %v", res, e)
	}
	res, e = o.replay(ctx, proto.ReplayParams{SessionID: "s", ID: "bad", Hash: "h"})
	if e != nil || res.State != proto.ReplayDone || res.Error == nil || res.Error.Code != proto.CodeTooLarge {
		t.Fatalf("replay of a failed request = %+v, %v", res, e)
	}
	// Acknowledged: the result is dropped, but the request is remembered
	// as having run, and is never run again.
	o.ack(proto.AckParams{SessionID: "s", IDs: []string{"ok"}})
	res, e = o.replay(ctx, proto.ReplayParams{SessionID: "s", ID: "ok", Hash: "h"})
	if e != nil || res.State != proto.ReplayGone {
		t.Fatalf("replay after ack = %+v, %v", res, e)
	}
	ran := false
	if _, e := o.do(ctx, "s", "ok", "h", func() (any, *jsonrpc2.Error) { ran = true; return "again", nil }); e == nil || ran {
		t.Fatalf("an acknowledged request ran again: %v, %v", e, ran)
	}
	o.drop("s")
	if o.held("s") != 0 {
		t.Fatal("a closed session's outbox was kept")
	}
}

func TestOutbox_IsBounded(t *testing.T) {
	o := newOutbox()
	ctx := context.Background()
	big := strings.Repeat("x", 1<<20)
	for i := range 3 * proto.MaxOutboxResults {
		id := "r" + string(rune('A'+i))
		if _, e := o.do(ctx, "s", id, "h", func() (any, *jsonrpc2.Error) { return big, nil }); e != nil {
			t.Fatal(e)
		}
	}
	if n := o.held("s"); n > proto.MaxOutboxResults {
		t.Fatalf("outbox holds %d results, cap %d", n, proto.MaxOutboxResults)
	}
	res, e := o.replay(ctx, proto.ReplayParams{SessionID: "s", ID: "rA", Hash: "h"})
	if e != nil || res.State != proto.ReplayGone {
		t.Fatalf("a result pushed out of the outbox = %+v, %v; it must read as run, not unknown", res, e)
	}
}
