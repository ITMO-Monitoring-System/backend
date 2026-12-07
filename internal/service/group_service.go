package service

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"monitoring_backend/internal/domain"
	groupdto "monitoring_backend/internal/http/handlers/group"
	postgres "monitoring_backend/internal/repository/postgres"
)

type GroupService struct {
	repo postgres.GroupRepository
}

func NewGroupService(repo postgres.GroupRepository) *GroupService {
	return &GroupService{repo: repo}
}

func (s *GroupService) GetByCode(ctx context.Context, req groupdto.GetGroupByCodeRequest) (groupdto.GroupResponse, error) {
	g, err := s.repo.GetByCode(ctx, req.Code)
	if err != nil {
		return groupdto.GroupResponse{}, err
	}
	return mapGroup(g), nil
}

func (s *GroupService) ListByDepartment(ctx context.Context, req groupdto.ListGroupsByDepartmentRequest) ([]groupdto.GroupResponse, error) {
	gs, err := s.repo.ListByDepartment(ctx, req.DepartmentID)
	if err != nil {
		return nil, err
	}
	// The DB gives a plain lexicographic ORDER BY; re-sort "naturally" here so
	// group codes with a different number of digits (M9 vs M10) line up as a
	// human would expect, which the frontend table then just renders as-is.
	sort.SliceStable(gs, func(i, j int) bool {
		return domain.CompareGroupCodes(gs[i].Code, gs[j].Code) < 0
	})
	out := make([]groupdto.GroupResponse, 0, len(gs))
	for _, g := range gs {
		out = append(out, mapGroup(g))
	}
	return out, nil
}

func (s *GroupService) Create(ctx context.Context, req groupdto.CreateGroupRequest) (groupdto.GroupResponse, error) {
	g := domain.Group{Code: req.Code, DepartmentID: req.DepartmentID}
	created, err := s.repo.Create(ctx, g)
	if err != nil {
		return groupdto.GroupResponse{}, err
	}
	return mapGroup(created), nil
}

const maxBulkGroupCodes = 100
const maxGroupCodeLength = 25

func (s *GroupService) BulkCreate(ctx context.Context, req groupdto.BulkCreateGroupsRequest) (groupdto.BulkCreateGroupsResult, error) {
	if req.DepartmentID <= 0 {
		return groupdto.BulkCreateGroupsResult{}, fmt.Errorf("%w: выберите направление", domain.ErrInvalidInput)
	}
	if len(req.Codes) > maxBulkGroupCodes {
		return groupdto.BulkCreateGroupsResult{}, fmt.Errorf("%w: можно отправить не больше %d кодов за раз", domain.ErrInvalidInput, maxBulkGroupCodes)
	}

	result := groupdto.BulkCreateGroupsResult{
		Created: make([]groupdto.GroupResponse, 0),
		Skipped: make([]groupdto.BulkGroupSkipped, 0),
	}
	codes := make([]string, 0, len(req.Codes))
	seen := make(map[string]bool, len(req.Codes))
	for _, raw := range req.Codes {
		code := strings.TrimSpace(raw)
		reason := groupCodeProblem(code)
		if reason != "" {
			result.Skipped = append(result.Skipped, groupdto.BulkGroupSkipped{Code: code, Reason: reason})
		} else if seen[code] {
			result.Skipped = append(result.Skipped, groupdto.BulkGroupSkipped{Code: code, Reason: "Дублируется в списке"})
		} else {
			seen[code] = true
			codes = append(codes, code)
		}
	}
	if len(codes) == 0 {
		return groupdto.BulkCreateGroupsResult{}, fmt.Errorf("%w: добавьте хотя бы один допустимый код группы", domain.ErrInvalidInput)
	}

	created, err := s.repo.CreateMany(ctx, req.DepartmentID, codes)
	if err != nil {
		return groupdto.BulkCreateGroupsResult{}, err
	}

	createdByCode := make(map[string]domain.Group, len(created))
	for _, group := range created {
		createdByCode[group.Code] = group
	}
	for _, code := range codes {
		if group, ok := createdByCode[code]; ok {
			result.Created = append(result.Created, mapGroup(group))
		} else {
			result.Skipped = append(result.Skipped, groupdto.BulkGroupSkipped{Code: code, Reason: "Группа с таким кодом уже существует"})
		}
	}
	return result, nil
}

func groupCodeProblem(code string) string {
	switch {
	case code == "":
		return "Пустой код"
	case utf8.RuneCountInString(code) > maxGroupCodeLength:
		return "Код длиннее 25 символов"
	case code == "." || code == ".." || strings.ContainsAny(code, "/\\") || strings.ContainsFunc(code, unicode.IsControl):
		return "Код содержит недопустимые символы"
	default:
		return ""
	}
}

func (s *GroupService) Delete(ctx context.Context, code string) error {
	return s.repo.Delete(ctx, code)
}

func (s *GroupService) Update(ctx context.Context, currentCode string, req groupdto.UpdateGroupRequest) (groupdto.GroupResponse, error) {
	if req.ExpectedRevision <= 0 {
		return groupdto.GroupResponse{}, fmt.Errorf("%w: обновите список и снова откройте группу", domain.ErrInvalidInput)
	}
	if req.DepartmentID <= 0 {
		return groupdto.GroupResponse{}, fmt.Errorf("%w: выберите направление", domain.ErrInvalidInput)
	}
	// An unchanged code can belong to a group created before code validation was added.
	if req.Code != currentCode {
		req.Code = strings.TrimSpace(req.Code)
		if reason := groupCodeProblem(req.Code); reason != "" {
			return groupdto.GroupResponse{}, fmt.Errorf("%w: %s", domain.ErrInvalidInput, reason)
		}
	}
	updated, err := s.repo.Update(ctx, currentCode, domain.Group{Code: req.Code, DepartmentID: req.DepartmentID}, req.ExpectedRevision)
	if err != nil {
		return groupdto.GroupResponse{}, err
	}
	return mapGroup(updated), nil
}

func mapGroup(g domain.Group) groupdto.GroupResponse {
	return groupdto.GroupResponse{
		Code:         g.Code,
		DepartmentID: g.DepartmentID,
		StudentCount: g.StudentCount,
		Revision:     g.Revision,
	}
}
