package lecture

import (
	"context"
	"net/http"
	"time"

	"monitoring_backend/internal/http/response"
)

type runKey struct {
	lectureID int64
	runID     string
}

type recognitionSnapshot struct {
	checkedAt time.Time
	lectures  map[runKey]recognizingLecture
}

type sessionReadiness struct {
	LectureID   int64  `json:"lecture_id"`
	RunID       string `json:"run_id"`
	Recognizer  string `json:"recognizer"`
	Subscribed  bool   `json:"subscribed"`
	Interrupted bool   `json:"interrupted"`
}

type processingReadiness struct {
	Ready    bool               `json:"ready"`
	Snapshot string             `json:"snapshot"`
	Sessions []sessionReadiness `json:"sessions"`
	Error    string             `json:"error,omitempty"`
}

func (s recognitionSnapshot) status(now time.Time) string {
	switch {
	case s.checkedAt.IsZero():
		return "pending"
	case s.lectures == nil:
		return "unavailable"
	case now.Sub(s.checkedAt) > 3*recoveryInterval:
		return "stale"
	default:
		return "current"
	}
}

func (s recognitionSnapshot) recognizerStatus(key runKey) string {
	if item, ok := s.lectures[key]; ok {
		if *item.Running {
			return "running"
		}
		return "stopped"
	}
	// Older recognizers can report a stopped lecture without queue names.
	if item, ok := s.lectures[runKey{lectureID: key.lectureID}]; ok && !*item.Running && item.InQueue == "" && item.RunID == "" {
		return "stopped"
	}
	return "missing"
}

// Readiness reports recognition and result-subscription readiness for every expected run.
func (m *Manager) Readiness(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
	defer cancel()
	m.mu.Lock()
	runs, err := m.lectures.ListMonitoredRuns(ctx)
	status := m.snapshot.status(time.Now())
	report := processingReadiness{
		Ready:    err == nil && status == "current",
		Snapshot: status,
		Sessions: make([]sessionReadiness, 0, len(runs)),
	}
	if err != nil {
		report.Error = "session_lookup_unavailable"
	}
	for _, run := range runs {
		session := sessionReadiness{
			LectureID: run.LectureID, RunID: run.RunID,
			Recognizer: "unknown", Interrupted: run.Interrupted,
		}
		if status == "current" {
			session.Recognizer = m.snapshot.recognizerStatus(runKey{run.LectureID, run.RunID})
		}
		if current := m.running[run.LectureID]; current != nil {
			_, tracked := current.runs[run.RunID]
			ready, _ := current.status()
			session.Subscribed = tracked && ready
		}
		if session.Interrupted || !session.Subscribed || session.Recognizer != "running" {
			report.Ready = false
		}
		report.Sessions = append(report.Sessions, session)
	}
	m.mu.Unlock()

	code := http.StatusOK
	if !report.Ready {
		code = http.StatusServiceUnavailable
	}
	response.WriteJSON(w, code, report)
}
