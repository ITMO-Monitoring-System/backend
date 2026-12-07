package user

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"monitoring_backend/internal/config"
	"monitoring_backend/internal/domain"
	httputil "monitoring_backend/internal/http/handlers"
	"monitoring_backend/internal/http/middleware"
	"monitoring_backend/internal/http/response"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gorilla/mux"
)

type UserService interface {
	AddUser(ctx context.Context, request AddUserRequest) error
	AddUserFaces(ctx context.Context, request AddUserFacesRequest) error
	AddUserRoles(ctx context.Context, isu string, roles []string) ([]string, error)
	GetUserRoles(ctx context.Context, isu string) ([]string, error)
	ListUsers(ctx context.Context, req ListUsersRequest) (ListUsersResponse, error)
	GetUserProfile(ctx context.Context, isu string) (UserProfileResponse, error)
	DeleteUser(ctx context.Context, actorISU, isu string) error
	BulkDeleteUsers(ctx context.Context, actorISU string, isus []string) (BulkDeleteUsersResult, error)
	GetUserFace(ctx context.Context, isu string, slot domain.FaceSlot) ([]byte, time.Time, error)
	GetUserFacesMeta(ctx context.Context, isu string) (FacesMetaResponse, error)
	UpdateProfile(ctx context.Context, isu string, request UpdateProfileRequest) (ProfileResponse, error)
}

type UserHandler struct {
	userService UserService
	maxPhotoMiB int
}

func NewUserHandler(userService UserService, upload config.FaceUploadConfig) *UserHandler {
	return &UserHandler{
		userService: userService,
		maxPhotoMiB: upload.PhotoLimitMiB(),
	}
}

// AddUser godoc
// @Summary      Добавление нового пользователя
// @Description  Атомарно создаёт пользователя, пароль, роли и необязательную группу студента. Для группы нужен department_id.
// @Tags         users
// @Accept       json
// @Produce      json
// @Param Authorization header string true "Bearer <JWT>"
// @Param        user  body      AddUserRequest  true  "Пользователь для добавления"
// @Success      201   {string}  string               "ok"
// @Failure      400   {object}  response.ErrorResponse      "Некорректный JSON или обязательные поля отсутствуют"
// @Failure      403,404,409 {object} response.ErrorResponse "Нет прав, группа не найдена или ИСУ уже существует"
// @Failure      500   {object}  response.ErrorResponse      "Ошибка сервиса при добавлении пользователя"
// @Security     BearerAuth
// @Router       /api/user/admin/create [post]
func (h *UserHandler) AddUser(w http.ResponseWriter, r *http.Request) {
	role, ok := middleware.Role(r.Context())
	if !ok || role != "admin" {
		response.WriteError(w, http.StatusForbidden, "admin only")
		return
	}

	var request AddUserRequest

	if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
		response.WriteError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	if err := h.userService.AddUser(r.Context(), request); err != nil {
		httputil.WriteServiceError(w, err)
		return
	}

	response.WriteJSON(w, http.StatusCreated, "ok")
}

// UploadMyFaces godoc
// @Summary      Загрузка фотографий лица студента
// @Description  JPEG или PNG до 5 МиБ на файл по умолчанию. При первой загрузке нужны три ракурса, при замене можно передать один.
// @Tags         users
// @Accept       multipart/form-data
// @Produce      json
// @Param        left_face    formData  file                   false "Фотография левой стороны лица"
// @Param        right_face   formData  file                   false "Фотография правой стороны лица"
// @Param        center_face  formData  file                   false "Фотография фронтальной стороны лица"
// @Success      200          {string}  string                 "ok"
// @Failure      413          {object}  response.ErrorResponse        "Превышен размер файла или запроса"
// @Failure      415          {object}  response.ErrorResponse        "Неподдерживаемый формат фотографии"
// @Security     BearerAuth
// @Router       /api/user/upload/faces [post]
func (h *UserHandler) UploadMyFaces(w http.ResponseWriter, r *http.Request) {
	isu, ok := middleware.UserID(r.Context())
	if !ok || strings.TrimSpace(isu) == "" {
		response.WriteError(w, http.StatusUnauthorized, "authorization required")
		return
	}

	h.uploadFacesForISU(w, r, isu)
}

// UploadFaces godoc
// @Summary      Загрузка фотографий лица по ИСУ
// @Description  Правила загрузки совпадают с /api/user/upload/faces. За другого пользователя может загрузить только администратор.
// @Tags         users
// @Accept       multipart/form-data
// @Produce      json
// @Param        isu path string true "ИСУ пользователя"
// @Param        left_face formData file false "Фотография левой стороны лица"
// @Param        right_face formData file false "Фотография правой стороны лица"
// @Param        center_face formData file false "Фотография фронтальной стороны лица"
// @Success      200 {string} string "ok"
// @Security     BearerAuth
// @Router       /api/user/upload/faces/{isu} [post]
func (h *UserHandler) UploadFaces(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	isu := vars["isu"]

	if isu == "" {
		response.WriteError(w, http.StatusBadRequest, "Incorrect isu in path")
		return
	}

	role, _ := middleware.Role(r.Context())
	userID, hasUserID := middleware.UserID(r.Context())
	if !hasUserID || userID == "" {
		response.WriteError(w, http.StatusUnauthorized, "authorization required")
		return
	}

	// Только админ может загружать фото за другого пользователя
	if role != "admin" && strings.TrimSpace(userID) != strings.TrimSpace(isu) {
		response.WriteError(w, http.StatusForbidden, "можно загружать только свои фото")
		return
	}

	h.uploadFacesForISU(w, r, isu)
}

func (h *UserHandler) uploadFacesForISU(w http.ResponseWriter, r *http.Request, isu string) {
	const multipartOverhead = 64 << 10
	maxBodyBytes := 3*(int64(h.maxPhotoMiB)<<20) + multipartOverhead
	if r.ContentLength > maxBodyBytes {
		response.WriteError(w, http.StatusRequestEntityTooLarge, "Превышен общий размер фотографий.")
		return
	}
	controller := http.NewResponseController(w)
	started := time.Now()
	// Photo uploads and embedding inference take longer than the ordinary API deadline.
	_ = controller.SetReadDeadline(started.Add(faceUploadReadTimeout))
	_ = controller.SetWriteDeadline(started.Add(faceUploadReadTimeout + faceUploadProcessingTimeout + 5*time.Second))
	r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes)
	request, err := parseAddUserFacesRequest(r, isu, h.maxPhotoMiB)
	if err != nil {
		var sizeErr *http.MaxBytesError
		var uploadErr *faceUploadError
		switch {
		case errors.As(err, &sizeErr):
			response.WriteError(w, http.StatusRequestEntityTooLarge, "Превышен общий размер фотографий.")
		case errors.As(err, &uploadErr):
			response.WriteError(w, uploadErr.status, uploadErr.message)
		default:
			response.WriteError(w, http.StatusBadRequest, "Не удалось прочитать фотографии из запроса.")
		}
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), faceUploadProcessingTimeout)
	defer cancel()
	if err := h.userService.AddUserFaces(ctx, request); err != nil {
		writeAddFacesError(w, err)
		return
	}

	response.WriteJSON(w, http.StatusOK, "ok")
}

func writeAddFacesError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, domain.ErrFaceImageNotFound):
		response.WriteError(w, http.StatusBadRequest, "Для первой загрузки выберите все три фотографии.")
	case errors.Is(err, domain.ErrBiometricConsentRequired):
		response.WriteError(w, http.StatusForbidden, "нет действующего согласия на обработку биометрических персональных данных")
		return
	case errors.Is(err, domain.ErrEmbeddingServiceUnavailable), errors.Is(err, context.DeadlineExceeded):
		response.WriteError(w, http.StatusServiceUnavailable, "embedding service unavailable")
		return
	case errors.Is(err, domain.ErrFaceNotDetected):
		response.WriteError(w, http.StatusUnprocessableEntity, "face was not detected in one or more photos")
		return
	default:
		httputil.WriteServiceError(w, err)
	}
}

// AddRole godoc
// @Summary      Добавить одну или несколько ролей пользователю
// @Description  Назначает все запрошенные роли атомарно. Принимает ISU и role и/или roles. Для запроса с одним полем role возвращает JSON-строку ok.
// @Tags         users
// @Accept       json
// @Produce      json
// @Param Authorization header string true "Bearer <JWT>"
// @Param        request body AddUserRoleRequest true "ISU и роль(и) для добавления"
// @Success      201 {object} AddUserRolesResponse "Ответ на запрос с массивом roles"
// @Failure      400 {object} response.ErrorResponse "Некорректный запрос"
// @Failure      401 {object} response.ErrorResponse "Не авторизован"
// @Failure      404 {object} response.ErrorResponse "Пользователь не найден"
// @Failure      409 {object} response.ErrorResponse "Роль уже назначена"
// @Failure      403 {object} response.ErrorResponse "Нет прав"
// @Failure      500 {object} response.ErrorResponse "Внутренняя ошибка"
// @Security     BearerAuth
// @Router       /api/user/admin/roles [post]
func (h *UserHandler) AddRole(w http.ResponseWriter, r *http.Request) {
	role, ok := middleware.Role(r.Context())
	if !ok || role != "admin" {
		response.WriteError(w, http.StatusForbidden, "admin only")
		return
	}

	var req AddUserRoleRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		response.WriteError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	req.ISU = strings.TrimSpace(req.ISU)
	if req.ISU == "" {
		response.WriteError(w, http.StatusBadRequest, "isu is required")
		return
	}

	roles := make([]string, 0, len(req.Roles)+1)
	if strings.TrimSpace(req.Role) != "" {
		roles = append(roles, req.Role)
	}
	roles = append(roles, req.Roles...)

	if len(roles) == 0 {
		response.WriteError(w, http.StatusBadRequest, "role or roles is required")
		return
	}

	assigned, err := h.userService.AddUserRoles(r.Context(), req.ISU, roles)
	if err != nil {
		switch {
		case errors.Is(err, domain.ErrRoleAlreadyAssigned):
			response.WriteError(w, http.StatusConflict, "role already assigned")
		case errors.Is(err, domain.ErrUserNotFound):
			response.WriteError(w, http.StatusNotFound, "user not found")
		case errors.Is(err, domain.ErrInvalidInput):
			response.WriteError(w, http.StatusBadRequest, err.Error())
		default:
			httputil.WriteServiceError(w, err)
		}
		return
	}

	if req.Roles == nil {
		response.WriteJSON(w, http.StatusCreated, "ok")
		return
	}
	response.WriteJSON(w, http.StatusCreated, AddUserRolesResponse{ISU: req.ISU, Roles: assigned})
}

// GetRoles godoc
// @Summary      Получить роли пользователя
// @Description  Возвращает список ролей пользователя. ISU передаётся query-параметром ?isu=...
// @Tags         users
// @Accept       json
// @Produce      json
// @Param        isu query string true "ISU пользователя"
// @Success      200 {object} user.GetUserRolesResponse
// @Failure      400 {object} response.ErrorResponse "Некорректный ISU"
// @Failure      401  {string}  string "Authorization required"
// @Failure      403  {object}  response.ErrorResponse "Admin only"
// @Failure      404 {object} response.ErrorResponse "Пользователь не найден"
// @Failure      500 {object} response.ErrorResponse "Внутренняя ошибка"
// @Security     BearerAuth
// @Router       /api/user/roles [get]
func (h *UserHandler) GetRoles(w http.ResponseWriter, r *http.Request) {
	isu := strings.TrimSpace(r.URL.Query().Get("isu"))
	if isu == "" {
		response.WriteError(w, http.StatusBadRequest, "isu is required")
		return
	}

	roles, err := h.userService.GetUserRoles(r.Context(), isu)
	if err != nil {
		httputil.WriteServiceError(w, err)
		return
	}

	resp := GetUserRolesResponse{
		ISU:   isu,
		Roles: roles,
	}
	response.WriteJSON(w, http.StatusOK, resp)
}

// ListUsers godoc
// @Summary      Список пользователей
// @Description  Возвращает список пользователей в виде таблицы: пагинация, фильтры по роли/направлению/группе, сортировка.
// @Tags         users
// @Produce      json
// @Param Authorization header string true "Bearer <JWT>"
// @Param        limit         query int    false "Кол-во записей (default 50, max 200)"
// @Param        offset        query int    false "Смещение (default 0)"
// @Param        role          query string false "Фильтр по роли (admin, teacher, student)"
// @Param        department_id query int    false "Фильтр по направлению студента"
// @Param        group_code    query string false "Фильтр по группе студента"
// @Param        sort          query string false "Поле сортировки: isu, first_name, last_name (default last_name); префикс '-' для убывания"
// @Success      200 {object} user.ListUsersResponse
// @Failure      400 {object} response.ErrorResponse "Некорректные параметры"
// @Failure      403 {object} response.ErrorResponse "Нет прав"
// @Failure      500 {object} response.ErrorResponse "Внутренняя ошибка"
// @Security     BearerAuth
// @Router       /api/users [get]
func (h *UserHandler) ListUsers(w http.ResponseWriter, r *http.Request) {
	role, ok := middleware.Role(r.Context())
	if !ok || role != "admin" {
		response.WriteError(w, http.StatusForbidden, "admin only")
		return
	}

	limit, err := httputil.QueryInt(r, "limit", 50)
	if err != nil {
		response.WriteError(w, http.StatusBadRequest, err.Error())
		return
	}
	offset, err := httputil.QueryInt(r, "offset", 0)
	if err != nil {
		response.WriteError(w, http.StatusBadRequest, err.Error())
		return
	}
	departmentID, err := httputil.QueryInt64Ptr(r, "department_id")
	if err != nil {
		response.WriteError(w, http.StatusBadRequest, err.Error())
		return
	}

	sortBy := strings.TrimSpace(r.URL.Query().Get("sort"))
	sortDesc := strings.HasPrefix(sortBy, "-")
	sortBy = strings.TrimPrefix(sortBy, "-")

	req := ListUsersRequest{
		Limit:        limit,
		Offset:       offset,
		Role:         strings.TrimSpace(r.URL.Query().Get("role")),
		DepartmentID: departmentID,
		GroupCode:    strings.TrimSpace(r.URL.Query().Get("group_code")),
		SortBy:       sortBy,
		SortDesc:     sortDesc,
	}

	resp, err := h.userService.ListUsers(r.Context(), req)
	if err != nil {
		httputil.WriteServiceError(w, err)
		return
	}

	response.WriteJSON(w, http.StatusOK, resp)
}

// GetUserProfile godoc
// @Summary      Профиль пользователя для администратора
// @Tags         users
// @Produce      json
// @Param        isu query string true "ИСУ пользователя"
// @Success      200 {object} user.UserProfileResponse
// @Failure      400 {object} response.ErrorResponse "ИСУ не указан"
// @Failure      403 {object} response.ErrorResponse "Нет прав"
// @Failure      404 {object} response.ErrorResponse "Пользователь не найден"
// @Security     BearerAuth
// @Router       /api/user/admin/profile [get]
func (h *UserHandler) GetUserProfile(w http.ResponseWriter, r *http.Request) {
	isu := strings.TrimSpace(r.URL.Query().Get("isu"))
	if isu == "" {
		response.WriteError(w, http.StatusBadRequest, "isu is required")
		return
	}
	profile, err := h.userService.GetUserProfile(r.Context(), isu)
	if err != nil {
		httputil.WriteServiceError(w, err)
		return
	}
	response.WriteJSON(w, http.StatusOK, profile)
}

// BulkDeleteUsers godoc
// @Summary      Массовое удаление пользователей
// @Description  Удаляет несколько пользователей по списку ISU. Каждый обрабатывается независимо; ответ сообщает, кто удалён и кто пропущен (и почему).
// @Tags         users
// @Accept       json
// @Produce      json
// @Param Authorization header string true "Bearer <JWT>"
// @Param        request body BulkDeleteUsersRequest true "Список ISU для удаления"
// @Success      200 {object} user.BulkDeleteUsersResult
// @Failure      400 {object} response.ErrorResponse "Некорректный запрос"
// @Failure      403 {object} response.ErrorResponse "Нет прав"
// @Security     BearerAuth
// @Router       /api/users [delete]
func (h *UserHandler) BulkDeleteUsers(w http.ResponseWriter, r *http.Request) {
	role, _ := middleware.Role(r.Context())
	actorISU, ok := middleware.UserID(r.Context())
	if !ok || actorISU == "" || role != "admin" {
		response.WriteError(w, http.StatusForbidden, "admin only")
		return
	}

	var req BulkDeleteUsersRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		response.WriteError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if len(req.Isus) == 0 {
		response.WriteError(w, http.StatusBadRequest, "isus is required")
		return
	}

	result, err := h.userService.BulkDeleteUsers(r.Context(), actorISU, req.Isus)
	if err != nil {
		httputil.WriteServiceError(w, err)
		return
	}

	response.WriteJSON(w, http.StatusOK, result)
}

// DeleteUser godoc
// @Summary      Удалить пользователя
// @Description  Удаляет пользователя по ISU.
// @Tags         users
// @Produce      json
// @Param Authorization header string true "Bearer <JWT>"
// @Param        isu path string true "ISU пользователя"
// @Success      200 {string} string "ok"
// @Failure      400 {object} response.ErrorResponse "ISU не указан"
// @Failure      403 {object} response.ErrorResponse "Нет прав"
// @Failure      404 {object} response.ErrorResponse "Пользователь не найден"
// @Failure      409 {object} response.ErrorResponse "Учётная запись защищена от удаления"
// @Failure      500 {object} response.ErrorResponse "Внутренняя ошибка"
// @Security     BearerAuth
// @Router       /api/users/{isu} [delete]
func (h *UserHandler) DeleteUser(w http.ResponseWriter, r *http.Request) {
	role, _ := middleware.Role(r.Context())
	actorISU, ok := middleware.UserID(r.Context())
	if !ok || actorISU == "" || role != "admin" {
		response.WriteError(w, http.StatusForbidden, "admin only")
		return
	}

	isu := strings.TrimSpace(mux.Vars(r)["isu"])
	if isu == "" {
		response.WriteError(w, http.StatusBadRequest, "isu is required")
		return
	}

	if err := h.userService.DeleteUser(r.Context(), actorISU, isu); err != nil {
		switch {
		case errors.Is(err, domain.ErrUserNotFound):
			response.WriteError(w, http.StatusNotFound, "user not found")
		case errors.Is(err, domain.ErrUserHasLectures):
			response.WriteError(w, http.StatusConflict, "user is a teacher with existing lectures — reassign or delete them first")
		case errors.Is(err, domain.ErrDeleteOwnAccount), errors.Is(err, domain.ErrDeleteLastAdmin):
			response.WriteJSON(w, http.StatusConflict, map[string]string{
				"code": "protected_user", "error": err.Error(),
			})
		default:
			log.Printf("delete user %s failed: %v", isu, err)
			response.WriteError(w, http.StatusInternalServerError, "internal server error")
		}
		return
	}

	response.WriteJSON(w, http.StatusOK, "ok")
}

// GetMyFacesMeta godoc
// @Summary      Метаданные загруженных фото лица
// @Description  Возвращает признак наличия фото, дату последнего обновления и лимит на размер фотографии в МиБ.
// @Tags         users
// @Produce      json
// @Param Authorization header string true "Bearer <JWT>"
// @Success      200 {object} FacesMetaResponse
// @Failure      401 {object} response.ErrorResponse
// @Security     BearerAuth
// @Router       /api/user/faces/me/meta [get]
func (h *UserHandler) GetMyFacesMeta(w http.ResponseWriter, r *http.Request) {
	isu, ok := middleware.UserID(r.Context())
	if !ok || strings.TrimSpace(isu) == "" {
		response.WriteError(w, http.StatusUnauthorized, "authorization required")
		return
	}

	meta, err := h.userService.GetUserFacesMeta(r.Context(), isu)
	if err != nil {
		response.WriteError(w, http.StatusInternalServerError, err.Error())
		return
	}
	meta.MaxPhotoMiB = h.maxPhotoMiB
	response.WriteJSON(w, http.StatusOK, meta)
}

// GetMyFace godoc
// @Summary      Получить фото лица студента (левая/фронт/правая)
// @Description  Возвращает байты одной из трёх сохранённых фотографий с угаданным Content-Type.
// @Tags         users
// @Produce      image/jpeg
// @Param Authorization header string true "Bearer <JWT>"
// @Param        slot path string true "left|center|right"
// @Success      200
// @Failure      400 {object} response.ErrorResponse "Неверный slot"
// @Failure      401 {object} response.ErrorResponse
// @Failure      404 {object} response.ErrorResponse "Фото не загружено"
// @Security     BearerAuth
// @Router       /api/user/faces/me/{slot} [get]
func (h *UserHandler) GetMyFace(w http.ResponseWriter, r *http.Request) {
	isu, ok := middleware.UserID(r.Context())
	if !ok || strings.TrimSpace(isu) == "" {
		response.WriteError(w, http.StatusUnauthorized, "authorization required")
		return
	}

	slotRaw := mux.Vars(r)["slot"]
	slot, ok := domain.ParseFaceSlot(slotRaw)
	if !ok {
		response.WriteError(w, http.StatusBadRequest, "slot must be one of: left, center, right")
		return
	}

	data, updatedAt, err := h.userService.GetUserFace(r.Context(), isu, slot)
	if err != nil {
		if errors.Is(err, domain.ErrFaceImageNotFound) {
			response.WriteError(w, http.StatusNotFound, "face image not found")
			return
		}
		response.WriteError(w, http.StatusInternalServerError, err.Error())
		return
	}

	ct := http.DetectContentType(data)
	w.Header().Set("Content-Type", ct)
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.Header().Set("Last-Modified", updatedAt.UTC().Format(http.TimeFormat))
	w.Header().Set("Cache-Control", "private, max-age=0, must-revalidate")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

// UpdateMyProfile godoc
// @Summary      Редактирование своего профиля
// @Description  Обновляет ФИО текущего пользователя. Имя и фамилия обязательны. Если patronymic отсутствует, отчество сохраняется. null или пустая строка очищают отчество.
// @Tags         users
// @Accept       json
// @Produce      json
// @Security     BearerAuth
// @Param        request body UpdateProfileRequest true "Новые ФИО"
// @Success      200 {object} ProfileResponse
// @Failure      400 {object} response.ErrorResponse "Некорректные данные"
// @Failure      401 {object} response.ErrorResponse "Не авторизован"
// @Failure      404 {object} response.ErrorResponse "Пользователь не найден"
// @Failure      500 {object} response.ErrorResponse "Внутренняя ошибка"
// @Router       /api/user/me [put]
func (h *UserHandler) UpdateMyProfile(w http.ResponseWriter, r *http.Request) {
	isu, ok := middleware.UserID(r.Context())
	if !ok || strings.TrimSpace(isu) == "" {
		response.WriteError(w, http.StatusUnauthorized, "authorization required")
		return
	}

	var req UpdateProfileRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		response.WriteError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	resp, err := h.userService.UpdateProfile(r.Context(), isu, req)
	if err != nil {
		httputil.WriteServiceError(w, err)
		return
	}

	response.WriteJSON(w, http.StatusOK, resp)
}
