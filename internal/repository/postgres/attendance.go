package postgres

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"

	"monitoring_backend/internal/http/handlers/visits"
)

// Older producers registered an empty text ID and used a separate UUID for
// attendance. Do not cast arbitrary registration keys to UUID.
const attendanceKeySQL = `COALESCE(NULLIF(lower(r.run_id), ''), r.legacy_attendance_run_id::text)`

// All reads use one repeatable-read snapshot. $1 is the authorized set of lecture
// IDs, $2 the optional attendance key, $3 the database time from this snapshot.
const attendanceSources = `WITH roster AS (
    SELECT lg.lecture_id, lg.group_id AS group_code, sg.user_id
    FROM universities_data.lectures_groups lg
    JOIN universities_data.students_groups sg ON sg.group_code = lg.group_id
    WHERE lg.lecture_id = ANY($1::bigint[])
), runs AS (
    SELECT r.lecture_id, r.run_id, ` + attendanceKeySQL + ` AS attendance_key,
        r.started_at, r.interrupted, r.finished, r.drain_requested_at,
        CASE
            WHEN r.interrupted AND (r.drain_requested_at IS NULL OR r.drain_requested_at <= r.started_at OR r.drain_requested_at > $3)
                THEN CASE WHEN r.interrupted_at > r.started_at THEN r.interrupted_at END
            WHEN r.drain_requested_at IS NOT NULL THEN r.drain_requested_at
            WHEN NOT r.finished AND NOT r.interrupted THEN $3::timestamptz
        END AS ends_at
    FROM universities_data.lecture_runs r
    WHERE r.lecture_id = ANY($1::bigint[]) AND ($2::text IS NULL OR ` + attendanceKeySQL + ` = $2)
), bounds AS (
    SELECT lecture_id, attendance_key, min(started_at) AS started_at, max(ends_at) AS ends_at
    FROM runs GROUP BY lecture_id, attendance_key HAVING COUNT(*) = 1
), history AS (
    SELECT h.lecture_id, h.user_id, h.run_id, h.observed_at,
           b.attendance_key IS NULL AS unassigned,
           h.observed_at < b.started_at OR h.observed_at > b.ends_at AS outside_bounds
    FROM visits.lecture_observation_history h
    LEFT JOIN bounds b ON b.lecture_id = h.lecture_id AND b.attendance_key = h.run_id::text
    WHERE h.lecture_id = ANY($1::bigint[]) AND ($2::text IS NULL OR h.run_id = $2::text::uuid)
)`

type lectureFacts struct {
	visits.TeacherAssessment
	runCount int
}

func loadAssessments(ctx context.Context, tx pgx.Tx, ids []int64, run *string, now time.Time) (map[int64]lectureFacts, error) {
	// Aggregate registrations, outcomes and history separately: none can
	// multiply another's duration or count, even if the roster is empty.
	rows, err := tx.Query(ctx, attendanceSources+`, ordered AS (
    SELECT *, MAX(ends_at) OVER (PARTITION BY lecture_id ORDER BY started_at, run_id
            ROWS BETWEEN UNBOUNDED PRECEDING AND 1 PRECEDING) AS previous_end
    FROM runs
 ), timing AS (
    SELECT lecture_id, count(*) AS launches,
        count(*) FILTER (WHERE interrupted) AS interrupted_count,
        bool_or(NOT interrupted AND NOT finished AND drain_requested_at IS NULL) AS running,
        bool_or(NOT interrupted AND NOT finished) AS active,
        bool_or(ends_at IS NULL) AS missing,
        bool_or(started_at > $3 OR ends_at <= started_at OR ends_at > $3) AS invalid,
        bool_or(previous_end > started_at) AS overlap,
        sum(extract(epoch FROM (ends_at - started_at)) * 1000000)::bigint AS duration_us
    FROM ordered GROUP BY lecture_id
 ), rejected AS (
    SELECT o.lecture_id, COUNT(*) AS n FROM visits.observation_outcomes o
    JOIN runs r USING (lecture_id, run_id) WHERE o.outcome='rejected' GROUP BY o.lecture_id
 ), observations AS (
    SELECT h.lecture_id, bool_or(h.unassigned) AS unassigned, count(*) FILTER (WHERE h.outside_bounds) AS outside_bounds_count,
        count(DISTINCT h.user_id) FILTER (WHERE r.user_id IS NULL) AS outside_count
    FROM history h LEFT JOIN roster r USING (lecture_id,user_id) GROUP BY h.lecture_id
 )
 SELECT id, COALESCE(t.launches,0), COALESCE(t.interrupted_count,0), COALESCE(rejected.n,0),
    COALESCE(o.outside_count,0), o.lecture_id IS NOT NULL,
    COALESCE(t.running,false), COALESCE(t.active,false), COALESCE(t.missing,false),
    COALESCE(t.invalid,false), COALESCE(t.overlap,false), COALESCE(o.unassigned,false),
    COALESCE(o.outside_bounds_count,0), t.duration_us
 FROM unnest($1::bigint[]) AS ids(id)
 LEFT JOIN timing t ON t.lecture_id=id
 LEFT JOIN rejected ON rejected.lecture_id=id
 LEFT JOIN observations o ON o.lecture_id=id`, ids, run, now)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make(map[int64]lectureFacts, len(ids))
	for rows.Next() {
		var f lectureFacts
		var id int64
		var observed, running, active, missing, invalid, overlap, unassigned bool
		if err := rows.Scan(&id, &f.runCount, &f.InterruptedCount, &f.RejectedCount, &f.OutsideCount, &observed,
			&running, &active, &missing, &invalid, &overlap, &unassigned, &f.OutsideBoundsCount, &f.ActualDurationUS); err != nil {
			return nil, err
		}
		switch {
		case running:
			f.State = "running"
		case active:
			f.State = "stopping"
		case f.runCount == 0 && !observed:
			f.State = "scheduled"
		case f.runCount > 0 && f.runCount == f.InterruptedCount:
			f.State = "interrupted"
		default:
			f.State = "completed"
		}
		f.Issues = []string{}
		if f.InterruptedCount > 0 {
			f.Issues = append(f.Issues, "interrupted")
		}
		if f.RejectedCount > 0 {
			f.Issues = append(f.Issues, "rejected")
		}
		if missing || (observed && f.runCount == 0) {
			f.Issues = append(f.Issues, "missing_bounds")
		}
		if invalid {
			f.Issues = append(f.Issues, "invalid_bounds")
		}
		if overlap {
			f.Issues = append(f.Issues, "overlap")
		}
		if unassigned {
			f.Issues = append(f.Issues, "unassigned_history")
		}
		if f.OutsideBoundsCount > 0 {
			f.Issues = append(f.Issues, "outside_bounds")
		}
		if !observed && f.State == "completed" {
			f.Issues = append(f.Issues, "no_observations")
		}
		if missing || invalid || overlap || unassigned {
			f.ActualDurationUS = nil
		}
		switch {
		case len(f.Issues) > 0:
			f.Assessment = "incomplete"
		case f.State == "scheduled":
			f.Assessment = "not_started"
		case active:
			f.Assessment = "provisional"
		default:
			f.Assessment = "final"
		}
		result[id] = f
	}
	return result, rows.Err()
}

// Keep diagnostic facts, but never credit a pair crossing a known boundary.
// A NULL legacy key provides no evidence that two marks belong to the same run.
const presenceSQL = attendanceSources + `, snaps AS (
    SELECT h.*, LEAD(observed_at) OVER w AS next_time, LEAD(outside_bounds) OVER w AS next_outside
    FROM history h
    WHERE ($5::text IS NULL OR h.user_id=$5)
    WINDOW w AS (PARTITION BY lecture_id,user_id,run_id ORDER BY observed_at)
 ), presence AS (
    SELECT lecture_id,user_id, COUNT(*) AS detection_count, MAX(observed_at) AS last_seen_at,
        SUM(CASE WHEN run_id IS NOT NULL AND outside_bounds IS NOT TRUE AND next_outside IS NOT TRUE
                 AND next_time > observed_at AND next_time - observed_at <= make_interval(secs => $4)
            THEN EXTRACT(EPOCH FROM (next_time - observed_at))*1000000 ELSE 0 END)::bigint AS present_us
    FROM snaps GROUP BY lecture_id,user_id
 )`

func attendanceRows(ctx context.Context, tx pgx.Tx, ids []int64, run *string, snapshot visits.Snapshot, group *string, limit *int, offset int) ([]visits.AttendanceRow, error) {
	rows, err := tx.Query(ctx, presenceSQL+`
    SELECT r.lecture_id,r.group_code,u.isu,u.first_name,u.last_name,u.patronymic,
        COALESCE(p.present_us,0),COALESCE(p.detection_count,0),p.last_seen_at
    FROM roster r JOIN cores.users u ON u.isu=r.user_id
    LEFT JOIN presence p USING (lecture_id,user_id)
    WHERE ($6::text IS NULL OR r.group_code=$6)
    ORDER BY r.lecture_id,r.group_code,u.last_name,u.first_name,u.isu LIMIT $7 OFFSET $8`,
		ids, run, snapshot.ServerNow, snapshot.GapSeconds, nil, group, limit, offset)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (visits.AttendanceRow, error) {
		var item visits.AttendanceRow
		err := row.Scan(&item.LectureID, &item.GroupCode, &item.ISU, &item.FirstName, &item.LastName, &item.Patronymic,
			&item.PresentUS, &item.DetectionCount, &item.LastSeenAt)
		item.PresentSeconds = roundedSeconds(item.PresentUS)
		return item, err
	})
}

func roundedSeconds(us int64) int64 { return (us + 500000) / 1000000 }

func studentMeasurements(ctx context.Context, tx pgx.Tx, ids []int64, snapshot visits.Snapshot, isu string) (map[int64]visits.Measurements, error) {
	rows, err := tx.Query(ctx, presenceSQL+` SELECT lecture_id,present_us,detection_count,last_seen_at FROM presence`,
		ids, nil, snapshot.ServerNow, snapshot.GapSeconds, isu)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[int64]visits.Measurements, len(ids))
	for rows.Next() {
		var id int64
		var m visits.Measurements
		if err := rows.Scan(&id, &m.PresentUS, &m.DetectionCount, &m.LastSeenAt); err != nil {
			return nil, err
		}
		m.PresentSeconds = roundedSeconds(m.PresentUS)
		out[id] = m
	}
	return out, rows.Err()
}
