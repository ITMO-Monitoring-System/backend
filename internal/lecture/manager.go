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
	"time"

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
	queue  string
	runs   map[string]struct{}
	cancel context.CancelFunc
	done   <-chan struct{}

	statusMu   sync.Mutex
	subscribed bool
	reported   bool // Distinguish the first connection attempt from a disconnect.
	changed    chan struct{}
}

func (c *resultConsumer) status() (bool, <-chan struct{}) {
	c.statusMu.Lock()
	defer c.statusMu.Unlock()
	return c.subscribed, c.changed
}

func (c *resultConsumer) disconnected() bool {
	c.statusMu.Lock()
	defer c.statusMu.Unlock()
	return c.reported && !c.subscribed
}

func (c *resultConsumer) setStatus(ready bool) {
	c.statusMu.Lock()
	defer c.statusMu.Unlock()
	c.reported = true
	c.subscribed = ready
	close(c.changed)
	c.changed = make(chan struct{})
}

// The recognizer allows two seconds for registration. Leave the worker alive
// for reconnect and a retry of the same run if the first attempt fails.
func (c *resultConsumer) awaitSubscription(ctx context.Context) {
	ready, changed := c.status()
	if ready {
		return
	}
	select {
	case <-changed:
	case <-c.done:
	case <-ctx.Done():
	case <-time.After(1500 * time.Millisecond):
	}
}

func (c *resultConsumer) stop() {
	c.cancel()
	// No declaration may still be in flight when cleanup is acknowledged.
	<-c.done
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
// @Failure 503 {object} response.ErrorResponse "Results subscription unavailable"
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
		if m.drains == nil {
			m.mu.Unlock()
			response.WriteError(w, http.StatusServiceUnavailable, "lecture_drain_unavailable")
			return
		}
		completed, err := m.drains.StartDrainRun(r.Context(), req.LectureID, req.RunID, req.Queue)
		if err != nil {
			m.mu.Unlock()
			writeDrainError(w, err)
			return
		}
		if completed {
			m.mu.Unlock()
			writeDrainRegistration(w, true)
			return
		}
	} else if err := m.lectures.SetRunFinished(r.Context(), req.LectureID, req.RunID, false); err != nil {
		m.mu.Unlock()
		if errors.Is(err, domain.ErrLectureRunFinished) {
			response.WriteJSON(w, http.StatusOK, "Run already finished")
			return
		}
		response.WriteError(w, http.StatusServiceUnavailable, "could not save lecture start")
		return
	}
	if !ok {
		current = m.startConsumer(req.LectureID, req.Queue)
	} else if current.disconnected() {
		// Background reconnects are passive after a successful declaration.
		// A new, DB-confirmed registration authorizes a fresh declaration:
		// a restarted v1 publisher waits for our response before it starts.
		runs := current.runs
		current.stop()
		current = m.startConsumer(req.LectureID, req.Queue)
		current.runs = runs
	}
	current.runs[req.RunID] = struct{}{}
	m.mu.Unlock()

	// Do not block unrelated lectures or a concurrent stop on broker I/O.
	current.awaitSubscription(r.Context())
	m.mu.Lock()
	_, tracked := current.runs[req.RunID]
	ready, _ := current.status()
	active := tracked && m.running[req.LectureID] == current && ready
	m.mu.Unlock()
	if !active || r.Context().Err() != nil {
		response.WriteError(w, http.StatusServiceUnavailable, "lecture_subscription_unavailable")
		return
	}
	if req.DrainVersion == drainVersion {
		writeDrainRegistration(w, false)
	} else if ok {
		response.WriteJSON(w, http.StatusOK, "Consumer already running")
	} else {
		response.WriteJSON(w, http.StatusOK, "Consumer started")
	}
}

// The caller holds m.mu. Each subscription owns its readiness flag, so a late
// disconnect from a canceled worker cannot clear its replacement's readiness.
func (m *Manager) startConsumer(lectureID int64, queue string) *resultConsumer {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	current := &resultConsumer{
		queue: queue, runs: make(map[string]struct{}), cancel: cancel,
		done: done, changed: make(chan struct{}),
	}
	m.running[lectureID] = current
	go func() {
		defer close(done)
		m.consume(ctx, queue, lectureID, func(ready bool) {
			if ready && ctx.Err() != nil {
				return
			}
			current.setStatus(ready)
			if ready {
				slog.Info("lecture_consumer_started", "service", "backend", "event", "lecture_consumer_started", "lecture_id", lectureID, "queue", queue)
			}
		})
	}()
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
		current.stop()
		delete(m.running, lectureID)
		slog.Info("lecture_consumer_stopped", "service", "backend", "event", "lecture_consumer_stopped", "lecture_id", lectureID)
	}
}
