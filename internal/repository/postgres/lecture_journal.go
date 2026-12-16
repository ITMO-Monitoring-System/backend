package postgres

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"monitoring_backend/internal/http/handlers/visits"
)

var attendanceTx = pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}

// Journal and legacy group requests share the same ownership check and metadata.
// A nil selection always means the whole lecture, never the latest run.
func (r *lectureVisitsRepository) ownedLecture(ctx context.Context, tx pgx.Tx, teacherISU string, lectureID int64, selected *string) (visits.LectureJournal, error) {
	out := visits.LectureJournal{LectureID: lectureID, Scope: "lecture"}
	out.GapSeconds = visits.DefaultGapSeconds
	var room string
	var startedAt *time.Time
	var run visits.JournalRun
	err := tx.QueryRow(ctx, `
        SELECT l.subject_id, s.name, l.date, l.duration_minutes, l.room, transaction_timestamp(),
            ARRAY(SELECT lg.group_id FROM universities_data.lectures_groups lg
                  WHERE lg.lecture_id = l.id ORDER BY lg.group_id),
            (SELECT COUNT(*) FROM universities_data.lecture_runs WHERE lecture_id = l.id),
            r.started_at, r.drain_requested_at,
            CASE WHEN r.interrupted AND r.interrupted_at > r.started_at THEN r.interrupted_at END
        FROM universities_data.lectures l
        JOIN universities_data.subjects s ON s.id = l.subject_id
        LEFT JOIN universities_data.lecture_runs r ON r.lecture_id = l.id AND `+attendanceKeySQL+` = $3
        WHERE l.id = $1::bigint AND l.teacher_id = $2 AND ($3::text IS NULL OR r.run_id IS NOT NULL)`,
		lectureID, teacherISU, selected).Scan(&out.SubjectID, &out.SubjectName, &out.ScheduledAt,
		&out.DurationMinutes, &room, &out.ServerNow, &out.Groups, &out.RunCount, &startedAt, &run.DrainRequestedAt, &run.InterruptedAt)
	if err != nil {
		return out, err
	}
	if selected != nil {
		run.RunID = *selected
		run.StartedAt = *startedAt
		out.Run = &run
		out.Scope = "run"
	}
	facts, err := loadAssessments(ctx, tx, []int64{lectureID}, selected, out.ServerNow)
	if err != nil {
		return out, err
	}
	f := facts[lectureID]
	f.TimeZone = r.zones.Zone(room)
	f.DurationMinutes = out.DurationMinutes
	out.TeacherAssessment = f.TeacherAssessment
	return out, nil
}

func (r *lectureVisitsRepository) GetLectureJournal(ctx context.Context, teacherISU string, lectureID int64, runID string) (*visits.LectureJournal, error) {
	tx, err := r.db.BeginTx(ctx, attendanceTx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	var selected *string
	if runID != "" {
		selected = &runID
	}
	out, err := r.ownedLecture(ctx, tx, teacherISU, lectureID, selected)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	out.Items, err = attendanceRows(ctx, tx, []int64{lectureID}, selected, out.Snapshot, nil, nil, 0)
	if err != nil {
		return nil, err
	}
	return &out, tx.Commit(ctx)
}
