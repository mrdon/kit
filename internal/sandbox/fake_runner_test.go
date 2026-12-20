package sandbox

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	"github.com/sourcegraph/jsonrpc2"

	"github.com/mrdon/kit/internal/sandbox/proto"
	"github.com/mrdon/kit/internal/sandbox/runner"
	"github.com/mrdon/kit/internal/services"
)

// fakeRunner is a runner written by an adversary: it holds a real,
// registered key, speaks the protocol, and answers Kit's calls with
// whatever a test scripts. It stands for the fact that a runner is the
// tenant's hardware, and Kit must not take its word for anything.
type fakeRunner struct {
	t       *testing.T
	id      uuid.UUID
	key     ed25519.PrivateKey
	connMu  sync.Mutex
	conn    *jsonrpc2.Conn // use link() off the test goroutine
	closes  atomic.Int32   // session.close calls received
	cancels atomic.Int32   // cancel notifications received
	// answer scripts exec, read and changed_files.
	answer func(method string) (any, *jsonrpc2.Error)
	// raw, when set, sees every request first; handled false passes it on.
	raw    func(req *jsonrpc2.Request) (res any, rerr *jsonrpc2.Error, handled bool)
	tenant *services.Caller
}

// reconnect dials again as the same runner and says hello.
func (k *kit) reconnect(f *fakeRunner, hello proto.HelloParams) error {
	k.t.Helper()
	ws, nonce := k.dialRunner(f.tenant, f.id, f.key)
	conn := jsonrpc2.NewConn(context.Background(), proto.NewStream(ws),
		jsonrpc2.AsyncHandler(jsonrpc2.HandlerWithError(f.handle).SuppressErrClosed()), jsonrpc2.SetLogger(quietLogger{}))
	f.connMu.Lock()
	f.conn = conn
	f.connMu.Unlock()
	if hello.Proof == "" {
		hello.Proof = proof(f.key, f.id, nonce)
	}
	hello.Limits, hello.RootMode = "systemd", "image"
	return f.call(proto.MethodHello, hello, nil)
}

// dialRunner opens the stream with a valid connect token and returns the
// socket and Kit's nonce for it.
func (k *kit) dialRunner(c *services.Caller, id uuid.UUID, key ed25519.PrivateKey) (*websocket.Conn, string) {
	k.t.Helper()
	tok, err := jwt.NewWithClaims(jwt.SigningMethodEdDSA, claimsFor(id, c.TenantID, time.Minute)).SignedString(key)
	if err != nil {
		k.t.Fatal(err)
	}
	ws, resp, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(k.url, "http")+proto.PathStream,
		http.Header{"Authorization": {"Bearer " + tok}})
	if err != nil {
		k.t.Fatalf("dialing the stream: %v", err)
	}
	defer resp.Body.Close()
	k.t.Cleanup(func() { _ = ws.Close() })
	return ws, resp.Header.Get(proto.NonceHeader)
}

func (f *fakeRunner) handle(_ context.Context, _ *jsonrpc2.Conn, req *jsonrpc2.Request) (any, error) {
	if f.raw != nil {
		if res, rerr, handled := f.raw(req); handled {
			if rerr != nil {
				return nil, rerr
			}
			return res, nil
		}
	}
	switch req.Method {
	case proto.MethodPing, proto.MethodWrite:
		return struct{}{}, nil
	case proto.MethodSessionOpen:
		return proto.SessionOpenResult{}, nil
	case proto.MethodSessionClose:
		f.closes.Add(1)
		return struct{}{}, nil
	case proto.MethodCancel:
		f.cancels.Add(1)
		return nil, nil //nolint:nilnil // a notification
	}
	if req.Method == proto.MethodAck {
		return nil, nil //nolint:nilnil // a notification
	}
	if f.answer == nil {
		return nil, &jsonrpc2.Error{Code: jsonrpc2.CodeMethodNotFound, Message: "unscripted: " + req.Method}
	}
	res, rerr := f.answer(req.Method)
	if rerr != nil {
		return nil, rerr
	}
	return res, nil
}

// proof signs Kit's nonce as a real runner's hello does.
func proof(key ed25519.PrivateKey, id uuid.UUID, nonce string) string {
	return base64.StdEncoding.EncodeToString(ed25519.Sign(key, proto.HelloProofMessage(id.String(), nonce)))
}

// connectFake registers a runner, connects and says hello. hello's Proof
// is filled in; the rest is the test's to choose.
func (k *kit) connectFake(c *services.Caller, in NewRunner, hello proto.HelloParams) *fakeRunner {
	k.t.Helper()
	state, id := k.register(c, in)
	ident, _ := runner.LoadIdentity(state)
	key, _ := ident.Key()
	f := &fakeRunner{t: k.t, id: id, key: key, tenant: c}
	ws, nonce := k.dialRunner(c, id, key)
	f.conn = jsonrpc2.NewConn(context.Background(), proto.NewStream(ws),
		jsonrpc2.AsyncHandler(jsonrpc2.HandlerWithError(f.handle).SuppressErrClosed()), jsonrpc2.SetLogger(quietLogger{}))
	hello.Proof = proof(key, id, nonce)
	if hello.Limits == "" {
		hello.Limits = "systemd"
	}
	if hello.RootMode == "" {
		hello.RootMode = "image"
	}
	if err := f.call(proto.MethodHello, hello, nil); err != nil {
		k.t.Fatalf("hello: %v", err)
	}
	k.waitOnline(c, id)
	return f
}

func (f *fakeRunner) call(method string, params, result any) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return f.link().Call(ctx, method, params, result)
}

func (f *fakeRunner) link() *jsonrpc2.Conn {
	f.connMu.Lock()
	defer f.connMu.Unlock()
	return f.conn
}

// gone reports whether Kit dropped the fake's connection within a few seconds.
func (f *fakeRunner) gone() bool {
	select {
	case <-f.conn.DisconnectNotify():
		return true
	case <-time.After(5 * time.Second):
		return false
	}
}
