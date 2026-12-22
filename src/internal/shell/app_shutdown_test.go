package shell

import (
	"context"
	"sync/atomic"
	"testing"
	"testing/synctest"
)

func TestWindowsShutdownSignalsBeforeWaitingForWorkers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		var quitting atomic.Bool
		workerDone := make(chan struct{})
		joined := 0
		onShutdown, finish := shutdownCallbacks(true, &quitting, cancel, func() {
			<-workerDone
			joined++
		})
		returned := make(chan struct{})
		go func() {
			onShutdown()
			close(returned)
		}()
		synctest.Wait()
		select {
		case <-returned:
		default:
			close(workerDone)
			t.Fatal("Windows message thread waited for a worker")
		}
		close(workerDone)
		if !quitting.Load() || ctx.Err() == nil {
			t.Fatal("shutdown did not signal the window and runtime")
		}
		finish()
		finish()
		if joined != 1 {
			t.Fatalf("cleanup ran %d times", joined)
		}
	})
}

func TestShutdownOnStartupFailure(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var quitting atomic.Bool
	closed := false
	_, finish := shutdownCallbacks(true, &quitting, cancel, func() {
		if ctx.Err() == nil {
			t.Fatal("cleanup started before cancellation")
		}
		closed = true
	})
	finish()
	if !closed {
		t.Fatal("early return skipped cleanup")
	}
}
