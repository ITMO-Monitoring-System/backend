package visits

import (
	"context"
	"monitoring_backend/internal/domain"
	httputil "monitoring_backend/internal/http/handlers"
	"monitoring_backend/internal/http/middleware"
	"monitoring_backend/internal/http/response"
	"monitoring_backend/internal/ws"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gorilla/mux"
	"github.com/jackc/pgx/v5/pgtype"
)

type GetLecturesFilter struct {
	DateFrom       *time.Time
	DateTo         *time.Time
	Order          string // "asc"|"desc"
	Page           int
	PageSize       int
	FromDay, ToDay bool
	GapSeconds     int // Ignored for student history. Kept for older Go callers.
}

type visitsService interface {
	GetLectureJournal(ctx context.Context, teacherISU string, lectureID int64, runID string) (*LectureJournal, error)
	GetRunObservations(ctx context.Context, teacherISU string, lectureID int64, runID string) (*RunObservations, error)
	GetTeacherReport(ctx context.Context, teacherISU string, subjectID int64, filter TeacherReportFilter) (TeacherReport, error)
	GetVisitedSubjectsByISU(ctx context.Context, isu string) ([]domain.Subject, error)
	GetStudentLecturesBySubject(context.Context, string, int64, GetLecturesFilter) (GetStudentLecturesBySubjectResponse, error)
	GetTeacherLecturesBySubject(context.Context, string, int64, GetLecturesFilter) (GetTeacherLecturesResponse, error)
	GetLectureGroups(context.Context, string, int64) (GetLectureGroupsResponse, error)
	GetLectureGroupStudents(context.Context, string, int64, string, int, int) (GetLectureGroupStudentsResponse, error)
	GetTeacherSubjects(ctx context.Context, teacherISU string) ([]SubjectDTO, error)
}

type VisitsHandler struct {
	visitsService visitsService
}

func NewVisitsHandler(visitsService visitsService) *VisitsHandler {
	return &VisitsHandler{visitsService: visitsService}
}

type RunObservations struct {
	LectureID     int64                          `json:"lecture_id"`
	RunID         string                         `json:"run_id"`
	State         string                         `json:"state"`
	Items         []ws.UserVisitsLectureResponse `json:"observations"`
	RejectedCount int                            `json:"rejected_count"`
}

// GetRunObservations godoc
// @Summary Наблюдения одного запуска лекции преподавателя
// @Description Ключ события состоит из lecture_id, run_id и request_id. Повторные доставки сохраняют этот ключ.
// @Tags visits
// @Produce json
// @Param lecture_id path int true "ID лекции"
// @Param run_id path string true "UUID запуска"
// @Success 200 {object} visits.RunObservations
// @Failure 400,401,403,404,500 {object} response.ErrorResponse
// @Security BearerAuth
// @Router /api/visits/teacher/lectures/{lecture_id}/runs/{run_id}/observations [get]
func (h *VisitsHandler) GetRunObservations(w http.ResponseWriter, r *http.Request) {
	teacher, ok := middleware.UserID(r.Context())
	if !ok || teacher == "" {
		response.WriteError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	vars := mux.Vars(r)
	lectureID, err := parseIDPath(vars, "lecture_id")
	if err != nil {
		response.WriteError(w, http.StatusBadRequest, "invalid lecture_id")
		return
	}
	var runID pgtype.UUID
	if runID.Scan(vars["run_id"]) != nil || !runID.Valid {
		response.WriteError(w, http.StatusBadRequest, "invalid run_id")
		return
	}
	result, err := h.visitsService.GetRunObservations(r.Context(), teacher, lectureID, runID.String())
	if err != nil {
		response.WriteError(w, http.StatusInternalServerError, "could not load lecture run")
		return
	}
	if result == nil {
		response.WriteError(w, http.StatusNotFound, "lecture run not found")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	response.WriteJSON(w, http.StatusOK, result)
}

// GetVisitedSubjects godoc
// @Summary      Получить предметы, по которым студент посещал лекции
// @Description  Возвращает уникальный список предметов (subjects), по которым есть записи в visits.lectures_visiting для указанного isu.
// @Tags         visits
// @Accept       json
// @Produce      json
// @Param Authorization header string true "Bearer <JWT>"
// @Success      200 {object} visits.GetVisitedSubjectsResponse
// @Failure      400 {object} response.ErrorResponse "isu is required"
// @Failure      500 {object} response.ErrorResponse "internal error"
// @Security     BearerAuth
// @Router       /api/visits/lectures/subjects [get]
func (h *VisitsHandler) GetVisitedSubjects(w http.ResponseWriter, r *http.Request) {
	isu, ok := middleware.UserID(r.Context())
	if isu == "" || !ok {
		response.WriteError(w, http.StatusBadRequest, "isu is required")
		return
	}

	subjects, err := h.visitsService.GetVisitedSubjectsByISU(r.Context(), isu)
	if err != nil {
		response.WriteError(w, http.StatusInternalServerError, err.Error())
		return
	}

	out := make([]SubjectDTO, 0, len(subjects))
	for _, s := range subjects {
		out = append(out, SubjectDTO{
			ID:   s.ID,
			Name: s.Name,
		})
	}

	resp := GetVisitedSubjectsResponse{
		ISU:      isu,
		Subjects: out,
	}

	response.WriteJSON(w, http.StatusOK, resp)
}

// GetStudentLecturesBySubject godoc
// @Summary      Лекции студента по предмету
// @Description  Возвращает лекции по предмету (сортировка по дате) и время присутствия студента на каждой лекции (секунды). ISU берётся из JWT. Разрыв всегда 900 с. Старый параметр gap_seconds игнорируется.
// @Tags         visits
// @Accept       json
// @Produce      json
// @Param        subject_id path int true "ID предмета"
// @Param        date_from  query string false "Начало периода (RFC3339 или YYYY-MM-DD)"
// @Param        date_to    query string false "Конец периода (RFC3339 исключительно или YYYY-MM-DD включительно в зоне занятия)"
// @Param        order      query string false "Сортировка по дате: asc или desc (по умолчанию desc)"
// @Param        page       query int false "Страница (по умолчанию 1)"
// @Param        page_size  query int false "Размер страницы (по умолчанию 20)"
// @Success      200 {object} visits.GetStudentLecturesBySubjectResponse
// @Failure      400,401,403,500 {object} response.ErrorResponse
// @Security     BearerAuth
// @Router       /api/visits/lectures/{subject_id} [get]
func (h *VisitsHandler) GetStudentLecturesBySubject(w http.ResponseWriter, r *http.Request) {
	isu, ok := middleware.UserID(r.Context())
	if !ok || strings.TrimSpace(isu) == "" {
		response.WriteError(w, http.StatusUnauthorized, "unauthorized")
		return
	}

	role, ok := middleware.Role(r.Context())
	if !ok || role != "student" {
		response.WriteError(w, http.StatusForbidden, "Access denied")
		return
	}

	vars := mux.Vars(r)
	subjectStr := strings.TrimSpace(vars["subject_id"])
	subjectID, err := strconv.ParseInt(subjectStr, 10, 64)
	if err != nil || subjectID <= 0 {
		response.WriteError(w, http.StatusBadRequest, "invalid subject_id")
		return
	}

	filter, err := parseLecturesFilter(r)
	if err != nil {
		response.WriteError(w, http.StatusBadRequest, err.Error())
		return
	}

	result, err := h.visitsService.GetStudentLecturesBySubject(r.Context(), isu, subjectID, filter)
	if err != nil {
		httputil.WriteServiceError(w, err)
		return
	}
	response.WriteJSON(w, http.StatusOK, result)
}

func parseLecturesFilter(r *http.Request) (GetLecturesFilter, error) {
	q := r.URL.Query()

	order := strings.ToLower(strings.TrimSpace(q.Get("order")))
	if order == "" {
		order = "desc"
	}
	if order != "asc" && order != "desc" {
		return GetLecturesFilter{}, httpError("order must be asc or desc")
	}

	page := intFromQuery(q.Get("page"), 1)
	if page < 1 {
		page = 1
	}
	pageSize := intFromQuery(q.Get("page_size"), 20)
	if pageSize < 1 {
		pageSize = 20
	}
	if pageSize > 200 {
		pageSize = 200
	}

	f := GetLecturesFilter{Order: order, Page: page, PageSize: pageSize, GapSeconds: DefaultGapSeconds}
	if raw := q.Get("date_from"); raw != "" {
		d, day, err := domain.ParseLectureDate(raw)
		if err != nil {
			return f, httpError("invalid date_from")
		}
		f.DateFrom, f.FromDay = &d, day
	}
	if raw := q.Get("date_to"); raw != "" {
		d, day, err := domain.ParseLectureDate(raw)
		if err != nil {
			return f, httpError("invalid date_to")
		}
		f.DateTo, f.ToDay = &d, day
	}
	if f.DateFrom != nil && f.DateTo != nil && f.FromDay == f.ToDay && (f.DateTo.Before(*f.DateFrom) || (!f.FromDay && f.DateTo.Equal(*f.DateFrom))) {
		return f, httpError("invalid date range")
	}
	return f, nil
}

func intFromQuery(v string, def int) int {
	v = strings.TrimSpace(v)
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return def
	}
	return n
}

// GetTeacherLecturesBySubject godoc
// @Summary      Лекции преподавателя по предмету
// @Description  Возвращает лекции по предмету для текущего преподавателя (ISU из JWT). Период опционально. Сортировка asc/desc. Есть пагинация.
// @Tags         visits
// @Accept       json
// @Produce      json
// @Param        subject_id path int true "ID предмета"
// @Param        date_from  query string false "Начало периода (RFC3339 или YYYY-MM-DD)"
// @Param        date_to    query string false "Конец периода (RFC3339 исключительно или YYYY-MM-DD включительно в зоне занятия)"
// @Param        order      query string false "Сортировка по дате: asc или desc (по умолчанию desc)"
// @Param        page       query int false "Страница (по умолчанию 1)"
// @Param        page_size  query int false "Размер страницы (по умолчанию 20)"
// @Success      200 {object} visits.GetTeacherLecturesResponse
// @Failure      400,401,403,500 {object} response.ErrorResponse
// @Security     BearerAuth
// @Router       /api/visits/teacher/{subject_id}/lectures [get]
func (h *VisitsHandler) GetTeacherLecturesBySubject(w http.ResponseWriter, r *http.Request) {
	teacherISU, ok := middleware.UserID(r.Context())
	if !ok || strings.TrimSpace(teacherISU) == "" {
		response.WriteError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	if role, _ := middleware.Role(r.Context()); role != "teacher" {
		response.WriteError(w, http.StatusForbidden, "teacher only")
		return
	}

	subjectID, err := parseIDPath(mux.Vars(r), "subject_id")
	if err != nil {
		response.WriteError(w, http.StatusBadRequest, "invalid subject_id")
		return
	}

	filter, err := parseLecturesFilter(r)
	if err != nil {
		response.WriteError(w, http.StatusBadRequest, err.Error())
		return
	}

	result, err := h.visitsService.GetTeacherLecturesBySubject(r.Context(), teacherISU, subjectID, filter)
	if err != nil {
		httputil.WriteServiceError(w, err)
		return
	}
	response.WriteJSON(w, http.StatusOK, result)
}

// GetLectureGroups godoc
// @Summary      Группы на лекции
// @Description  Возвращает список групп, привязанных к лекции (без пагинации). Доступ только преподавателю (ISU из JWT) для его лекции.
// @Tags         visits
// @Accept       json
// @Produce      json
// @Param        lecture_id path int true "ID лекции"
// @Success      200 {object} visits.GetLectureGroupsResponse
// @Failure      400,401,403,404,500 {object} response.ErrorResponse
// @Security     BearerAuth
// @Router       /api/visits/teacher/{lecture_id}/groups [get]
func (h *VisitsHandler) GetLectureGroups(w http.ResponseWriter, r *http.Request) {
	teacherISU, ok := middleware.UserID(r.Context())
	if !ok || strings.TrimSpace(teacherISU) == "" {
		response.WriteError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	if role, _ := middleware.Role(r.Context()); role != "teacher" {
		response.WriteError(w, http.StatusForbidden, "teacher only")
		return
	}

	lectureID, err := parseIDPath(mux.Vars(r), "lecture_id")
	if err != nil {
		response.WriteError(w, http.StatusBadRequest, "invalid lecture_id")
		return
	}

	result, err := h.visitsService.GetLectureGroups(r.Context(), teacherISU, lectureID)
	if err != nil {
		httputil.WriteServiceError(w, err)
		return
	}
	response.WriteJSON(w, http.StatusOK, result)
}

// GetLectureGroupStudents godoc
// @Summary      Студенты группы на лекции и время присутствия
// @Description  Возвращает студентов выбранной группы на выбранной лекции и сколько секунд каждый присутствовал. Разрыв всегда 900 с. Старый параметр gap_seconds игнорируется.
// @Tags         visits
// @Accept       json
// @Produce      json
// @Param        lecture_id path int true "ID лекции"
// @Param        group_code path string true "Код группы"
// @Param        page       query int false "Страница (по умолчанию 1)"
// @Param        page_size  query int false "Размер страницы (по умолчанию 50)"
// @Success      200 {object} visits.GetLectureGroupStudentsResponse
// @Failure      400,401,403,404,500 {object} response.ErrorResponse
// @Security     BearerAuth
// @Router       /api/visits/teacher/{lecture_id}/{group_code}/students [get]
func (h *VisitsHandler) GetLectureGroupStudents(w http.ResponseWriter, r *http.Request) {
	teacherISU, ok := middleware.UserID(r.Context())
	if !ok || strings.TrimSpace(teacherISU) == "" {
		response.WriteError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	if role, _ := middleware.Role(r.Context()); role != "teacher" {
		response.WriteError(w, http.StatusForbidden, "teacher only")
		return
	}

	vars := mux.Vars(r)
	lectureID, err := parseIDPath(vars, "lecture_id")
	if err != nil {
		response.WriteError(w, http.StatusBadRequest, "invalid lecture_id")
		return
	}

	groupCode := strings.TrimSpace(vars["group_code"])
	if groupCode == "" {
		response.WriteError(w, http.StatusBadRequest, "invalid group_code")
		return
	}

	page := intFromQuery(r.URL.Query().Get("page"), 1)
	if page < 1 {
		page = 1
	}
	pageSize := intFromQuery(r.URL.Query().Get("page_size"), 50)
	if pageSize < 1 {
		pageSize = 50
	}
	if pageSize > 200 {
		pageSize = 200
	}
	result, err := h.visitsService.GetLectureGroupStudents(r.Context(), teacherISU, lectureID, groupCode, page, pageSize)
	if err != nil {
		httputil.WriteServiceError(w, err)
		return
	}
	response.WriteJSON(w, http.StatusOK, result)
}

// GetTeacherSubjects godoc
// @Summary      Предметы преподавателя
// @Description  Возвращает список предметов, по которым у текущего преподавателя есть лекции. ISU берётся из JWT.
// @Tags         visits
// @Accept       json
// @Produce      json
// @Success      200 {object} visits.GetTeacherSubjectsResponse
// @Failure      401 {object} response.ErrorResponse "Unauthorized"
// @Failure      500 {object} response.ErrorResponse "Internal error"
// @Security     BearerAuth
// @Router       /api/visits/teacher/subjects [get]
func (h *VisitsHandler) GetTeacherSubjects(w http.ResponseWriter, r *http.Request) {
	teacherISU, ok := middleware.UserID(r.Context())
	if !ok || strings.TrimSpace(teacherISU) == "" {
		response.WriteError(w, http.StatusUnauthorized, "unauthorized")
		return
	}

	subjects, err := h.visitsService.GetTeacherSubjects(r.Context(), teacherISU)
	if err != nil {
		response.WriteError(w, http.StatusInternalServerError, err.Error())
		return
	}

	resp := GetTeacherSubjectsResponse{
		TeacherISU: teacherISU,
		Subjects:   subjects,
	}

	response.WriteJSON(w, http.StatusOK, resp)
}

func parseIDPath(vars map[string]string, key string) (int64, error) {
	s := strings.TrimSpace(vars[key])
	id, err := strconv.ParseInt(s, 10, 64)
	if err != nil || id <= 0 {
		return 0, httpError("invalid " + key)
	}
	return id, nil
}

type httpError string

func (e httpError) Error() string { return string(e) }
