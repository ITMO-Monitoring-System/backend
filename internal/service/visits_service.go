package service

import (
	"context"
	"fmt"
	"monitoring_backend/internal/domain"
	"monitoring_backend/internal/http/handlers/visits"
	"monitoring_backend/internal/repository/postgres"
	"monitoring_backend/internal/ws"
	"strings"
)

type visitService struct {
	repo postgres.LectureVisitRepository
}

func NewVisitService(repo postgres.LectureVisitRepository) *visitService {
	return &visitService{repo: repo}
}

func (s *visitService) GetLectureJournal(ctx context.Context, teacherISU string, lectureID int64, runID string) (*visits.LectureJournal, error) {
	return s.repo.GetLectureJournal(ctx, teacherISU, lectureID, runID)
}

func (s *visitService) GetRunObservations(ctx context.Context, teacherISU string, lectureID int64, runID string) (*visits.RunObservations, error) {
	return s.repo.GetRunObservations(ctx, teacherISU, lectureID, runID)
}

func (v *visitService) AddUserVisitsLecture(ctx context.Context, visit domain.LectureVisit) (*ws.UserVisitsLectureResponse, error) {
	observation, err := v.repo.Add(ctx, visit)
	if err != nil {
		return nil, err
	}

	user := observation.User
	response := ws.UserVisitsLectureResponse{
		AttendanceID:    observation.AttendanceID,
		RequestID:       observation.RequestID,
		Duplicate:       observation.Duplicate,
		RejectionReason: observation.RejectionReason,
		LectureID:       visit.LectureID,
		RunID:           observation.RunID,
		ObservedAt:      observation.ObservedAt,
		LastSeenAt:      observation.LastSeenAt,
		User: ws.UserResponse{
			ISU:        user.ISU,
			Name:       user.FirstName,
			LastName:   user.LastName,
			Patronymic: user.Patronymic,
		},
		Group: user.GroupCode,
	}

	return &response, nil
}

func (s *visitService) GetVisitedSubjectsByISU(ctx context.Context, isu string) ([]domain.Subject, error) {
	isu = strings.TrimSpace(isu)
	if isu == "" {
		return nil, fmt.Errorf("isu is empty")
	}

	return s.repo.ListVisitedSubjectsByISU(ctx, isu)
}

func (s *visitService) GetStudentLecturesBySubject(ctx context.Context, isu string, subjectID int64, filter visits.GetLecturesFilter) (visits.GetStudentLecturesBySubjectResponse, error) {
	isu = strings.TrimSpace(isu)
	if isu == "" || subjectID <= 0 {
		return visits.GetStudentLecturesBySubjectResponse{}, domain.ErrInvalidInput
	}
	return s.repo.StudentPage(ctx, isu, subjectID, filter)
}

func (s *visitService) GetTeacherLecturesBySubject(ctx context.Context, teacherISU string, subjectID int64, filter visits.GetLecturesFilter) (visits.GetTeacherLecturesResponse, error) {
	teacherISU = strings.TrimSpace(teacherISU)
	if teacherISU == "" || subjectID <= 0 {
		return visits.GetTeacherLecturesResponse{}, domain.ErrInvalidInput
	}
	return s.repo.ListTeacherLecturesBySubject(ctx, teacherISU, subjectID, filter)
}

func (s *visitService) GetLectureGroups(ctx context.Context, teacherISU string, lectureID int64) (visits.GetLectureGroupsResponse, error) {
	teacherISU = strings.TrimSpace(teacherISU)
	if teacherISU == "" || lectureID <= 0 {
		return visits.GetLectureGroupsResponse{}, domain.ErrInvalidInput
	}
	return s.repo.ListLectureGroups(ctx, teacherISU, lectureID)
}

func (s *visitService) GetLectureGroupStudents(ctx context.Context, teacherISU string, lectureID int64, groupCode string, page, pageSize int) (visits.GetLectureGroupStudentsResponse, error) {
	teacherISU = strings.TrimSpace(teacherISU)
	groupCode = strings.TrimSpace(groupCode)
	if teacherISU == "" || lectureID <= 0 || groupCode == "" {
		return visits.GetLectureGroupStudentsResponse{}, domain.ErrInvalidInput
	}
	return s.repo.GroupPage(ctx, teacherISU, lectureID, groupCode, page, pageSize)
}

func (s *visitService) GetTeacherSubjects(ctx context.Context, teacherISU string) ([]visits.SubjectDTO, error) {
	teacherISU = strings.TrimSpace(teacherISU)
	if teacherISU == "" {
		return nil, fmt.Errorf("teacher isu is empty")
	}
	return s.repo.ListTeacherSubjects(ctx, teacherISU)
}

func (s *visitService) GetTeacherReport(ctx context.Context, teacherISU string, subjectID int64, filter visits.TeacherReportFilter) (visits.TeacherReport, error) {
	return s.repo.GetTeacherReport(ctx, teacherISU, subjectID, filter)
}
