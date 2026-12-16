package postgres

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"monitoring_backend/internal/domain"
	"monitoring_backend/internal/http/handlers/visits"
)

const maxTeacherReportRows = 50000

// Determine the report defaults from the same clock that bounds active runs.
// A date-only end includes that day, so the first of 90 days is 89 days earlier.
func reportPeriod(f visits.TeacherReportFilter, now time.Time) visits.GetLecturesFilter {
	if f.DateTo.IsZero() {
		f.DateTo = now
	}
	if f.DateFrom.IsZero() {
		f.DateFrom = f.DateTo.AddDate(0, 0, -90)
		if f.ToDay {
			f.DateFrom = f.DateTo.AddDate(0, 0, -89)
			f.FromDay = true
		}
	}
	return visits.GetLecturesFilter{DateFrom: &f.DateFrom, DateTo: &f.DateTo, FromDay: f.FromDay, ToDay: f.ToDay}
}

func (r *lectureVisitsRepository) validatePeriod(f visits.GetLecturesFilter, report bool) error {
	if f.DateFrom == nil || f.DateTo == nil {
		return nil
	}
	from, end := *f.DateFrom, *f.DateTo
	if f.ToDay {
		end = end.AddDate(0, 0, 1)
	}
	// In a mixed range only the validation needs a reference zone. Filtering
	// below still applies the date label in each room's own time zone.
	if f.FromDay != f.ToDay {
		site, err := time.LoadLocation(r.zones.Zone(""))
		if err != nil {
			return err
		}
		if f.FromDay {
			from = time.Date(from.Year(), from.Month(), from.Day(), 0, 0, 0, 0, site)
		} else {
			from = from.In(site)
			end = time.Date(end.Year(), end.Month(), end.Day(), 0, 0, 0, 0, site)
		}
	}
	if !end.After(from) {
		return fmt.Errorf("%w: неверный порядок дат", domain.ErrInvalidInput)
	}
	if report && end.After(from.AddDate(0, 0, 366)) {
		return fmt.Errorf("%w: выберите период до 366 дней", domain.ErrInvalidInput)
	}
	return nil
}

// Both page counts and rows use this predicate. Only the scheduled instant
// participates in calendar filtering, not the times of individual detections.
func (r *lectureVisitsRepository) period(f visits.GetLecturesFilter) (string, pgx.NamedArgs) {
	const localDay = `timezone(` + lectureZoneSQL + `,l.date)::date`
	args := zoneArgs(r.zones)
	predicate := ""
	if f.DateFrom != nil {
		args["from"] = *f.DateFrom
		if f.FromDay {
			predicate += " AND " + localDay + " >= @from::date"
		} else {
			predicate += " AND l.date >= @from"
		}
	}
	if f.DateTo != nil {
		args["to"] = *f.DateTo
		if f.ToDay {
			predicate += " AND " + localDay + " <= @to::date"
		} else {
			predicate += " AND l.date < @to"
		}
	}
	return predicate, args
}

func readSnapshot(ctx context.Context, tx pgx.Tx, gap int) (visits.Snapshot, error) {
	snapshot := visits.Snapshot{GapSeconds: gap}
	err := tx.QueryRow(ctx, `SELECT transaction_timestamp()`).Scan(&snapshot.ServerNow)
	return snapshot, err
}

func (r *lectureVisitsRepository) GetTeacherReport(ctx context.Context, teacherISU string, subjectID int64, f visits.TeacherReportFilter) (visits.TeacherReport, error) {
	out := visits.TeacherReport{Lectures: []visits.ReportLecture{}, Items: []visits.AttendanceRow{}}
	tx, err := r.db.BeginTx(ctx, attendanceTx)
	if err != nil {
		return out, err
	}
	defer tx.Rollback(ctx)
	if f.GapSeconds == 0 {
		f.GapSeconds = visits.DefaultGapSeconds
	}
	out.Snapshot, err = readSnapshot(ctx, tx, f.GapSeconds)
	if err != nil {
		return out, err
	}
	out.CustomGap = f.GapSeconds != visits.DefaultGapSeconds
	period := reportPeriod(f, out.ServerNow)
	if err := r.validatePeriod(period, true); err != nil {
		return out, err
	}
	predicate, args := r.period(period)
	args["teacher"], args["subject"], args["now"] = teacherISU, subjectID, out.ServerNow
	rows, err := tx.Query(ctx, `SELECT l.id,l.date,l.duration_minutes,l.room,
        ARRAY(SELECT lg.group_id FROM universities_data.lectures_groups lg
              WHERE lg.lecture_id = l.id ORDER BY lg.group_id)
        FROM universities_data.lectures l
        WHERE l.teacher_id = @teacher AND l.subject_id = @subject
        AND (l.date <= @now OR EXISTS (SELECT 1 FROM universities_data.lecture_runs r WHERE r.lecture_id=l.id))
        `+predicate+` ORDER BY l.date,l.id`, args)
	if err != nil {
		return out, err
	}
	var ids []int64
	for rows.Next() {
		var l visits.ReportLecture
		var room string
		if err := rows.Scan(&l.LectureID, &l.Date, &l.DurationMinutes, &room, &l.Groups); err != nil {
			rows.Close()
			return out, err
		}
		l.TimeZone = r.zones.Zone(room)
		ids = append(ids, l.LectureID)
		out.Lectures = append(out.Lectures, l)
	}
	if err := rows.Err(); err != nil {
		return out, err
	}
	if len(ids) > 0 {
		facts, err := loadAssessments(ctx, tx, ids, nil, out.ServerNow)
		if err != nil {
			return out, err
		}
		for i := range out.Lectures {
			l := &out.Lectures[i]
			l.TeacherAssessment = facts[l.LectureID].forLecture(l.DurationMinutes, l.TimeZone)
		}
		limit := maxTeacherReportRows + 1
		out.Items, err = attendanceRows(ctx, tx, ids, nil, out.Snapshot, nil, &limit, 0)
		if err != nil {
			return visits.TeacherReport{}, err
		}
		if len(out.Items) > maxTeacherReportRows {
			return visits.TeacherReport{}, domain.ErrReportTooLarge
		}
	}
	return out, tx.Commit(ctx)
}

func (f lectureFacts) forLecture(duration int, zone string) visits.TeacherAssessment {
	f.DurationMinutes = duration
	f.TimeZone = zone
	return f.TeacherAssessment
}
