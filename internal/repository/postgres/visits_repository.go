package postgres

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"monitoring_backend/internal/config"
	"monitoring_backend/internal/domain"
	"monitoring_backend/internal/http/handlers/visits"
	"monitoring_backend/internal/ws"
)

type lectureVisitsRepository struct {
	db    *pgxpool.Pool
	zones config.LectureTimeZones
}

func (v *lectureVisitsRepository) GetRunObservations(ctx context.Context, teacherISU string, lectureID int64, runID string) (*visits.RunObservations, error) {
	tx, err := v.db.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)

	result := visits.RunObservations{LectureID: lectureID, RunID: runID, Items: []ws.UserVisitsLectureResponse{}}
	err = tx.QueryRow(ctx, `
		SELECT CASE WHEN r.interrupted THEN 'interrupted' WHEN r.finished THEN 'completed'
			WHEN r.drain_requested_at IS NOT NULL THEN 'stopping' ELSE 'running' END,
            (SELECT count(*) FROM visits.observation_outcomes o WHERE o.lecture_id=r.lecture_id AND o.run_id=r.run_id AND o.outcome='rejected')
		FROM universities_data.lecture_runs r
		JOIN universities_data.lectures l ON l.id = r.lecture_id
		WHERE l.id = $1 AND l.teacher_id = $2 AND `+attendanceKeySQL+` = $3
	`, lectureID, teacherISU, runID).Scan(&result.State, &result.RejectedCount)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	rows, err := tx.Query(ctx, `
		SELECT v.id, o.request_id, o.observed_at, max(o.observed_at) OVER (PARTITION BY o.user_id),
		       u.isu, u.first_name, u.last_name, u.patronymic, sg.group_code
		FROM visits.lecture_observations o
		JOIN visits.lectures_visiting v USING (run_id, user_id)
		JOIN cores.users u ON u.isu = o.user_id
		LEFT JOIN LATERAL (
			SELECT group_code FROM universities_data.students_groups
			WHERE user_id = u.isu ORDER BY group_code LIMIT 1
		) sg ON true
		WHERE v.lecture_id = $1 AND o.run_id = $2::text::uuid
		ORDER BY o.observed_at, o.request_id
	`, lectureID, runID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		item := ws.UserVisitsLectureResponse{LectureID: lectureID, RunID: runID}
		if err := rows.Scan(&item.AttendanceID, &item.RequestID, &item.ObservedAt, &item.LastSeenAt, &item.User.ISU,
			&item.User.Name, &item.User.LastName, &item.User.Patronymic, &item.Group); err != nil {
			return nil, err
		}
		result.Items = append(result.Items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return &result, tx.Commit(ctx)
}

func NewLectureVisitsRepository(db *pgxpool.Pool) *lectureVisitsRepository {
	return NewLectureVisitsRepositoryWithTimeZones(db, config.LectureTimeZones{})
}

func NewLectureVisitsRepositoryWithTimeZones(db *pgxpool.Pool, zones config.LectureTimeZones) *lectureVisitsRepository {
	return &lectureVisitsRepository{db: db, zones: zones}
}

// reserveObservation serializes redeliveries of a v1 request on its unique key.
// The row remains invisible until the transaction containing the visit commits.
// Legacy producers can send a UUID without registering a drain.
func reserveObservation(ctx context.Context, tx pgx.Tx, visit domain.LectureVisit) (bool, *domain.RecordedObservation, error) {
	var finished, interrupted bool
	err := tx.QueryRow(ctx, `SELECT finished,interrupted FROM universities_data.lecture_runs
        WHERE lecture_id=$1 AND run_id=$2 AND drain_version=1 FOR KEY SHARE`, visit.LectureID, visit.RunID).Scan(&finished, &interrupted)
	if errors.Is(err, pgx.ErrNoRows) {
		// Never reinterpret a mismatched drain key as a legacy result.
		var protected bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM universities_data.lecture_runs
            WHERE drain_version=1 AND (run_id=$2 OR (lecture_id=$1 AND NOT finished)))`,
			visit.LectureID, visit.RunID).Scan(&protected); err != nil {
			return false, nil, err
		}
		if protected || visit.InvalidResult {
			return false, nil, domain.ErrInvalidObservationRun
		}
		return false, nil, nil
	}
	if err != nil {
		return false, nil, err
	}
	if visit.RequestID == "" || interrupted {
		return false, nil, domain.ErrInvalidObservationRun
	}
	if !finished {
		tag, err := tx.Exec(ctx, `INSERT INTO visits.observation_outcomes (lecture_id,run_id,request_id,outcome)
            VALUES ($1,$2,$3,'committed') ON CONFLICT DO NOTHING`, visit.LectureID, visit.RunID, visit.RequestID)
		if err != nil {
			return false, nil, err
		}
		if tag.RowsAffected() != 0 {
			return true, nil, nil
		}
	}
	// A user deletion may already have cascaded through BOTH attendance tables.
	// The durable outcome always wins, even if a replay supplies a different student.
	result := &domain.RecordedObservation{RunID: visit.RunID, RequestID: visit.RequestID, Duplicate: true}
	err = tx.QueryRow(ctx, `SELECT coalesce(reason,'') FROM visits.observation_outcomes
        WHERE lecture_id=$1 AND run_id=$2 AND request_id=$3`, visit.LectureID, visit.RunID, visit.RequestID).Scan(&result.RejectionReason)
	if finished && errors.Is(err, pgx.ErrNoRows) {
		return false, nil, domain.ErrInvalidObservationRun
	}
	if err != nil || result.RejectionReason != "" {
		return true, result, err
	}
	// Retain the original return value on a replay while the observation
	// exists. A subsequent cascade leaves only the durable receipt.
	stored, err := readObservation(ctx, tx, visit, visit.RequestID, true)
	if errors.Is(err, pgx.ErrNoRows) {
		return true, result, nil
	}
	return true, stored, err
}

func rejectObservation(ctx context.Context, tx pgx.Tx, visit domain.LectureVisit, reason string) (*domain.RecordedObservation, error) {
	tag, err := tx.Exec(ctx, `UPDATE visits.observation_outcomes SET outcome='rejected',reason=$4
        WHERE lecture_id=$1 AND run_id=$2 AND request_id=$3`, visit.LectureID, visit.RunID, visit.RequestID, reason)
	if err != nil {
		return nil, err
	}
	if tag.RowsAffected() != 1 {
		return nil, errors.New("missing outcome reservation")
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return &domain.RecordedObservation{RunID: visit.RunID, RequestID: visit.RequestID, RejectionReason: reason}, nil
}

func missingStudent(err error) bool {
	var e *pgconn.PgError
	return errors.As(err, &e) && e.Code == "23503" && e.SchemaName == "visits" &&
		e.TableName == "lectures_visiting" && e.ConstraintName == "lectures_visiting_user_id_fkey"
}

// Add returns the committed attendance ID and observation, including on redelivery.
func (v *lectureVisitsRepository) Add(ctx context.Context, visit domain.LectureVisit) (*domain.RecordedObservation, error) {
	tx, err := v.db.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)

	protected := false
	if visit.RunID == "" {
		visit.RunID, err = activeAttendanceRun(ctx, tx, visit.LectureID)
		if err != nil {
			return nil, err
		}
	} else {
		var replay *domain.RecordedObservation
		protected, replay, err = reserveObservation(ctx, tx, visit)
		if err != nil || replay != nil {
			return replay, err
		}
	}
	if protected {
		if visit.InvalidResult {
			return rejectObservation(ctx, tx, visit, "invalid_result")
		}
		// Keep the reservation but roll back the failed insert before recording a refusal.
		if _, err = tx.Exec(ctx, "SAVEPOINT attendance_insert"); err != nil {
			return nil, err
		}
	}
	_, err = tx.Exec(ctx, `INSERT INTO visits.lectures_visiting AS v (lecture_id, user_id, date, run_id)
        VALUES ($1, $2, $3, $4)
        ON CONFLICT (run_id, user_id) DO UPDATE SET date = EXCLUDED.date
        WHERE v.lecture_id = EXCLUDED.lecture_id AND v.date > EXCLUDED.date`, visit.LectureID, visit.UserID, visit.Date, visit.RunID)
	if missingStudent(err) {
		if !protected {
			return nil, domain.ErrInvalidObservationRun
		}
		if _, err = tx.Exec(ctx, "ROLLBACK TO SAVEPOINT attendance_insert"); err != nil {
			return nil, err
		}
		return rejectObservation(ctx, tx, visit, "student_missing")
	}
	if err != nil {
		return nil, err
	}

	// Old producers may have no delivery ID at all. Preserve each such observation.
	requestID := visit.RequestID
	err = tx.QueryRow(ctx, `INSERT INTO visits.lecture_observations (run_id, user_id, request_id, observed_at)
        VALUES ($1, $2, COALESCE(NULLIF($3, ''), gen_random_uuid()::text), $4)
        ON CONFLICT (run_id, request_id) DO NOTHING RETURNING request_id`,
		visit.RunID, visit.UserID, visit.RequestID, visit.Date).Scan(&requestID)
	duplicate := errors.Is(err, pgx.ErrNoRows)
	if err != nil && !duplicate {
		return nil, err
	}

	result, err := readObservation(ctx, tx, visit, requestID, duplicate)
	if err != nil {
		return nil, err
	}
	if duplicate {
		// Roll back the tentative mark, including a conflicting person or an earlier timestamp.
		return result, nil
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return result, nil
}

func readObservation(ctx context.Context, tx pgx.Tx, visit domain.LectureVisit, requestID string, duplicate bool) (*domain.RecordedObservation, error) {
	result := &domain.RecordedObservation{RunID: visit.RunID, RequestID: requestID, Duplicate: duplicate}
	var storedLectureID int64
	err := tx.QueryRow(ctx, `SELECT v.id, v.lecture_id, o.observed_at,
        (SELECT latest.observed_at FROM visits.lecture_observations latest
         WHERE latest.run_id = o.run_id AND latest.user_id = o.user_id ORDER BY latest.observed_at DESC LIMIT 1),
        u.isu, u.last_name, u.first_name, u.patronymic, sg.group_code
        FROM visits.lecture_observations o
        JOIN visits.lectures_visiting v USING (run_id, user_id)
        JOIN cores.users u ON u.isu = o.user_id
        LEFT JOIN universities_data.students_groups sg ON sg.user_id = u.isu
        WHERE o.run_id = $1 AND o.request_id = $2`, visit.RunID, requestID).
		Scan(&result.AttendanceID, &storedLectureID, &result.ObservedAt, &result.LastSeenAt, &result.User.ISU, &result.User.LastName,
			&result.User.FirstName, &result.User.Patronymic, &result.User.GroupCode)
	if err != nil {
		return nil, err
	}
	if storedLectureID != visit.LectureID {
		return nil, fmt.Errorf("%w: request belongs to a different lecture", domain.ErrInvalidObservationRun)
	}
	return result, nil
}

func activeAttendanceRun(ctx context.Context, tx pgx.Tx, lectureID int64) (string, error) {
	// Run start, stop and recovery take FOR UPDATE on the same lecture row.
	// Hold a compatible reader lock through commit so the launch cannot change mid-write.
	var lockedID int64
	if err := tx.QueryRow(ctx, `SELECT id FROM universities_data.lectures WHERE id = $1 FOR KEY SHARE`, lectureID).Scan(&lockedID); err != nil {
		return "", err
	}
	rows, err := tx.Query(ctx, `SELECT COALESCE(NULLIF(run_id, ''), legacy_attendance_run_id::text)
        FROM universities_data.lecture_runs WHERE lecture_id = $1 AND NOT finished AND drain_version=0 LIMIT 2`, lectureID)
	if err != nil {
		return "", err
	}
	runID, err := pgx.CollectExactlyOneRow(rows, pgx.RowTo[string])
	if errors.Is(err, pgx.ErrTooManyRows) {
		return "", fmt.Errorf("%w: multiple active runs for lecture %d", domain.ErrInvalidObservationRun, lectureID)
	}
	return runID, err
}

func (v *lectureVisitsRepository) Exists(ctx context.Context, lectureID int64, userID string) (bool, error) {
	//TODO implement me
	panic("implement me")
}

func (v *lectureVisitsRepository) ListByLecture(ctx context.Context, lectureID int64) ([]domain.LectureVisit, error) {
	//TODO implement me
	panic("implement me")
}

func (v *lectureVisitsRepository) ListByUser(ctx context.Context, userID string, from, to time.Time) ([]domain.LectureVisit, error) {
	//TODO implement me
	panic("implement me")
}

func (r *lectureVisitsRepository) ListVisitedSubjectsByISU(ctx context.Context, isu string) ([]domain.Subject, error) {
	const q = `
		SELECT DISTINCT
			s.id,
			s.name
		FROM visits.lectures_visiting lv
		JOIN universities_data.lectures l
			ON l.id = lv.lecture_id
		JOIN universities_data.subjects s
			ON s.id = l.subject_id
		WHERE lv.user_id = $1
		ORDER BY s.name;
	`

	rows, err := r.db.Query(ctx, q, isu)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	subjects := make([]domain.Subject, 0)
	for rows.Next() {
		var s domain.Subject
		if err := rows.Scan(&s.ID, &s.Name); err != nil {
			return nil, err
		}
		subjects = append(subjects, s)
	}

	if err := rows.Err(); err != nil {
		return nil, err
	}

	return subjects, nil
}

func (r *lectureVisitsRepository) ListTeacherSubjects(ctx context.Context, teacherISU string) ([]visits.SubjectDTO, error) {
	const q = `
		SELECT DISTINCT
			s.id,
			s.name
		FROM universities_data.lectures l
		JOIN universities_data.subjects s
			ON s.id = l.subject_id
		WHERE l.teacher_id = $1
		ORDER BY s.name;
	`

	rows, err := r.db.Query(ctx, q, teacherISU)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]visits.SubjectDTO, 0)
	for rows.Next() {
		var item visits.SubjectDTO
		if err := rows.Scan(&item.ID, &item.Name); err != nil {
			return nil, err
		}
		out = append(out, item)
	}

	if err := rows.Err(); err != nil {
		return nil, err
	}

	return out, nil
}
