package lecture

import (
	"time"

	"monitoring_backend/internal/domain"
)

type CreateLectureRequest struct {
	Date             time.Time `json:"date" validate:"required"`
	SubjectID        int64     `json:"subject_id" validate:"required,gt=0"`
	TeacherID        string    `json:"-"`
	GroupIDs         []string  `json:"group_ids" validate:"required,min=1"`
	DurationMinutes  *int      `json:"duration_minutes,omitempty"`
	Room             *string   `json:"room,omitempty"`
	Camera           *string   `json:"camera,omitempty"`
	ExpectedRevision *int64    `json:"expected_revision,omitempty"` // Revision from the last read, used on update.
}

type GetLectureByIDRequest struct {
	ID int64 `validate:"required,gt=0"`
}

type ListLecturesByTeacherRequest struct {
	TeacherID string `validate:"required"`
	From      *domain.LectureCatalogBound
	To        *domain.LectureCatalogBound
}

type ListLecturesBySubjectRequest struct {
	SubjectID int64     `validate:"required,gt=0"`
	From      time.Time `validate:"required"`
	To        time.Time `validate:"required"`
}

type ListLecturesByGroupRequest struct {
	GroupCode string    `validate:"required"`
	From      time.Time `validate:"required"`
	To        time.Time `validate:"required"`
}

type LectureResponse struct {
	ID              int64     `json:"id"`
	Date            time.Time `json:"date"`
	SubjectID       int64     `json:"subject_id"`
	TeacherID       string    `json:"teacher_id"`
	GroupIDs        []string  `json:"group_ids"`
	SubjectName     string    `json:"subject_name"`
	DepartmentIDs   []int64   `json:"department_ids"`
	DepartmentCodes []string  `json:"department_codes"`
	Status          string    `json:"status"`
	DurationMinutes int       `json:"duration_minutes"`
	TimeZone        string    `json:"time_zone"`
	Room            string    `json:"room"`
	Camera          string    `json:"camera"`
	HasAttendance   bool      `json:"has_attendance"`
	Revision        int64     `json:"revision"`
}

type LectureListItemResponse = LectureResponse
