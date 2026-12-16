package lecture

import (
	"context"
	"encoding/json"
	"net/http"

	"github.com/gorilla/mux"

	"monitoring_backend/internal/domain"
	httputil "monitoring_backend/internal/http/handlers"
	"monitoring_backend/internal/http/middleware"
	"monitoring_backend/internal/http/response"
)

type LectureService interface {
	Delete(ctx context.Context, id int64, teacherID string) error
	Update(ctx context.Context, id int64, req CreateLectureRequest) (LectureResponse, error)
	Create(ctx context.Context, req CreateLectureRequest) (LectureResponse, error)
	GetByID(ctx context.Context, req GetLectureByIDRequest) (LectureResponse, error)
	ListByTeacher(ctx context.Context, req ListLecturesByTeacherRequest) ([]LectureListItemResponse, error)
	ListBySubject(ctx context.Context, req ListLecturesBySubjectRequest) ([]LectureListItemResponse, error)
	ListByGroup(ctx context.Context, req ListLecturesByGroupRequest) ([]LectureListItemResponse, error)
}

type LectureHandler struct {
	service LectureService
}

func NewLectureHandler(service LectureService) *LectureHandler {
	return &LectureHandler{service: service}
}

// CreateLecture godoc
// @Summary      Create lecture
// @Tags         lectures
// @Accept       json
// @Produce      json
// @Param        Authorization header string true "Bearer token"
// @Param        request  body      lecture.CreateLectureRequest  true  "Lecture payload"
// @Success      201  {object}  lecture.LectureResponse
// @Failure      400  {object}  response.ErrorResponse
// @Failure      401,403  {object}  response.ErrorResponse
// @Failure      409  {object}  response.ErrorResponse
// @Failure      500  {object}  response.ErrorResponse
// @Router       /api/lectures [post]
func (h *LectureHandler) Create(w http.ResponseWriter, r *http.Request) {
	req, ok := lectureRequest(w, r)
	if !ok {
		return
	}

	resp, err := h.service.Create(r.Context(), req)
	if err != nil {
		httputil.WriteServiceError(w, err)
		return
	}

	response.WriteJSON(w, http.StatusCreated, resp)
}

// Update godoc
// @Summary Update a lecture owned by the authenticated teacher
// @Tags lectures
// @Accept json
// @Produce json
// @Param id path int true "Lecture ID"
// @Param Authorization header string true "Bearer token"
// @Param request body CreateLectureRequest true "Lecture details"
// @Success 200 {object} LectureResponse
// @Failure 400,401,403,404,409 {object} response.ErrorResponse
// @Router /api/lectures/{id} [put]
func (h *LectureHandler) Update(w http.ResponseWriter, r *http.Request) {
	id, err := httputil.PathInt64(r, "id", mux.Vars(r))
	if err != nil || id <= 0 {
		response.WriteError(w, http.StatusBadRequest, "некорректный идентификатор лекции")
		return
	}
	req, ok := lectureRequest(w, r)
	if !ok {
		return
	}
	item, err := h.service.Update(r.Context(), id, req)
	if err != nil {
		httputil.WriteServiceError(w, err)
		return
	}
	response.WriteJSON(w, http.StatusOK, item)
}

// Delete godoc
// @Summary Delete an owned lecture without attendance marks
// @Tags lectures
// @Param id path int true "Lecture ID"
// @Param Authorization header string true "Bearer token"
// @Success 204
// @Failure 400,401,403,404,409 {object} response.ErrorResponse
// @Router /api/lectures/{id} [delete]
func (h *LectureHandler) Delete(w http.ResponseWriter, r *http.Request) {
	id, err := httputil.PathInt64(r, "id", mux.Vars(r))
	if err != nil || id <= 0 {
		response.WriteError(w, http.StatusBadRequest, "некорректный идентификатор лекции")
		return
	}
	actor, ok := lectureTeacher(w, r)
	if !ok {
		return
	}
	if err := h.service.Delete(r.Context(), id, actor); err != nil {
		httputil.WriteServiceError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func lectureTeacher(w http.ResponseWriter, r *http.Request) (string, bool) {
	actor, _ := middleware.UserID(r.Context())
	role, _ := middleware.Role(r.Context())
	if role != "teacher" || actor == "" {
		response.WriteError(w, http.StatusForbidden, "действие доступно только преподавателю")
		return "", false
	}
	return actor, true
}

func lectureRequest(w http.ResponseWriter, r *http.Request) (CreateLectureRequest, bool) {
	var req CreateLectureRequest
	actor, ok := lectureTeacher(w, r)
	if !ok {
		return req, false
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		response.WriteError(w, http.StatusBadRequest, "некорректные данные лекции")
		return req, false
	}
	req.TeacherID = actor
	return req, true
}

// GetLectureByID godoc
// @Summary      Get lecture by ID
// @Tags         lectures
// @Produce      json
// @Param        id  path      int  true  "Lecture ID"
// @Success      200  {object}  lecture.LectureResponse
// @Failure      400  {object}  response.ErrorResponse
// @Failure      404  {object}  response.ErrorResponse
// @Failure      500  {object}  response.ErrorResponse
// @Router       /api/lectures/{id} [get]
func (h *LectureHandler) GetByID(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	id, err := httputil.PathInt64(r, "id", vars)
	if err != nil {
		response.WriteError(w, http.StatusBadRequest, err.Error())
		return
	}

	resp, err := h.service.GetByID(r.Context(), GetLectureByIDRequest{ID: id})
	if err != nil {
		httputil.WriteServiceError(w, err)
		return
	}

	response.WriteJSON(w, http.StatusOK, resp)
}

// ListLecturesByTeacher godoc
// @Summary      List lectures by teacher
// @Tags         lectures
// @Produce      json
// @Param        isu   path   string  true  "Teacher ISU"
// @Param        from  query  string  false  "Inclusive start (RFC3339 or YYYY-MM-DD in each lecture's time zone)"
// @Param        to    query  string  false  "Inclusive end (RFC3339 or YYYY-MM-DD in each lecture's time zone)"
// @Success      200  {array}   lecture.LectureListItemResponse
// @Failure      400  {object}  response.ErrorResponse
// @Failure      500  {object}  response.ErrorResponse
// @Router       /api/teachers/{isu}/lectures [get]
func (h *LectureHandler) ListByTeacher(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	teacherID, err := httputil.PathString("isu", vars)
	if err != nil {
		response.WriteError(w, http.StatusBadRequest, err.Error())
		return
	}

	req := ListLecturesByTeacherRequest{TeacherID: teacherID}
	q := r.URL.Query()
	for _, key := range []string{"from", "to"} {
		if !q.Has(key) {
			continue
		}
		value, day, err := domain.ParseLectureDate(q.Get(key))
		if err != nil || len(q[key]) != 1 {
			response.WriteError(w, http.StatusBadRequest, "invalid "+key+" (expected RFC3339 or YYYY-MM-DD)")
			return
		}
		bound := &domain.LectureCatalogBound{Time: value, DateOnly: day}
		if key == "from" {
			req.From = bound
		} else {
			req.To = bound
		}
	}
	// A mixed pair can only be compared after resolving the lecture's time zone.
	if req.From != nil && req.To != nil && req.From.DateOnly == req.To.DateOnly && req.To.Time.Before(req.From.Time) {
		response.WriteError(w, http.StatusBadRequest, "invalid date range")
		return
	}
	resp, err := h.service.ListByTeacher(r.Context(), req)
	if err != nil {
		httputil.WriteServiceError(w, err)
		return
	}

	response.WriteJSON(w, http.StatusOK, resp)
}

// ListLecturesBySubject godoc
// @Summary      List lectures by subject
// @Tags         lectures
// @Produce      json
// @Param        id    path   int     true  "Subject ID"
// @Param        from  query  string  true  "RFC3339 start time"
// @Param        to    query  string  true  "RFC3339 end time"
// @Success      200  {array}   lecture.LectureListItemResponse
// @Failure      400  {object}  response.ErrorResponse
// @Failure      500  {object}  response.ErrorResponse
// @Router       /api/subjects/{id}/lectures [get]
func (h *LectureHandler) ListBySubject(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	subjectID, err := httputil.PathInt64(r, "id", vars)
	if err != nil {
		response.WriteError(w, http.StatusBadRequest, err.Error())
		return
	}
	from, err := httputil.QueryTimeRFC3339(r, "from")
	if err != nil {
		response.WriteError(w, http.StatusBadRequest, err.Error())
		return
	}
	to, err := httputil.QueryTimeRFC3339(r, "to")
	if err != nil {
		response.WriteError(w, http.StatusBadRequest, err.Error())
		return
	}

	resp, err := h.service.ListBySubject(r.Context(), ListLecturesBySubjectRequest{
		SubjectID: subjectID,
		From:      from,
		To:        to,
	})
	if err != nil {
		httputil.WriteServiceError(w, err)
		return
	}

	response.WriteJSON(w, http.StatusOK, resp)
}

// ListLecturesByGroup godoc
// @Summary      List lectures by group
// @Tags         lectures
// @Produce      json
// @Param        code  path   string  true  "Group code"
// @Param        from  query  string  true  "RFC3339 start time"
// @Param        to    query  string  true  "RFC3339 end time"
// @Success      200  {array}   lecture.LectureListItemResponse
// @Failure      400  {object}  response.ErrorResponse
// @Failure      500  {object}  response.ErrorResponse
// @Router       /api/groups/{code}/lectures [get]
func (h *LectureHandler) ListByGroup(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	code, err := httputil.PathString("code", vars)
	if err != nil {
		response.WriteError(w, http.StatusBadRequest, err.Error())
		return
	}
	from, err := httputil.QueryTimeRFC3339(r, "from")
	if err != nil {
		response.WriteError(w, http.StatusBadRequest, err.Error())
		return
	}
	to, err := httputil.QueryTimeRFC3339(r, "to")
	if err != nil {
		response.WriteError(w, http.StatusBadRequest, err.Error())
		return
	}

	resp, err := h.service.ListByGroup(r.Context(), ListLecturesByGroupRequest{
		GroupCode: code,
		From:      from,
		To:        to,
	})
	if err != nil {
		httputil.WriteServiceError(w, err)
		return
	}

	response.WriteJSON(w, http.StatusOK, resp)
}
