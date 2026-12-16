package lecture

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestStopDuringSubscription(t *testing.T) {
	m := NewManager(nil, "configured", funcLookupLecture(7))
	started, stopping, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
	m.consume = func(ctx context.Context, _ string, _ int64, onReady func(bool)) {
		close(started)
		<-ctx.Done()
		close(stopping)
		<-release // Model an AMQP operation still in flight at cancellation.
		onReady(true)
	}
	call := func(handler http.HandlerFunc) <-chan int {
		code := make(chan int, 1)
		go func() {
			w := httptest.NewRecorder()
			handler(w, httptest.NewRequest(http.MethodPost, "/", strings.NewReader(
				`{"lecture_id":7,"queue":"results","run_id":"cold"}`)))
			code <- w.Code
		}()
		return code
	}
	wait := func(ch <-chan struct{}) {
		t.Helper()
		select {
		case <-ch:
		case <-time.After(time.Second):
			t.Fatal("subscription lifecycle stalled")
		}
	}
	start := call(m.StartLecture)
	wait(started)
	select {
	case code := <-start:
		t.Fatalf("worker creation returned HTTP %d before a subscription", code)
	default:
	}
	stop := call(m.StopLecture)
	wait(stopping)
	select {
	case code := <-stop:
		t.Fatalf("stop returned HTTP %d while worker still active", code)
	default:
	}
	close(release)
	if got := <-stop; got != http.StatusOK {
		t.Fatalf("stop returned %d", got)
	}
	if got := <-start; got != http.StatusServiceUnavailable {
		t.Fatalf("late subscription returned %d after stop", got)
	}
}
