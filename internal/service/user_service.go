package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"monitoring_backend/internal/domain"
	"monitoring_backend/internal/repository/postgres"
	"monitoring_backend/internal/service/common"
	"strings"
	"time"
	"unicode/utf8"

	http "monitoring_backend/internal/http/handlers/user"
)

type userService struct {
	userRepo    postgres.UserRepository
	consentRepo postgres.ConsentRepository
}

func NewUserService(userRepo postgres.UserRepository, consentRepo postgres.ConsentRepository) *userService {
	return &userService{userRepo: userRepo, consentRepo: consentRepo}
}

func (s *userService) AddUser(ctx context.Context, request http.AddUserRequest) error {
	request.ISU = strings.TrimSpace(request.ISU)
	request.Name = strings.TrimSpace(request.Name)
	request.LastName = strings.TrimSpace(request.LastName)
	if request.ISU == "" || request.Name == "" || request.LastName == "" || strings.TrimSpace(request.Password) == "" {
		return fmt.Errorf("%w: ИСУ, имя, фамилия и пароль обязательны", domain.ErrInvalidInput)
	}
	if len(request.Password) > 72 || len([]rune(request.Name)) > 125 || len([]rune(request.LastName)) > 125 {
		return fmt.Errorf("%w: Слишком длинное имя, фамилия или пароль (не более 72 байт)", domain.ErrInvalidInput)
	}
	if request.Patronymic != nil {
		value := strings.TrimSpace(*request.Patronymic)
		if len([]rune(value)) > 125 {
			return fmt.Errorf("%w: Слишком длинное отчество", domain.ErrInvalidInput)
		}
		request.Patronymic = &value
	}
	roles := make([]string, 0, len(request.Roles))
	seen := map[string]bool{}
	for _, role := range request.Roles {
		role = strings.TrimSpace(role)
		if role != "admin" && role != "teacher" && role != "student" {
			return fmt.Errorf("%w: Неизвестная роль", domain.ErrInvalidInput)
		}
		if !seen[role] {
			roles = append(roles, role)
			seen[role] = true
		}
	}
	if request.GroupCode != nil {
		value := strings.TrimSpace(*request.GroupCode)
		request.GroupCode = &value
		if value == "" || !seen["student"] || request.DepartmentID == nil || *request.DepartmentID <= 0 {
			return fmt.Errorf("%w: Для группы выберите роль студента и направление", domain.ErrInvalidInput)
		}
	} else if request.DepartmentID != nil {
		return fmt.Errorf("%w: Выберите группу направления", domain.ErrInvalidInput)
	}
	passwordHash, err := common.HashPassword(request.Password)
	if err != nil {
		return err
	}
	return s.userRepo.CreateWithAccess(ctx, domain.User{
		ISU: request.ISU, FirstName: request.Name, LastName: request.LastName,
		Patronymic: request.Patronymic, Roles: roles, GroupCode: request.GroupCode,
	}, passwordHash, request.DepartmentID)
}

func (s *userService) AddUserFaces(ctx context.Context, request http.AddUserFacesRequest) error {
	hasConsent, err := s.consentRepo.HasActive(ctx, request.ISU, domain.ConsentBiometric)
	if err != nil {
		return err
	}
	if !hasConsent {
		return domain.ErrBiometricConsentRequired
	}
	if request.LeftFacePhoto == nil || request.RightFacePhoto == nil || request.CenterFacePhoto == nil {
		if _, err := s.userRepo.GetFacesUpdatedAt(ctx, request.ISU); err != nil {
			return err
		}
	}

	user := domain.UserFaces{
		User: domain.User{
			ISU: request.ISU,
		},
		LeftFace:   request.LeftFacePhoto,
		RightFace:  request.RightFacePhoto,
		CenterFace: request.CenterFacePhoto,
	}

	err = user.GenerateEmbeddings(ctx)
	if err != nil {
		return err
	}

	err = s.userRepo.AddFaceEmbeddings(ctx, &user)
	if err != nil {
		return err
	}

	return nil
}

func (s *userService) GetUserRoles(ctx context.Context, isu string) ([]string, error) {
	isu = strings.TrimSpace(isu)
	if isu == "" {
		return nil, fmt.Errorf("isu is empty")
	}

	roles, err := s.userRepo.GetRoles(ctx, isu)
	if err != nil {
		return nil, err
	}

	return roles, nil
}

func (s *userService) AddUserRoles(ctx context.Context, isu string, roles []string) ([]string, error) {
	isu = strings.TrimSpace(isu)
	if isu == "" {
		return nil, fmt.Errorf("%w: ИСУ обязателен", domain.ErrInvalidInput)
	}

	normalized := make([]string, 0, len(roles))
	seen := map[string]bool{}
	for _, role := range roles {
		role = strings.ToLower(strings.TrimSpace(role))
		if role != "admin" && role != "teacher" && role != "student" {
			return nil, fmt.Errorf("%w: Неизвестная роль %q", domain.ErrInvalidInput, role)
		}
		if !seen[role] {
			normalized = append(normalized, role)
			seen[role] = true
		}
	}
	if len(normalized) == 0 {
		return nil, fmt.Errorf("%w: нужна хотя бы одна роль", domain.ErrInvalidInput)
	}

	if err := s.userRepo.AddRoles(ctx, isu, normalized); err != nil {
		return nil, err
	}

	return normalized, nil
}

const maxUsersPageLimit = 200
const maxBulkDeleteUsers = 200

func (s *userService) ListUsers(ctx context.Context, req http.ListUsersRequest) (http.ListUsersResponse, error) {
	limit := req.Limit
	if limit <= 0 {
		limit = 50
	}
	if limit > maxUsersPageLimit {
		limit = maxUsersPageLimit
	}
	offset := req.Offset
	if offset < 0 {
		offset = 0
	}

	sortBy := strings.TrimSpace(req.SortBy)
	if sortBy == "" {
		sortBy = "last_name"
	}
	if sortBy != "isu" && sortBy != "first_name" && sortBy != "last_name" {
		return http.ListUsersResponse{}, fmt.Errorf("%w: неизвестное поле сортировки %q", domain.ErrInvalidInput, sortBy)
	}

	filter := postgres.UserListFilter{
		Role:         strings.TrimSpace(req.Role),
		DepartmentID: req.DepartmentID,
		GroupCode:    strings.TrimSpace(req.GroupCode),
		Limit:        limit,
		Offset:       offset,
		SortBy:       sortBy,
		SortDesc:     req.SortDesc,
	}

	users, total, err := s.userRepo.List(ctx, filter)
	if err != nil {
		return http.ListUsersResponse{}, err
	}
	out := make([]http.UserResponse, 0, len(users))
	for _, u := range users {
		out = append(out, userResponse(u))
	}
	return http.ListUsersResponse{Users: out, Total: total, BulkDeleteLimit: maxBulkDeleteUsers}, nil
}

func (s *userService) GetUserProfile(ctx context.Context, isu string) (http.UserProfileResponse, error) {
	profile, err := s.userRepo.GetUserProfile(ctx, isu)
	if err != nil {
		return http.UserProfileResponse{}, err
	}
	return http.UserProfileResponse{
		UserResponse: userResponse(profile.User), DepartmentName: profile.DepartmentName,
	}, nil
}

func userResponse(user domain.User) http.UserResponse {
	roles := user.Roles
	if roles == nil {
		roles = []string{}
	}
	return http.UserResponse{
		ISU: user.ISU, FirstName: user.FirstName, LastName: user.LastName,
		Patronymic: user.Patronymic, GroupCode: user.GroupCode, Roles: roles,
	}
}

func (s *userService) DeleteUser(ctx context.Context, actorISU, isu string) error {
	isu = strings.TrimSpace(isu)
	if isu == "" {
		return fmt.Errorf("isu is empty")
	}
	if isu == actorISU {
		return domain.ErrDeleteOwnAccount
	}
	return s.userRepo.Delete(ctx, isu)
}

// BulkDeleteUsers deletes each ISU independently and reports which ones were
// removed and which were skipped (and why), instead of failing the whole
// batch over one bad or already-gone ISU.
func (s *userService) BulkDeleteUsers(ctx context.Context, actorISU string, isus []string) (http.BulkDeleteUsersResult, error) {
	if len(isus) > maxBulkDeleteUsers {
		return http.BulkDeleteUsersResult{}, fmt.Errorf("%w: можно удалить не больше %d пользователей за раз", domain.ErrInvalidInput, maxBulkDeleteUsers)
	}

	result := http.BulkDeleteUsersResult{
		Deleted: make([]string, 0, len(isus)),
		Skipped: make([]http.BulkUserSkipped, 0),
	}
	seen := make(map[string]bool, len(isus))
	for _, raw := range isus {
		isu := strings.TrimSpace(raw)
		if isu == "" || seen[isu] {
			continue
		}
		seen[isu] = true

		if err := s.DeleteUser(ctx, actorISU, isu); err != nil {
			var reason string
			switch {
			case errors.Is(err, domain.ErrDeleteOwnAccount), errors.Is(err, domain.ErrDeleteLastAdmin):
				reason = err.Error()
			case errors.Is(err, domain.ErrUserNotFound):
				reason = "пользователь не найден"
			case errors.Is(err, domain.ErrUserHasLectures):
				reason = "преподаватель с лекциями — переназначьте или удалите их сначала"
			default:
				slog.ErrorContext(ctx, "bulk delete user failed", "isu", isu, "error", err)
				reason = "не удалось удалить пользователя"
			}
			result.Skipped = append(result.Skipped, http.BulkUserSkipped{ISU: isu, Reason: reason})
			continue
		}
		result.Deleted = append(result.Deleted, isu)
	}
	return result, nil
}

func (s *userService) GetUserFace(ctx context.Context, isu string, slot domain.FaceSlot) ([]byte, time.Time, error) {
	isu = strings.TrimSpace(isu)
	if isu == "" {
		return nil, time.Time{}, fmt.Errorf("isu is empty")
	}
	return s.userRepo.GetFaceImage(ctx, isu, slot)
}

func (s *userService) UpdateProfile(ctx context.Context, isu string, request http.UpdateProfileRequest) (http.ProfileResponse, error) {
	isu = strings.TrimSpace(isu)
	firstName := strings.TrimSpace(request.FirstName)
	lastName := strings.TrimSpace(request.LastName)
	if isu == "" {
		return http.ProfileResponse{}, fmt.Errorf("%w: не авторизован", domain.ErrInvalidInput)
	}
	if firstName == "" || lastName == "" {
		return http.ProfileResponse{}, fmt.Errorf("%w: имя и фамилия обязательны", domain.ErrInvalidInput)
	}
	if utf8.RuneCountInString(firstName) > 125 || utf8.RuneCountInString(lastName) > 125 {
		return http.ProfileResponse{}, fmt.Errorf("%w: слишком длинное имя или фамилия", domain.ErrInvalidInput)
	}

	var patronymic *string
	replacePatronymic := request.Patronymic != nil
	if replacePatronymic {
		if err := json.Unmarshal(request.Patronymic, &patronymic); err != nil {
			return http.ProfileResponse{}, fmt.Errorf("%w: отчество должно быть строкой или null", domain.ErrInvalidInput)
		}
	}
	if patronymic != nil {
		value := strings.TrimSpace(*patronymic)
		if utf8.RuneCountInString(value) > 125 {
			return http.ProfileResponse{}, fmt.Errorf("%w: слишком длинное отчество", domain.ErrInvalidInput)
		}
		if value == "" {
			patronymic = nil
		} else {
			patronymic = &value
		}
	}
	if strings.ContainsRune(firstName, 0) || strings.ContainsRune(lastName, 0) ||
		(patronymic != nil && strings.ContainsRune(*patronymic, 0)) {
		return http.ProfileResponse{}, fmt.Errorf("%w: недопустимый символ в ФИО", domain.ErrInvalidInput)
	}

	user := domain.User{ISU: isu, FirstName: firstName, LastName: lastName, Patronymic: patronymic}
	updated, err := s.userRepo.UpdateProfile(ctx, user, replacePatronymic)
	if err != nil {
		return http.ProfileResponse{}, err
	}

	return http.ProfileResponse{
		ISU: updated.ISU, FirstName: updated.FirstName, LastName: updated.LastName, Patronymic: updated.Patronymic,
	}, nil
}

func (s *userService) GetUserFacesMeta(ctx context.Context, isu string) (http.FacesMetaResponse, error) {
	isu = strings.TrimSpace(isu)
	if isu == "" {
		return http.FacesMetaResponse{}, fmt.Errorf("isu is empty")
	}
	updatedAt, err := s.userRepo.GetFacesUpdatedAt(ctx, isu)
	if err != nil {
		if errors.Is(err, domain.ErrFaceImageNotFound) {
			return http.FacesMetaResponse{HasFaces: false}, nil
		}
		return http.FacesMetaResponse{}, err
	}
	ts := updatedAt.UTC().Format(time.RFC3339)
	return http.FacesMetaResponse{
		HasFaces:  true,
		UpdatedAt: &ts,
		Slots:     []string{string(domain.FaceSlotLeft), string(domain.FaceSlotCenter), string(domain.FaceSlotRight)},
	}, nil
}
