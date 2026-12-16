package lecture

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/gorilla/mux"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"monitoring_backend/internal/domain"
	"monitoring_backend/internal/http/response"
)

const drainVersion = 1

type drainLookup interface {
	StartDrainRun(context.Context, int64, string, string) (bool, error)
	FinishDrainRun(context.Context, int64, string, string, bool) error
	DrainRunStatus(context.Context, int64, string) (bool, bool, error)
	MarkDrainCleanup(context.Context, int64, string) error
	ActiveDrainRun(context.Context, int64) (string, error)
	CurrentDrain(context.Context, int64) (domain.DrainSnapshot, error)
	RequestDrain(context.Context, int64, string) error
	HasCommittedObservation(context.Context, int64, string, string) (bool, error)
	ObservationOutcome(context.Context, int64, string, string) (domain.ObservationOutcome, error)
}

type drainStatus struct {
	OutcomeVersion int    `json:"outcome_version,omitempty"`
	Version        int    `json:"drain_version"`
	Completed      bool   `json:"completed"`
	State          string `json:"state"`
	CleanupPending *bool  `json:"cleanup_pending,omitempty"`
}

func validRunID(run string) bool {
	var id pgtype.UUID
	return id.Scan(run) == nil && id.Valid && id.String() == run
}

// The caller holds m.mu.
func (m *Manager) startDrain(w http.ResponseWriter, r *http.Request, req StartLectureRequest) {
	if m.drains == nil {
		response.WriteError(w, http.StatusServiceUnavailable, "lecture_drain_unavailable")
		return
	}
	completed, err := m.drains.StartDrainRun(r.Context(), req.LectureID, req.RunID, req.Queue)
	if err != nil {
		writeDrainError(w, err)
		return
	}
	if !completed {
		current := m.running[req.LectureID]
		if current == nil {
			current = m.startConsumer(req.LectureID, req.Queue)
		}
		current.runs[req.RunID] = struct{}{}
	}
	state := "running"
	if completed {
		state = "completed"
	}
	response.WriteJSON(w, http.StatusOK, drainStatus{
		Version: drainVersion, State: state, Completed: completed, OutcomeVersion: 1,
	})
}

func (m *Manager) CompleteDrain(w http.ResponseWriter, r *http.Request) {
	m.finishDrain(w, r, false)
}

func (m *Manager) AbortDrain(w http.ResponseWriter, r *http.Request) {
	m.finishDrain(w, r, true)
}

func (m *Manager) finishDrain(w http.ResponseWriter, r *http.Request, abort bool) {
	var req StartLectureRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.LectureID <= 0 || !validRunID(req.RunID) {
		response.WriteError(w, http.StatusBadRequest, "invalid lecture drain request")
		return
	}
	if strings.TrimSpace(req.Queue) == "" && (!abort || req.Queue != "") {
		response.WriteError(w, http.StatusBadRequest, "invalid lecture drain request")
		return
	}
	if m.drains == nil {
		response.WriteError(w, http.StatusServiceUnavailable, "lecture_drain_unavailable")
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.drains.FinishDrainRun(r.Context(), req.LectureID, req.RunID, req.Queue, abort); err != nil {
		writeDrainError(w, err)
		return
	}
	m.releaseRun(req.LectureID, req.RunID)
	if abort {
		response.WriteJSON(w, http.StatusOK, drainStatus{Version: drainVersion, State: "interrupted"})
		return
	}
	writeDrainStatus(w, true, nil)
}

func (m *Manager) DrainStatus(w http.ResponseWriter, r *http.Request) {
	id, run := drainPathKeys(r)
	if id <= 0 || !validRunID(run) {
		response.WriteError(w, http.StatusBadRequest, "invalid lecture drain request")
		return
	}
	if m.drains == nil {
		response.WriteError(w, http.StatusServiceUnavailable, "lecture_drain_unavailable")
		return
	}
	completed, cleanupPending, err := m.drains.DrainRunStatus(r.Context(), id, run)
	if err != nil {
		writeDrainError(w, err)
		return
	}
	writeDrainStatus(w, completed, &cleanupPending)
}

func (m *Manager) AcknowledgeDrainCleanup(w http.ResponseWriter, r *http.Request) {
	var req StopLectureRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.LectureID <= 0 || !validRunID(req.RunID) {
		response.WriteError(w, http.StatusBadRequest, "invalid lecture drain request")
		return
	}
	if m.drains == nil {
		response.WriteError(w, http.StatusServiceUnavailable, "lecture_drain_unavailable")
		return
	}
	if err := m.drains.MarkDrainCleanup(r.Context(), req.LectureID, req.RunID); err != nil {
		writeDrainError(w, err)
		return
	}
	cleanupPending := false
	writeDrainStatus(w, true, &cleanupPending)
}

func (m *Manager) ActiveDrain(w http.ResponseWriter, r *http.Request) {
	id, _ := drainPathKeys(r)
	if id <= 0 {
		response.WriteError(w, http.StatusBadRequest, "invalid lecture id")
		return
	}
	if m.drains == nil {
		response.WriteError(w, http.StatusServiceUnavailable, "lecture_drain_unavailable")
		return
	}
	run, err := m.drains.ActiveDrainRun(r.Context(), id)
	if err != nil {
		writeDrainError(w, err)
		return
	}
	result := struct {
		Version int     `json:"drain_version"`
		RunID   *string `json:"run_id"`
	}{Version: drainVersion}
	if run != "" {
		result.RunID = &run
	}
	response.WriteJSON(w, http.StatusOK, result)
}

func (m *Manager) ObservationCommitted(w http.ResponseWriter, r *http.Request) {
	id, run := drainPathKeys(r)
	request := mux.Vars(r)["request_id"]
	if id <= 0 || !validRunID(run) || strings.TrimSpace(request) == "" || strings.ContainsRune(request, 0) {
		response.WriteError(w, http.StatusBadRequest, "invalid observation key")
		return
	}
	if m.drains == nil {
		response.WriteError(w, http.StatusServiceUnavailable, "lecture_drain_unavailable")
		return
	}
	committed, err := m.drains.HasCommittedObservation(r.Context(), id, run, request)
	if err != nil {
		writeDrainError(w, err)
		return
	}
	if !committed {
		response.WriteError(w, http.StatusNotFound, "observation_not_committed")
		return
	}
	w.WriteHeader(http.StatusOK)
}

func drainPathKeys(r *http.Request) (int64, string) {
	vars := mux.Vars(r)
	id, err := strconv.ParseInt(vars["lecture_id"], 10, 64)
	if err != nil {
		return 0, ""
	}
	return id, vars["run_id"]
}

func writeDrainStatus(w http.ResponseWriter, completed bool, cleanupPending *bool) {
	state := "running"
	if completed {
		state = "completed"
	}
	response.WriteJSON(w, http.StatusOK, drainStatus{
		Version: drainVersion, Completed: completed, State: state, CleanupPending: cleanupPending,
	})
}

func writeDrainError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		response.WriteError(w, http.StatusNotFound, "lecture_drain_unknown")
	case errors.Is(err, domain.ErrLectureDrainAborted):
		response.WriteJSON(w, http.StatusConflict, drainStatus{Version: drainVersion, State: "interrupted"})
	case errors.Is(err, domain.ErrLectureDrainQueue):
		response.WriteError(w, http.StatusConflict, "lecture_drain_queue_mismatch")
	case errors.Is(err, domain.ErrLectureDrainAmbiguous):
		response.WriteError(w, http.StatusConflict, "lecture_drain_ambiguous")
	case errors.Is(err, domain.ErrLectureRunFinished):
		response.WriteError(w, http.StatusConflict, "lecture_run_finished")
	case errors.Is(err, domain.ErrLectureDrainPending):
		response.WriteError(w, http.StatusConflict, "lecture_drain_pending")
	default:
		response.WriteError(w, http.StatusServiceUnavailable, "lecture_drain_unavailable")
	}
}

func (m *Manager) CurrentDrain(w http.ResponseWriter, r *http.Request) {
	id, _ := drainPathKeys(r)
	if id <= 0 {
		response.WriteError(w, http.StatusBadRequest, "invalid lecture id")
		return
	}
	if m.drains == nil {
		response.WriteError(w, http.StatusServiceUnavailable, "lecture_drain_unavailable")
		return
	}
	state, err := m.drains.CurrentDrain(r.Context(), id)
	if err != nil {
		writeDrainError(w, err)
		return
	}
	response.WriteJSON(w, http.StatusOK, state)
}

func (m *Manager) RequestDrain(w http.ResponseWriter, r *http.Request) {
	id, run := drainPathKeys(r)
	if id <= 0 || !validRunID(run) {
		response.WriteError(w, http.StatusBadRequest, "invalid lecture drain request")
		return
	}
	if m.drains == nil {
		response.WriteError(w, http.StatusServiceUnavailable, "lecture_drain_unavailable")
		return
	}
	if err := m.drains.RequestDrain(r.Context(), id, run); err != nil {
		writeDrainError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// ObservationOutcome is deliberately separate from the legacy success probe.
func (m *Manager) ObservationOutcome(w http.ResponseWriter, r *http.Request) {
	id, run := drainPathKeys(r)
	request := mux.Vars(r)["request_id"]
	if id <= 0 || !validRunID(run) || strings.TrimSpace(request) == "" || strings.ContainsRune(request, 0) {
		response.WriteError(w, http.StatusBadRequest, "invalid observation key")
		return
	}
	if m.drains == nil {
		response.WriteError(w, http.StatusServiceUnavailable, "lecture_drain_unavailable")
		return
	}
	outcome, err := m.drains.ObservationOutcome(r.Context(), id, run, request)
	if err != nil {
		writeDrainError(w, err)
		return
	}
	response.WriteJSON(w, http.StatusOK, struct {
		Version   int    `json:"outcome_version"`
		LectureID int64  `json:"lecture_id"`
		RunID     string `json:"run_id"`
		RequestID string `json:"request_id"`
		domain.ObservationOutcome
	}{1, id, run, request, outcome})
}
