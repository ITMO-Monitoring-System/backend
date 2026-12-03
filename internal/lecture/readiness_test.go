package lecture

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"monitoring_backend/internal/domain"
)

type readinessLookup struct {
	lookupFunc
	runs []domain.LectureRun
	err  error
}

func (l *readinessLookup) ListMonitoredRuns(context.Context) ([]domain.LectureRun, error) {
	return l.runs, l.err
}

func assertReadiness(t *testing.T, m *Manager, code int, snapshot string, sessions ...sessionReadiness) {
	t.Helper()
	w := httptest.NewRecorder()
	m.Readiness(w, httptest.NewRequest(http.MethodGet, "/api/service/ready", nil))
	var got processingReadiness
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if w.Code != code || got.Ready != (code == 200) || got.Snapshot != snapshot || len(got.Sessions) != len(sessions) {
		t.Fatalf("HTTP %d, %s", w.Code, w.Body)
	}
	for i, session := range sessions {
		if got.Sessions[i] != session {
			t.Fatalf("session %d: got %+v, want %+v", i, got.Sessions[i], session)
		}
	}
}

func TestProcessingReadiness(t *testing.T) {
	const id = "00000000-0000-4000-8000-000000000001"
	run := domain.LectureRun{LectureID: 7, RunID: id, StartedAt: time.Now()}
	lookup := &readinessLookup{lookupFunc: funcLookupLecture(7), runs: []domain.LectureRun{run}}
	m := NewManager(nil, "configured", lookup)
	defer m.closeConsumers()
	calls := make(chan func(bool), 2)
	m.consume = func(ctx context.Context, queue string, lectureID int64, onReady func(bool)) {
		calls <- onReady
		<-ctx.Done()
	}
	check := func(body string, when time.Time) error {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			fmt.Fprint(w, body)
		}))
		defer server.Close()
		return m.reconcile(context.Background(), server.Client(), server.URL, when)
	}
	session := sessionReadiness{LectureID: 7, RunID: id, Recognizer: "unknown"}
	assertReadiness(t, m, 503, "pending", session)
	live := `{"ok":true,"lectures":[{"lecture_id":7,"in_queue":"input.` + id + `","out_queue":"results","running":true}]}`
	if err := check(live, time.Now()); err != nil {
		t.Fatal(err)
	}
	session.Recognizer = "running"
	assertReadiness(t, m, 503, "current", session)
	var connected func(bool)
	select {
	case connected = <-calls:
	case <-time.After(time.Second):
		t.Fatal("worker was not started")
	}
	connected(true)
	session.Subscribed = true
	assertReadiness(t, m, 200, "current", session)
	connected(false)
	session.Subscribed = false
	assertReadiness(t, m, 503, "current", session)
	connected(true)
	session.Subscribed = true
	for _, tt := range []struct{ body, state string }{
		{`{"ok":true,"lectures":[]}`, "missing"},
		{`{"ok":true,"lectures":[{"lecture_id":7,"running":false}]}`, "stopped"},
	} {
		if err := check(tt.body, time.Now()); err != nil {
			t.Fatal(err)
		}
		session.Recognizer = tt.state
		assertReadiness(t, m, 503, "current", session)
	}
	if err := check(live, time.Now().Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	session.Recognizer = "unknown"
	assertReadiness(t, m, 503, "stale", session)
	if err := check(live+"garbage", time.Now()); err == nil {
		t.Fatal("invalid snapshot accepted")
	}
	assertReadiness(t, m, 503, "unavailable", session)

	// A delayed notification from the previous consumer cannot overwrite a new
	// subscription for the same lecture and queue.
	w := httptest.NewRecorder()
	m.StopLecture(w, httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"lecture_id":7,"run_id":"`+id+`"}`)))
	if w.Code != 200 {
		t.Fatal(w.Body)
	}
	if err := check(live, time.Now()); err != nil {
		t.Fatal(err)
	}
	select {
	case replacement := <-calls:
		replacement(true)
	case <-time.After(time.Second):
		t.Fatal("replacement worker was not started")
	}
	connected(false)
	session.Recognizer = "running"
	assertReadiness(t, m, 200, "current", session)

	lookup.err = errors.New("database offline")
	lookup.runs = nil
	assertReadiness(t, m, 503, "current")
}
