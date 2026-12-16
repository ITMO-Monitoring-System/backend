package visits

import (
	"fmt"
	"monitoring_backend/internal/domain"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/gorilla/mux"
	httputil "monitoring_backend/internal/http/handlers"
	"monitoring_backend/internal/http/middleware"
	"monitoring_backend/internal/http/response"
)

type TeacherReportFilter struct {
	DateFrom       time.Time
	DateTo         time.Time
	FromDay, ToDay bool
	GapSeconds     int
}

type ReportLecture struct {
	LectureID int64     `json:"lecture_id"`
	Date      time.Time `json:"date"`
	TeacherAssessment
	Groups []string `json:"groups"`
}

type AttendanceRow struct {
	LectureID  int64   `json:"lecture_id"`
	GroupCode  string  `json:"group_code"`
	ISU        string  `json:"isu"`
	FirstName  string  `json:"first_name"`
	LastName   string  `json:"last_name"`
	Patronymic *string `json:"patronymic" extensions:"x-nullable"`
	Measurements
}

type TeacherReport struct {
	Snapshot
	CustomGap bool            `json:"custom_gap"`
	Lectures  []ReportLecture `json:"lectures"`
	Items     []AttendanceRow `json:"items"`
}

// GetTeacherReport godoc
// @Summary Полный отчёт по посещаемости лекций преподавателя
// @Description Свои лекции и текущий состав групп. В итог входят только final. Свыше 50 000 строк возвращается 400.
// @Tags visits
// @Produce json
// @Param subject_id path int true "Предмет"
// @Param date_from query string false "Начало периода, RFC3339 или YYYY-MM-DD; по умолчанию 90 дней до конца периода"
// @Param date_to query string false "Конец периода: дата включительно, RFC3339 исключительно; по умолчанию сейчас"
// @Param gap_seconds query int false "Допустимый разрыв между отметками: 5–900 секунд, по умолчанию 900"
// @Success 200 {object} visits.TeacherReport
// @Failure 400,401,403,500 {object} response.ErrorResponse
// @Security BearerAuth
// @Router /api/visits/teacher/{subject_id}/report [get]
func (h *VisitsHandler) GetTeacherReport(w http.ResponseWriter, r *http.Request) {
	isu, ok := middleware.UserID(r.Context())
	if !ok || strings.TrimSpace(isu) == "" {
		response.WriteError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	if role, _ := middleware.Role(r.Context()); role != "teacher" {
		response.WriteError(w, http.StatusForbidden, "teacher only")
		return
	}
	subjectID, err := parseIDPath(mux.Vars(r), "subject_id")
	if err != nil || subjectID <= 0 {
		response.WriteError(w, http.StatusBadRequest, "invalid subject_id")
		return
	}
	filter, err := parseTeacherReportFilter(r)
	if err != nil {
		response.WriteError(w, http.StatusBadRequest, err.Error())
		return
	}
	report, err := h.visitsService.GetTeacherReport(r.Context(), isu, subjectID, filter)
	if err != nil {
		httputil.WriteServiceError(w, err)
		return
	}
	response.WriteJSON(w, http.StatusOK, report)
}

func parseTeacherReportFilter(r *http.Request) (TeacherReportFilter, error) {
	f := TeacherReportFilter{GapSeconds: DefaultGapSeconds}
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return f, fmt.Errorf("Некорректные параметры")
	}
	for key := range q {
		if strings.HasPrefix(key, "gap_seconds[") {
			return f, fmt.Errorf("Некорректный параметр gap_seconds")
		}
	}
	if q.Has("gap_seconds") {
		raw := q.Get("gap_seconds")
		n, err := strconv.Atoi(raw)
		if len(q["gap_seconds"]) != 1 || err != nil || n < 5 || n > DefaultGapSeconds || strings.HasPrefix(raw, "+") {
			return f, fmt.Errorf("Допустимый разрыв — от 5 до %d секунд", DefaultGapSeconds)
		}
		f.GapSeconds = n
	}
	if raw := q.Get("date_to"); raw != "" {
		f.DateTo, f.ToDay, err = domain.ParseLectureDate(raw)
		if err != nil {
			return f, fmt.Errorf("Некорректная дата окончания")
		}
	}
	if raw := q.Get("date_from"); raw != "" {
		f.DateFrom, f.FromDay, err = domain.ParseLectureDate(raw)
		if err != nil {
			return f, fmt.Errorf("Некорректная дата начала")
		}
	}
	return f, nil
}
