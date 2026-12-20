package main

import (
	"context"
	"os"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// On SIGTERM Kit stops claiming jobs and opening sandboxes first, and
// does not come back from shutdown (so main cannot exit) until agent
// runs have saved their files.
func TestShutdownWaitsForRunsToSave(t *testing.T) {
	var order []string
	saving := make(chan struct{})
	release := make(chan struct{})
	var saved atomic.Bool
	steps := shutdownSteps{
		stopClaiming: func() { order = append(order, "stop claiming") },
		drainSandbox: func() { order = append(order, "drain sandbox") },
		saveRuns: func(ctx context.Context) int {
			close(saving)
			select {
			case <-release:
				saved.Store(true)
			case <-ctx.Done():
			}
			return 1
		},
		stopHTTP: func(context.Context) error { return nil },
	}
	sig := make(chan os.Signal, 1)
	done := make(chan struct{})
	go func() {
		awaitShutdown(context.Background(), sig, steps)
		close(done)
	}()
	select {
	case <-done:
		t.Fatal("shut down with no signal")
	case <-time.After(50 * time.Millisecond):
	}
	sig <- syscall.SIGTERM
	<-saving
	if len(order) != 2 || order[0] != "stop claiming" || order[1] != "drain sandbox" {
		t.Fatalf("before saving runs: %v; want claiming stopped and the sandbox drained first", order)
	}
	select {
	case <-done:
		t.Fatal("shutdown returned while runs were still saving")
	case <-time.After(200 * time.Millisecond):
	}
	close(release)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("shutdown never returned")
	}
	if !saved.Load() {
		t.Fatal("shutdown returned without the runs saved")
	}
}

// The gate shutdown closes sits over the deploy fence: closed, the
// scheduler claims nothing, whatever the fence says.
func TestStopGate(t *testing.T) {
	g := (&stopGate{}).over(fenceStub(true))
	if !g.Active() {
		t.Fatal("gate over an active fence should be active")
	}
	g.stopped.Store(true)
	if g.Active() {
		t.Fatal("a stopped gate must not be active")
	}
	if (&stopGate{}).over(fenceStub(false)).Active() {
		t.Fatal("gate over an inactive fence must not be active")
	}
}

type fenceStub bool

func (f fenceStub) Active() bool { return bool(f) }
