package postgres

import (
	"context"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"monitoring_backend/internal/domain"
	"monitoring_backend/internal/http/handlers/visits"
)

type lecturePageRow struct {
	id         int64
	date       time.Time
	teacher    string
	assessment visits.TeacherAssessment
}

type lecturePage struct {
	visits.PageMeta
	visits.Snapshot
	ids  []int64
	rows []lecturePageRow
}

func (r *lectureVisitsRepository) lecturePage(ctx context.Context, tx pgx.Tx, isu string, subjectID int64, f visits.GetLecturesFilter, student bool) (lecturePage, error) {
	page := lecturePage{PageMeta: visits.PageMeta{Page: f.Page, PageSize: f.PageSize}}
	if err := r.validatePeriod(f, false); err != nil {
		return page, err
	}
	snapshot, err := readSnapshot(ctx, tx, visits.DefaultGapSeconds)
	if err != nil {
		return page, err
	}
	page.Snapshot = snapshot
	predicate, args := r.period(f)
	args["subject"], args["isu"] = subjectID, isu
	source := ` FROM universities_data.lectures l WHERE l.subject_id=@subject ` + predicate
	if student {
		source += ` AND EXISTS (SELECT 1 FROM visits.lecture_observation_history h
              WHERE h.lecture_id=l.id AND h.user_id=@isu)`
	} else {
		source += ` AND l.teacher_id=@isu`
	}
	if err := tx.QueryRow(ctx, "SELECT COUNT(*)"+source, args).Scan(&page.Total); err != nil {
		return page, err
	}
	order := " DESC"
	if f.Order == "asc" {
		order = " ASC"
	}
	args["limit"], args["offset"] = f.PageSize, (f.Page-1)*f.PageSize
	rows, err := tx.Query(ctx, `SELECT l.id,l.date,l.teacher_id,l.duration_minutes,l.room`+source+
		" ORDER BY l.date"+order+",l.id"+order+" LIMIT @limit OFFSET @offset", args)
	if err != nil {
		return page, err
	}
	for rows.Next() {
		var l lecturePageRow
		var room string
		if err := rows.Scan(&l.id, &l.date, &l.teacher, &l.assessment.DurationMinutes, &room); err != nil {
			rows.Close()
			return page, err
		}
		l.assessment.TimeZone = r.zones.Zone(room)
		page.ids = append(page.ids, l.id)
		page.rows = append(page.rows, l)
	}
	if err := rows.Err(); err != nil {
		return page, err
	}
	if len(page.ids) == 0 {
		return page, nil
	}
	facts, err := loadAssessments(ctx, tx, page.ids, nil, page.ServerNow)
	if err != nil {
		return page, err
	}
	for i := range page.rows {
		l := &page.rows[i]
		l.assessment = facts[l.id].forLecture(l.assessment.DurationMinutes, l.assessment.TimeZone)
	}
	return page, nil
}

func (r *lectureVisitsRepository) StudentPage(ctx context.Context, isu string, subjectID int64, f visits.GetLecturesFilter) (visits.GetStudentLecturesBySubjectResponse, error) {
	out := visits.GetStudentLecturesBySubjectResponse{ISU: isu, SubjectID: subjectID, Items: []visits.LectureAttendanceItem{}}
	tx, err := r.db.BeginTx(ctx, attendanceTx)
	if err != nil {
		return out, err
	}
	defer tx.Rollback(ctx)
	p, err := r.lecturePage(ctx, tx, isu, subjectID, f, true)
	if err != nil {
		return out, err
	}
	out.Snapshot, out.Meta = p.Snapshot, p.PageMeta
	if len(p.ids) > 0 {
		marks, err := studentMeasurements(ctx, tx, p.ids, p.Snapshot, isu)
		if err != nil {
			return out, err
		}
		for _, l := range p.rows {
			out.Items = append(out.Items, visits.LectureAttendanceItem{LectureID: l.id, Date: l.date.UTC(), TeacherISU: l.teacher,
				LectureAssessment: l.assessment.LectureAssessment, Measurements: marks[l.id]})
		}
	}
	return out, tx.Commit(ctx)
}

func (r *lectureVisitsRepository) ListTeacherLecturesBySubject(ctx context.Context, isu string, subjectID int64, f visits.GetLecturesFilter) (visits.GetTeacherLecturesResponse, error) {
	out := visits.GetTeacherLecturesResponse{TeacherISU: isu, SubjectID: subjectID, Items: []visits.TeacherLectureItem{}}
	tx, err := r.db.BeginTx(ctx, attendanceTx)
	if err != nil {
		return out, err
	}
	defer tx.Rollback(ctx)
	p, err := r.lecturePage(ctx, tx, isu, subjectID, f, false)
	if err != nil {
		return out, err
	}
	out.Snapshot, out.Meta = p.Snapshot, p.PageMeta
	for _, l := range p.rows {
		out.Items = append(out.Items, visits.TeacherLectureItem{LectureID: l.id, Date: l.date.UTC(), TeacherAssessment: l.assessment})
	}
	return out, tx.Commit(ctx)
}

func (r *lectureVisitsRepository) ListLectureGroups(ctx context.Context, isu string, id int64) (visits.GetLectureGroupsResponse, error) {
	out := visits.GetLectureGroupsResponse{LectureID: id, Groups: []visits.GroupItem{}}
	tx, err := r.db.BeginTx(ctx, attendanceTx)
	if err != nil {
		return out, err
	}
	defer tx.Rollback(ctx)
	j, err := r.ownedLecture(ctx, tx, isu, id, nil)
	if err != nil {
		return out, err
	}
	out.TeacherAssessment, out.Snapshot = j.TeacherAssessment, j.Snapshot
	for _, code := range j.Groups {
		out.Groups = append(out.Groups, visits.GroupItem{GroupCode: code})
	}
	return out, tx.Commit(ctx)
}

func (r *lectureVisitsRepository) GroupPage(ctx context.Context, isu string, id int64, code string, page, pageSize int) (visits.GetLectureGroupStudentsResponse, error) {
	out := visits.GetLectureGroupStudentsResponse{LectureID: id, GroupCode: code, Items: []visits.StudentOnLectureItem{}, Meta: visits.PageMeta{Page: page, PageSize: pageSize}}
	tx, err := r.db.BeginTx(ctx, attendanceTx)
	if err != nil {
		return out, err
	}
	defer tx.Rollback(ctx)
	j, err := r.ownedLecture(ctx, tx, isu, id, nil)
	if err != nil {
		return out, err
	}
	if !slices.Contains(j.Groups, code) {
		return out, domain.ErrLectureNotFound
	}
	out.TeacherAssessment, out.Snapshot = j.TeacherAssessment, j.Snapshot
	if err := tx.QueryRow(ctx, `SELECT COUNT(*) FROM universities_data.students_groups WHERE group_code=$1`, code).Scan(&out.Meta.Total); err != nil {
		return out, err
	}
	rows, err := attendanceRows(ctx, tx, []int64{id}, nil, out.Snapshot, &code, &pageSize, (page-1)*pageSize)
	if err != nil {
		return out, err
	}
	for _, u := range rows {
		out.Items = append(out.Items, visits.StudentOnLectureItem{ISU: u.ISU, FirstName: u.FirstName, LastName: u.LastName, Patronymic: u.Patronymic, Measurements: u.Measurements})
	}
	return out, tx.Commit(ctx)
}

// Retain the old repository entry points. A caller-supplied gap cannot override
// the student or group policy.
func (r *lectureVisitsRepository) ListStudentLecturesBySubject(ctx context.Context, isu string, subjectID int64, f visits.GetLecturesFilter) ([]visits.LectureAttendanceItem, int, error) {
	p, err := r.StudentPage(ctx, isu, subjectID, f)
	return p.Items, p.Meta.Total, err
}

func (r *lectureVisitsRepository) ListLectureGroupStudents(ctx context.Context, isu string, id int64, code string, page, size, _ int) ([]visits.StudentOnLectureItem, int, error) {
	p, err := r.GroupPage(ctx, isu, id, code, page, size)
	return p.Items, p.Meta.Total, err
}
