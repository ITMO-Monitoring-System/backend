package group

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"

	"github.com/gorilla/mux"

	"monitoring_backend/internal/domain"
	httputil "monitoring_backend/internal/http/handlers"
	"monitoring_backend/internal/http/middleware"
	"monitoring_backend/internal/http/response"
)

type GroupService interface {
	GetByCode(ctx context.Context, req GetGroupByCodeRequest) (GroupResponse, error)
	ListByDepartment(ctx context.Context, req ListGroupsByDepartmentRequest) ([]GroupResponse, error)
	Create(ctx context.Context, req CreateGroupRequest) (GroupResponse, error)
	BulkCreate(ctx context.Context, req BulkCreateGroupsRequest) (BulkCreateGroupsResult, error)
	Update(ctx context.Context, code string, req UpdateGroupRequest) (GroupResponse, error)
	Delete(ctx context.Context, code string) error
}

type GroupHandler struct {
	service GroupService
}

func NewGroupHandler(service GroupService) *GroupHandler {
	return &GroupHandler{service: service}
}

// GetGroupByCode godoc
// @Summary      Get group by code
// @Tags         groups
// @Produce      json
// @Param        code  path      string  true  "Group code"
// @Success      200  {object}  group.GroupResponse
// @Failure      400  {object}  response.ErrorResponse
// @Failure      404  {object}  response.ErrorResponse
// @Failure      500  {object}  response.ErrorResponse
// @Router       /api/groups/{code} [get]
func (h *GroupHandler) GetByCode(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	code, err := httputil.PathString("code", vars)
	if err != nil {
		response.WriteError(w, http.StatusBadRequest, err.Error())
		return
	}

	resp, err := h.service.GetByCode(r.Context(), GetGroupByCodeRequest{Code: code})
	if err != nil {
		httputil.WriteServiceError(w, err)
		return
	}

	response.WriteJSON(w, http.StatusOK, resp)
}

// ListGroupsByDepartment godoc
// @Summary      List groups by department
// @Tags         groups
// @Produce      json
// @Param        department_id  path  int  true  "Department ID"
// @Success      200  {array}   group.GroupResponse
// @Failure      400  {object}  response.ErrorResponse
// @Failure      404  {object}  response.ErrorResponse
// @Failure      500  {object}  response.ErrorResponse
// @Router       /api/departments/{department_id}/groups [get]
func (h *GroupHandler) ListByDepartment(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	deptID, err := httputil.PathInt64(r, "department_id", vars)
	if err != nil {
		response.WriteError(w, http.StatusBadRequest, err.Error())
		return
	}

	resp, err := h.service.ListByDepartment(r.Context(), ListGroupsByDepartmentRequest{DepartmentID: deptID})
	if err != nil {
		httputil.WriteServiceError(w, err)
		return
	}

	response.WriteJSON(w, http.StatusOK, resp)
}

// CreateGroup godoc
// @Summary      Create group
// @Description  Requires an admin account.
// @Tags         groups
// @Accept       json
// @Produce      json
// @Param        request  body      group.CreateGroupRequest  true  "Group payload"
// @Success      201  {object}  group.GroupResponse
// @Failure      400  {object}  response.ErrorResponse
// @Failure      401  {object}  response.ErrorResponse
// @Failure      403  {object}  response.ErrorResponse
// @Failure      409  {object}  response.ErrorResponse
// @Failure      500  {object}  response.ErrorResponse
// @Router       /api/groups [post]
func (h *GroupHandler) Create(w http.ResponseWriter, r *http.Request) {
	if role, ok := middleware.Role(r.Context()); !ok || role != "admin" {
		response.WriteError(w, http.StatusForbidden, "admin only")
		return
	}

	var req CreateGroupRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		response.WriteError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if req.Code == "" || req.DepartmentID == 0 {
		response.WriteError(w, http.StatusBadRequest, "code and department_id are required")
		return
	}

	resp, err := h.service.Create(r.Context(), req)
	if err != nil {
		httputil.WriteServiceError(w, err)
		return
	}

	response.WriteJSON(w, http.StatusCreated, resp)
}

// BulkCreateGroups godoc
// @Summary      Массовое создание групп
// @Description  Создаёт до 100 групп в одном направлении и возвращает отчёт. Только для администратора. Максимальный размер запроса — 64 КиБ.
// @Tags         groups
// @Accept       json
// @Produce      json
// @Param        request  body      group.BulkCreateGroupsRequest  true  "Направление и список кодов групп"
// @Success      200  {object}  group.BulkCreateGroupsResult
// @Failure      400  {object}  response.ErrorResponse
// @Failure      401  {object}  response.ErrorResponse
// @Failure      403  {object}  response.ErrorResponse
// @Failure      404  {object}  response.ErrorResponse
// @Failure      413  {object}  response.ErrorResponse
// @Failure      500  {object}  response.ErrorResponse
// @Router       /api/groups/bulk [post]
func (h *GroupHandler) BulkCreate(w http.ResponseWriter, r *http.Request) {
	if role, ok := middleware.Role(r.Context()); !ok || role != "admin" {
		response.WriteError(w, http.StatusForbidden, "admin only")
		return
	}

	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 64<<10))
	var sizeErr *http.MaxBytesError
	if errors.As(err, &sizeErr) {
		response.WriteError(w, http.StatusRequestEntityTooLarge, "Список кодов слишком большой.")
		return
	}
	var req BulkCreateGroupsRequest
	if err != nil || json.Unmarshal(body, &req) != nil {
		response.WriteError(w, http.StatusBadRequest, "Не удалось прочитать список кодов групп.")
		return
	}

	resp, err := h.service.BulkCreate(r.Context(), req)
	switch {
	case errors.Is(err, domain.ErrInvalidInput):
		httputil.WriteServiceError(w, err)
	case errors.Is(err, domain.ErrorDepartmentNotFound):
		response.WriteError(w, http.StatusNotFound, "Направление не найдено.")
	case err != nil:
		slog.ErrorContext(r.Context(), "bulk group creation failed", "department_id", req.DepartmentID, "error", err)
		response.WriteError(w, http.StatusInternalServerError, "Не удалось создать группы.")
	default:
		response.WriteJSON(w, http.StatusOK, resp)
	}
}

// UpdateGroup godoc
// @Summary      Обновить код и направление группы
// @Tags         groups
// @Accept       json
// @Produce      json
// @Param        code path string true "Текущий код группы"
// @Param        request body UpdateGroupRequest true "Новый код и направление группы"
// @Success      200 {object} GroupResponse
// @Failure      409 {object} response.ErrorResponse "Группа изменилась или код уже занят"
// @Security     BearerAuth
// @Router       /api/groups/{code} [put]
func (h *GroupHandler) Update(w http.ResponseWriter, r *http.Request) {
	code, err := httputil.PathString("code", mux.Vars(r))
	if err != nil {
		response.WriteError(w, http.StatusBadRequest, err.Error())
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 4<<10))
	var sizeErr *http.MaxBytesError
	if errors.As(err, &sizeErr) {
		response.WriteError(w, http.StatusRequestEntityTooLarge, "Запрос слишком большой.")
		return
	}
	var req UpdateGroupRequest
	if err != nil || json.Unmarshal(body, &req) != nil {
		response.WriteError(w, http.StatusBadRequest, "Не удалось прочитать данные группы.")
		return
	}
	resp, err := h.service.Update(r.Context(), code, req)
	switch {
	case errors.Is(err, domain.ErrGroupCodeTaken):
		response.WriteError(w, http.StatusConflict, "Группа с таким кодом уже существует.")
	case errors.Is(err, domain.ErrGroupChanged):
		response.WriteJSON(w, http.StatusConflict, map[string]string{
			"code":  "group_changed",
			"error": err.Error(),
		})
	case errors.Is(err, domain.ErrGroupNotFound):
		response.WriteJSON(w, http.StatusNotFound, map[string]string{
			"code":  "group_not_found",
			"error": "Группа не найдена.",
		})
	case errors.Is(err, domain.ErrorDepartmentNotFound):
		response.WriteError(w, http.StatusNotFound, "Направление не найдено.")
	case errors.Is(err, domain.ErrInvalidInput):
		httputil.WriteServiceError(w, err)
	case err != nil:
		slog.ErrorContext(r.Context(), "group update failed", "error", err)
		response.WriteError(w, http.StatusInternalServerError, "Не удалось сохранить группу.")
	default:
		response.WriteJSON(w, http.StatusOK, resp)
	}
}

// DeleteGroup godoc
// @Summary      Delete group
// @Tags         groups
// @Param        code  path  string  true  "Group code"
// @Success      204
// @Failure      400  {object}  response.ErrorResponse
// @Failure      401  {string}  string "Authorization required"
// @Failure      403  {object}  response.ErrorResponse "Admin only"
// @Failure      409  {object}  response.ErrorResponse
// @Failure      500  {object}  response.ErrorResponse
// @Security     BearerAuth
// @Router       /api/groups/{code} [delete]
func (h *GroupHandler) Delete(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	code, err := httputil.PathString("code", vars)
	if err != nil {
		response.WriteError(w, http.StatusBadRequest, err.Error())
		return
	}

	if err := h.service.Delete(r.Context(), code); err != nil {
		httputil.WriteServiceError(w, err)
		return
	}

	w.WriteHeader(http.StatusNoContent)
}
