package postgres

import (
	"context"
	"monitoring_backend/internal/domain"
	"time"
)

// UserListFilter narrows and orders a ListUsers page. SortBy is validated by
// the caller against a fixed whitelist before reaching the repository.
type UserListFilter struct {
	Role         string
	DepartmentID *int64
	GroupCode    string
	Limit        int
	Offset       int
	SortBy       string
	SortDesc     bool
}

type UserRepository interface {
	Create(ctx context.Context, user *domain.User) error
	CreateWithAccess(ctx context.Context, user domain.User, passwordHash string, departmentID *int64) error
	GetByISU(ctx context.Context, isu string) (*domain.User, error)
	GetUserProfile(ctx context.Context, isu string) (domain.UserProfile, error)
	List(ctx context.Context, filter UserListFilter) ([]domain.User, int, error)
	UpdateProfile(ctx context.Context, user domain.User, replacePatronymic bool) (domain.User, error)
	Delete(ctx context.Context, isu string) error
	SetPassword(ctx context.Context, isu, password string) error
	UpdatePassword(ctx context.Context, isu, oldHash, newHash string) error
	GetUserPassword(ctx context.Context, isu string) (string, error)

	AddFaceEmbeddings(ctx context.Context, userFaces *domain.UserFaces) error
	HasFaceImages(ctx context.Context, isu string) (bool, error)
	DeleteFaceImages(ctx context.Context, isu string) error
	GetFaceImage(ctx context.Context, isu string, slot domain.FaceSlot) ([]byte, time.Time, error)
	GetFacesUpdatedAt(ctx context.Context, isu string) (time.Time, error)

	AddRole(ctx context.Context, isu, role string) error
	AddRoles(ctx context.Context, isu string, roles []string) error
	GetRoles(ctx context.Context, isu string) ([]string, error)
}

type ConsentRepository interface {
	Record(ctx context.Context, c domain.Consent) error
	HasActive(ctx context.Context, isu, consentType string) (bool, error)
	Revoke(ctx context.Context, isu, consentType string) error
	ListByISU(ctx context.Context, isu string) ([]domain.Consent, error)
}

// type FaceImagesRepository interface {
// 	Upsert(ctx context.Context, img domain.FaceImages) error
// 	GetByStudentID(ctx context.Context, studentID string) (domain.FaceImages, error)
// 	Delete(ctx context.Context, studentID string) error
// }
