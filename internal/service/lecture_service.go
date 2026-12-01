package service

import (
	"context"
	"fmt"
	"strings"
	"unicode/utf8"

	"monitoring_backend/internal/domain"
	lectdto "monitoring_backend/internal/http/handlers/lecture"
	"monitoring_backend/internal/repository/postgres"
)

type LectureService struct {
	repo postgres.LectureRepository
}

func NewLectureService(repo postgres.LectureRepository) *LectureService {
	return &LectureService{repo: repo}
}

func (s *LectureService) Create(ctx context.Context, req lectdto.CreateLectureRequest) (lectdto.LectureResponse, error) {
	return s.save(ctx, 0, req)
}

func (s *LectureService) Update(ctx context.Context, id int64, req lectdto.CreateLectureRequest) (lectdto.LectureResponse, error) {
	return s.save(ctx, id, req)
}

func (s *LectureService) save(ctx context.Context, id int64, req lectdto.CreateLectureRequest) (lectdto.LectureResponse, error) {
	var result lectdto.LectureResponse
	if req.TeacherID == "" || req.SubjectID <= 0 || req.Date.IsZero() {
		return result, fmt.Errorf("%w: укажите преподавателя, предмет и дату начала", domain.ErrInvalidInput)
	}
	groups := uniqueStrings(req.GroupIDs)
	if len(groups) == 0 {
		return result, fmt.Errorf("%w: выберите хотя бы одну группу", domain.ErrInvalidInput)
	}
	for _, group := range groups {
		if utf8.RuneCountInString(group) > 25 {
			return result, fmt.Errorf("%w: некорректный код группы", domain.ErrInvalidInput)
		}
	}
	if req.DurationMinutes != nil && (*req.DurationMinutes < 1 || *req.DurationMinutes > domain.MaxLectureDurationMinutes) {
		return result, fmt.Errorf("%w: длительность должна быть от 1 до %d минут", domain.ErrInvalidInput, domain.MaxLectureDurationMinutes)
	}
	schedule := domain.LectureSchedule{
		Lecture:          domain.Lecture{ID: id, Date: req.Date, SubjectID: req.SubjectID, TeacherID: req.TeacherID},
		GroupIDs:         groups,
		DurationMinutes:  req.DurationMinutes,
		ExpectedRevision: req.ExpectedRevision,
	}
	if req.Room != nil {
		room := strings.Join(strings.Fields(*req.Room), " ")
		if utf8.RuneCountInString(room) > 120 {
			return result, fmt.Errorf("%w: аудитория должна содержать не более 120 символов", domain.ErrInvalidInput)
		}
		schedule.Room = &room
	}
	if req.Camera != nil {
		camera := strings.TrimSpace(*req.Camera)
		if utf8.RuneCountInString(camera) > 120 {
			return result, fmt.Errorf("%w: название камеры должно содержать не более 120 символов", domain.ErrInvalidInput)
		}
		schedule.Camera = &camera
	}
	item, err := s.repo.SaveSchedule(ctx, schedule)
	return lectdto.LectureResponse(item), err
}

func (s *LectureService) Delete(ctx context.Context, id int64, teacherID string) error {
	return s.repo.DeleteOwned(ctx, id, teacherID)
}

func (s *LectureService) GetByID(ctx context.Context, req lectdto.GetLectureByIDRequest) (lectdto.LectureResponse, error) {
	item, err := s.repo.GetCatalogItem(ctx, req.ID)
	return lectdto.LectureResponse(item), err
}

func (s *LectureService) ListByTeacher(ctx context.Context, req lectdto.ListLecturesByTeacherRequest) ([]lectdto.LectureListItemResponse, error) {
	return lectureResponses(s.repo.ListCatalogByTeacher(ctx, req.TeacherID, req.From, req.To))
}

func (s *LectureService) ListBySubject(ctx context.Context, req lectdto.ListLecturesBySubjectRequest) ([]lectdto.LectureListItemResponse, error) {
	return lectureResponses(s.repo.ListCatalogBySubject(ctx, req.SubjectID, req.From, req.To))
}

func (s *LectureService) ListByGroup(ctx context.Context, req lectdto.ListLecturesByGroupRequest) ([]lectdto.LectureListItemResponse, error) {
	return lectureResponses(s.repo.ListCatalogByGroup(ctx, req.GroupCode, req.From, req.To))
}

func lectureResponses(items []domain.LectureCatalogItem, err error) ([]lectdto.LectureListItemResponse, error) {
	if err != nil {
		return nil, err
	}
	responses := make([]lectdto.LectureListItemResponse, len(items))
	for i, item := range items {
		responses[i] = lectdto.LectureResponse(item)
	}
	return responses, nil
}

func uniqueStrings(in []string) []string {
	seen := make(map[string]struct{}, len(in))
	out := make([]string, 0, len(in))
	for _, s := range in {
		if s == "" {
			continue
		}
		if _, ok := seen[s]; ok {
			continue
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	return out
}
