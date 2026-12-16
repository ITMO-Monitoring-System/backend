package visits

import (
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/gorilla/mux"
	"github.com/jackc/pgx/v5/pgtype"

	"monitoring_backend/internal/http/middleware"
	"monitoring_backend/internal/http/response"
)

type LectureJournal struct {
	Snapshot
	TeacherAssessment
	LectureID   int64           `json:"lecture_id"`
	SubjectID   int64           `json:"subject_id"`
	SubjectName string          `json:"subject_name"`
	ScheduledAt time.Time       `json:"scheduled_at" format:"date-time"`
	Scope       string          `json:"scope" enums:"lecture,run"`
	Run         *JournalRun     `json:"run" extensions:"x-nullable"`
	RunCount    int             `json:"run_count"`
	Groups      []string        `json:"groups"`
	Items       []AttendanceRow `json:"items"`
}

type JournalRun struct {
	RunID            string     `json:"run_id" format:"uuid"`
	StartedAt        time.Time  `json:"started_at" format:"date-time"`
	DrainRequestedAt *time.Time `json:"drain_requested_at" format:"date-time" extensions:"x-nullable"`
	InterruptedAt    *time.Time `json:"interrupted_at" format:"date-time" extensions:"x-nullable"`
}

// GetLectureJournal godoc
// @Summary Журнал лекции преподавателя
// @Description Возвращает текущий состав назначенных групп и отметки по всем запускам лекции или одному запуску. Учитывает интервалы до 900 секунд включительно. Доступен владельцу даже до начала лекции.
// @Tags visits
// @Produce json
// @Param lecture_id path int true "ID лекции"
// @Param run_id query string false "UUID одного запуска этой лекции" Format(uuid)
// @Success 200 {object} visits.LectureJournal
// @Failure 400,401,403,404,500 {object} response.ErrorResponse
// @Security BearerAuth
// @Router /api/visits/teacher/lectures/{lecture_id}/journal [get]
func (h *VisitsHandler) GetLectureJournal(w http.ResponseWriter, r *http.Request) {
	teacher, ok := middleware.UserID(r.Context())
	if !ok || strings.TrimSpace(teacher) == "" {
		response.WriteError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	if role, _ := middleware.Role(r.Context()); role != "teacher" {
		response.WriteError(w, http.StatusForbidden, "teacher only")
		return
	}
	lectureID, err := parseIDPath(mux.Vars(r), "lecture_id")
	if err != nil || lectureID <= 0 {
		response.WriteError(w, http.StatusBadRequest, "invalid lecture_id")
		return
	}
	runID, ok := journalRunID(r.URL.RawQuery)
	if !ok {
		response.WriteError(w, http.StatusBadRequest, "invalid run_id")
		return
	}
	journal, err := h.visitsService.GetLectureJournal(r.Context(), teacher, lectureID, runID)
	if err != nil {
		response.WriteError(w, http.StatusInternalServerError, "could not load lecture journal")
		return
	}
	if journal == nil {
		response.WriteError(w, http.StatusNotFound, "not_found")
		return
	}
	response.WriteJSON(w, http.StatusOK, journal)
}

func journalRunID(rawQuery string) (string, bool) {
	if rawQuery == "" {
		return "", true
	}
	// URL.Query silently drops malformed parameters, which could widen the scope.
	q, err := url.ParseQuery(rawQuery)
	if err != nil || len(q) != 1 || len(q["run_id"]) != 1 {
		return "", false
	}
	raw := q.Get("run_id")
	var id pgtype.UUID
	if id.Scan(raw) != nil || !strings.EqualFold(id.String(), raw) {
		return "", false
	}
	return id.String(), true
}
