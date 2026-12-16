package postgres

import (
	"context"
	"time"

	"monitoring_backend/internal/domain"
)

type DepartmentRepository interface {
	GetByID(ctx context.Context, id int64) (domain.Department, error)
	GetByCode(ctx context.Context, code string) (domain.Department, error)
	List(ctx context.Context, limit, offset int) (*domain.Departments, error)
	Create(ctx context.Context, d domain.Department) (domain.Department, error)
	Update(ctx context.Context, d domain.Department) (domain.Department, error)
	Delete(ctx context.Context, id int64) error
}

type GroupRepository interface {
	Update(ctx context.Context, currentCode string, group domain.Group, expectedRevision int64) (domain.Group, error)
	GetByCode(ctx context.Context, code string) (domain.Group, error)
	ListByDepartment(ctx context.Context, departmentID int64) ([]domain.Group, error)
	Create(ctx context.Context, g domain.Group) (domain.Group, error)
	CreateMany(ctx context.Context, departmentID int64, codes []string) ([]domain.Group, error)
	Delete(ctx context.Context, code string) error
}

type StudentGroupRepository interface {
	SetUserGroup(ctx context.Context, userID, groupCode string) error
	GetUserGroup(ctx context.Context, userID string) (domain.StudentGroup, error)
	RemoveUserGroup(ctx context.Context, userID string) error
	ListUsersByGroup(ctx context.Context, groupCode string) ([]string, error)
}

type SubjectRepository interface {
	Create(ctx context.Context, s domain.Subject) error
	GetByID(ctx context.Context, id int64) (domain.Subject, error)
	GetByName(ctx context.Context, name string) (domain.Subject, error)
	List(ctx context.Context, limit, offset int) ([]domain.Subject, error)
	Update(ctx context.Context, id int64, name string) (domain.Subject, error)
	Delete(ctx context.Context, id int64) error
}

type LectureRepository interface {
	InterruptRun(context.Context, int64, string) error
	ListMonitoredRuns(context.Context) ([]domain.LectureRun, error)
	SetRunFinished(context.Context, int64, string, bool) error
	StartDrainRun(context.Context, int64, string, string) (bool, error)
	FinishDrainRun(context.Context, int64, string, string, bool) error
	DrainRunStatus(context.Context, int64, string) (bool, bool, error)
	MarkDrainCleanup(context.Context, int64, string) error
	ActiveDrainRun(context.Context, int64) (string, error)
	CurrentDrain(context.Context, int64) (domain.DrainSnapshot, error)
	RequestDrain(context.Context, int64, string) error
	HasCommittedObservation(context.Context, int64, string, string) (bool, error)
	ObservationOutcome(context.Context, int64, string, string) (domain.ObservationOutcome, error)
	SaveSchedule(context.Context, domain.LectureSchedule) (domain.LectureCatalogItem, error)
	DeleteOwned(ctx context.Context, id int64, teacherID string) error
	GetCatalogItem(context.Context, int64) (domain.LectureCatalogItem, error)
	ListCatalogByTeacher(ctx context.Context, teacherID string, from, to *domain.LectureCatalogBound) ([]domain.LectureCatalogItem, error)
	ListCatalogBySubject(ctx context.Context, subjectID int64, from, to time.Time) ([]domain.LectureCatalogItem, error)
	ListCatalogByGroup(ctx context.Context, groupCode string, from, to time.Time) ([]domain.LectureCatalogItem, error)
	Create(ctx context.Context, l domain.Lecture) (int64, error)
	GetByID(ctx context.Context, id int64) (domain.Lecture, error)
	ListByTeacher(ctx context.Context, teacherID string, from, to time.Time) ([]domain.Lecture, error)
	ListBySubject(ctx context.Context, subjectID int64, from, to time.Time) ([]domain.Lecture, error)
}

type LectureGroupRepository interface {
	AddGroup(ctx context.Context, lectureID int64, groupCode string) error
	RemoveGroup(ctx context.Context, lectureID int64, groupCode string) error
	ListGroups(ctx context.Context, lectureID int64) ([]string, error)
	ListLecturesByGroup(ctx context.Context, groupCode string, from, to time.Time) ([]domain.Lecture, error)
}

type PracticeRepository interface {
	Create(ctx context.Context, p domain.Practice) error
	GetByID(ctx context.Context, id int64) (domain.Practice, error)
	ListByTeacher(ctx context.Context, teacherID string, from, to time.Time) ([]domain.Practice, error)
	ListBySubject(ctx context.Context, subjectID int64, from, to time.Time) ([]domain.Practice, error)
}

type PracticeGroupRepository interface {
	AddGroup(ctx context.Context, practiceID int64, groupCode string) error
	RemoveGroup(ctx context.Context, practiceID int64, groupCode string) error
	ListGroups(ctx context.Context, practiceID int64) ([]string, error)
	ListPracticesByGroup(ctx context.Context, groupCode string, from, to time.Time) ([]domain.Practice, error)
}
