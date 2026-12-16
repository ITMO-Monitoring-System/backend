package lecture

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"monitoring_backend/internal/domain"
	"monitoring_backend/internal/http/middleware"
	"monitoring_backend/internal/http/response"
	"monitoring_backend/internal/rabbit"
	"monitoring_backend/internal/ws"

	"github.com/gorilla/mux"
	"github.com/jackc/pgx/v5"
)

type lectureLookup interface {
	InterruptRun(context.Context, int64, string) error
	ListMonitoredRuns(context.Context) ([]domain.LectureRun, error)
	SetRunFinished(context.Context, int64, string, bool) error
	GetByID(context.Context, int64) (domain.Lecture, error)
}

type resultConsumer struct {
	queue      string
	runs       map[string]struct{}
	cancel     context.CancelFunc
	subscribed atomic.Bool
}

type Manager struct {
	mu sync.Mutex

	running  map[int64]*resultConsumer
	snapshot recognitionSnapshot
	amqpURL  string
	lectures lectureLookup
	drains   drainLookup
	consume  func(context.Context, string, int64, func(bool))
}

func NewManager(hub *ws.Hub, amqpURL string, lectures lectureLookup) *Manager {
	drains, _ := lectures.(drainLookup)
	return &Manager{
		running:  make(map[int64]*resultConsumer),
		amqpURL:  amqpURL,
		lectures: lectures,
		drains:   drains,
		consume: func(ctx context.Context, queue string, id int64, onReady func(bool)) {
			rabbit.StartConsumerWithStatus(ctx, amqpURL, queue, id, hub, onReady)
		},
	}
}

// CheckLecture reports whether a lecture exists for internal services.
func (m *Manager) CheckLecture(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(mux.Vars(r)["id"], 10, 64)
	if err != nil {
		response.WriteError(w, http.StatusBadRequest, "invalid_lecture_id")
		return
	}
	if m.validateLecture(w, r, id, false) {
		w.WriteHeader(http.StatusNoContent)
	}
}

func (m *Manager) validateLecture(w http.ResponseWriter, r *http.Request, id int64, requireOwner bool) bool {
	if id <= 0 {
		response.WriteError(w, http.StatusBadRequest, "invalid_lecture_id")
		return false
	}
	lecture, err := m.lectures.GetByID(r.Context(), id)
	if errors.Is(err, pgx.ErrNoRows) {
		response.WriteError(w, http.StatusNotFound, "lecture_not_found")
		return false
	}
	if err != nil {
		slog.Error("lecture lookup failed", "lecture_id", id, "error", err)
		response.WriteError(w, http.StatusServiceUnavailable, "lecture_validation_unavailable")
		return false
	}
	if requireOwner {
		teacherID, _ := middleware.UserID(r.Context())
		if teacherID == "" || lecture.TeacherID != teacherID {
			response.WriteError(w, http.StatusForbidden, "lecture owner only")
			return false
		}
	}
	return true
}

// StartLecture handles the internal callback from face recognition.
func (m *Manager) StartLecture(w http.ResponseWriter, r *http.Request) {
	m.startLecture(w, r, false)
}

// StartOwnedLecture godoc
// @Summary Start lecture processing
// @Description Запускает обработку очереди RabbitMQ для собственной лекции преподавателя.
// @Tags lecture
// @Accept json
// @Produce json
// @Param request body StartLectureRequest true "Lecture and RabbitMQ queue"
// @Success 200 {string} string "Consumer started or already running"
// @Failure 400 {object} response.ErrorResponse "Invalid request"
// @Failure 401 {string} string "Authorization required"
// @Failure 403 {object} response.ErrorResponse "Lecture owner only"
// @Failure 404 {object} response.ErrorResponse "Lecture not found"
// @Security BearerAuth
// @Router /api/lecture/start [post]
func (m *Manager) StartOwnedLecture(w http.ResponseWriter, r *http.Request) {
	m.startLecture(w, r, true)
}

func (m *Manager) startLecture(w http.ResponseWriter, r *http.Request, requireOwner bool) {
	var req StartLectureRequest

	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		response.WriteError(w, http.StatusBadRequest, "Invalid request body")
		return
	}
	if req.Queue == "" {
		response.WriteError(w, http.StatusBadRequest, "Invalid queue name")
		return
	}
	if req.DrainVersion != 0 && (requireOwner || req.DrainVersion != drainVersion || !validRunID(req.RunID)) {
		response.WriteError(w, http.StatusBadRequest, "invalid lecture drain registration")
		return
	}
	if !m.validateLecture(w, r, req.LectureID, requireOwner) {
		return
	}
	if strings.TrimSpace(m.amqpURL) == "" {
		response.WriteError(w, http.StatusInternalServerError, "RabbitMQ amqp_url is not configured")
		return
	}

	m.mu.Lock()
	current, ok := m.running[req.LectureID]
	if ok && current.queue != req.Queue {
		m.mu.Unlock()
		response.WriteError(w, http.StatusConflict, "Lecture already consumes a different queue")
		return
	}
	if req.DrainVersion == drainVersion {
		defer m.mu.Unlock()
		m.startDrain(w, r, req)
		return
	}
	if err := m.lectures.SetRunFinished(r.Context(), req.LectureID, req.RunID, false); err != nil {
		m.mu.Unlock()
		if errors.Is(err, domain.ErrLectureRunFinished) {
			response.WriteJSON(w, http.StatusOK, "Run already finished")
			return
		}
		response.WriteError(w, http.StatusServiceUnavailable, "could not save lecture start")
		return
	}
	if ok {
		current.runs[req.RunID] = struct{}{}
		m.mu.Unlock()
		response.WriteJSON(w, http.StatusOK, "Consumer already running")
		return
	}
	current = m.startConsumer(req.LectureID, req.Queue)
	current.runs[req.RunID] = struct{}{}
	m.mu.Unlock()

	response.WriteJSON(w, http.StatusOK, "Consumer started")
}

// The caller holds m.mu. Each subscription owns its readiness flag, so a late
// disconnect from a canceled worker cannot clear its replacement's readiness.
func (m *Manager) startConsumer(lectureID int64, queue string) *resultConsumer {
	ctx, cancel := context.WithCancel(context.Background())
	current := &resultConsumer{queue: queue, runs: make(map[string]struct{}), cancel: cancel}
	m.running[lectureID] = current
	slog.Info("lecture_consumer_started", "service", "backend", "event", "lecture_consumer_started", "lecture_id", lectureID, "queue", queue)
	go m.consume(ctx, queue, lectureID, current.subscribed.Store)
	return current
}

// StopLecture handles the internal callback from face recognition.
func (m *Manager) StopLecture(w http.ResponseWriter, r *http.Request) {
	m.stopLecture(w, r, false)
}

// StopOwnedLecture godoc
// @Summary Stop lecture processing
// @Description Stops RabbitMQ processing for the authenticated teacher's own lecture.
// @Tags lecture
// @Accept json
// @Produce json
// @Param request body StopLectureRequest true "Lecture identifier"
// @Success 200 {string} string "ok"
// @Failure 400 {object} response.ErrorResponse "Invalid request"
// @Failure 401 {string} string "Authorization required"
// @Failure 403 {object} response.ErrorResponse "Lecture owner only"
// @Failure 404 {object} response.ErrorResponse "Lecture not found"
// @Security BearerAuth
// @Router /api/lecture/stop [post]
func (m *Manager) StopOwnedLecture(w http.ResponseWriter, r *http.Request) {
	m.stopLecture(w, r, true)
}

func (m *Manager) stopLecture(w http.ResponseWriter, r *http.Request, requireOwner bool) {
	var req StopLectureRequest

	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		response.WriteError(w, http.StatusBadRequest, "Invalid request payload")
		return
	}
	if requireOwner && !m.validateLecture(w, r, req.LectureID, true) {
		return
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	if err := m.lectures.SetRunFinished(r.Context(), req.LectureID, req.RunID, true); err != nil {
		if errors.Is(err, domain.ErrLectureDrainPending) {
			response.WriteError(w, http.StatusConflict, "lecture_drain_pending")
		} else if errors.Is(err, pgx.ErrNoRows) {
			response.WriteError(w, http.StatusNotFound, "Lecture run not found")
		} else {
			response.WriteError(w, http.StatusServiceUnavailable, "could not save lecture stop")
		}
		return
	}
	m.releaseRun(req.LectureID, req.RunID)
	response.WriteJSON(w, http.StatusOK, "ok")
}

// releaseRun only cancels the shared consumer after its final run has closed.
// The caller holds m.mu.
func (m *Manager) releaseRun(lectureID int64, runID string) {
	current, ok := m.running[lectureID]
	if !ok {
		return
	}
	delete(current.runs, runID)
	if len(current.runs) == 0 {
		current.cancel()
		delete(m.running, lectureID)
		slog.Info("lecture_consumer_stopped", "service", "backend", "event", "lecture_consumer_stopped", "lecture_id", lectureID)
	}
}
