package postgres

import (
	"context"
	"monitoring_backend/internal/http/handlers/visits"
	"time"

	"monitoring_backend/internal/domain"
)

type LectureVisitRepository interface {
	GetLectureJournal(ctx context.Context, teacherISU string, lectureID int64, runID string) (*visits.LectureJournal, error)
	GetRunObservations(ctx context.Context, teacherISU string, lectureID int64, runID string) (*visits.RunObservations, error)
	GetTeacherReport(ctx context.Context, teacherISU string, subjectID int64, filter visits.TeacherReportFilter) (visits.TeacherReport, error)
	Add(ctx context.Context, v domain.LectureVisit) (*domain.RecordedObservation, error)
	Exists(ctx context.Context, lectureID int64, userID string) (bool, error)
	ListByLecture(ctx context.Context, lectureID int64) ([]domain.LectureVisit, error)
	ListByUser(ctx context.Context, userID string, from, to time.Time) ([]domain.LectureVisit, error)

	ListVisitedSubjectsByISU(ctx context.Context, isu string) ([]domain.Subject, error)
	StudentPage(context.Context, string, int64, visits.GetLecturesFilter) (visits.GetStudentLecturesBySubjectResponse, error)
	ListTeacherLecturesBySubject(context.Context, string, int64, visits.GetLecturesFilter) (visits.GetTeacherLecturesResponse, error)
	ListLectureGroups(context.Context, string, int64) (visits.GetLectureGroupsResponse, error)
	GroupPage(context.Context, string, int64, string, int, int) (visits.GetLectureGroupStudentsResponse, error)
	ListTeacherSubjects(ctx context.Context, teacherISU string) ([]visits.SubjectDTO, error)
}

type PracticeVisitRepository interface {
	Add(ctx context.Context, v domain.PracticeVisit) error
	Exists(ctx context.Context, practiceID int64, userID string) (bool, error)
	ListByPractice(ctx context.Context, practiceID int64) ([]domain.PracticeVisit, error)
	ListByUser(ctx context.Context, userID string, from, to time.Time) ([]domain.PracticeVisit, error)
}
