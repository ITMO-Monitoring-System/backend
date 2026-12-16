package postgres

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"

	"monitoring_backend/internal/domain"
)

// StartDrainRun registers the protocol before tracking is allowed to send crops.
func (r *lectureRepository) StartDrainRun(ctx context.Context, id int64, run, queue string) (bool, error) {
	var completed bool
	err := pgx.BeginFunc(ctx, r.db, func(tx pgx.Tx) error {
		var lockedID int64
		if err := tx.QueryRow(ctx, `SELECT id FROM universities_data.lectures WHERE id = $1 FOR UPDATE`, id).Scan(&lockedID); err != nil {
			return err
		}

		// The lecture row serializes this check with concurrent registrations and rollbacks.
		var busy bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS(
            SELECT 1 FROM universities_data.lecture_runs
            WHERE lecture_id=$1 AND run_id<>$2 AND drain_version=1 AND NOT interrupted AND NOT drain_cleanup_done
              AND (finished OR drain_requested_at IS NOT NULL)
              AND NOT EXISTS (SELECT 1 FROM universities_data.lecture_runs WHERE lecture_id=$1 AND run_id=$2)
        )`, id, run).Scan(&busy); err != nil {
			return err
		}
		if busy {
			return domain.ErrLectureDrainPending
		}
		_, err := tx.Exec(ctx, `INSERT INTO universities_data.lecture_runs (lecture_id, run_id, drain_version, drain_queue)
			VALUES ($1, $2, 1, $3)
			ON CONFLICT (lecture_id, run_id) DO UPDATE
			SET drain_version = 1, drain_queue = EXCLUDED.drain_queue, finished = false, interrupted = false
			WHERE lecture_runs.drain_version = 0 AND NOT lecture_runs.finished`, id, run, queue)
		if err != nil {
			return err
		}
		var interrupted bool
		var version int
		var registeredQueue string
		if err := tx.QueryRow(ctx, `SELECT finished, interrupted, drain_version, COALESCE(drain_queue, '')
			FROM universities_data.lecture_runs WHERE lecture_id = $1 AND run_id = $2`, id, run).
			Scan(&completed, &interrupted, &version, &registeredQueue); err != nil {
			return err
		}
		switch {
		case version == 0:
			return domain.ErrLectureRunFinished
		case interrupted:
			return domain.ErrLectureDrainAborted
		case registeredQueue != queue:
			return domain.ErrLectureDrainQueue
		}
		return nil
	})
	return completed, err
}

// FinishDrainRun accepts a completion proof from the recognizing service for
// its exact registration. Aborting is reserved for starts that admitted no crops.
func (r *lectureRepository) FinishDrainRun(ctx context.Context, id int64, run, queue string, abort bool) error {
	return pgx.BeginFunc(ctx, r.db, func(tx pgx.Tx) error {
		var lockedID int64
		if err := tx.QueryRow(ctx, `SELECT id FROM universities_data.lectures WHERE id = $1 FOR UPDATE`, id).Scan(&lockedID); err != nil {
			return err
		}
		if abort {
			// A delayed start may arrive after rollback has already been accepted.
			// Keep the exact run interrupted even when registration did not arrive.
			if _, err := tx.Exec(ctx, `INSERT INTO universities_data.lecture_runs
				(lecture_id, run_id, finished, interrupted, interrupted_at, drain_version, drain_queue)
				VALUES ($1, $2, true, true, clock_timestamp(), 1, NULLIF($3, ''))
				ON CONFLICT (lecture_id, run_id) DO NOTHING`, id, run, queue); err != nil {
				return err
			}
		}
		var finished, interrupted bool
		var version int
		var registeredQueue string
		if err := tx.QueryRow(ctx, `SELECT finished, interrupted, drain_version, COALESCE(drain_queue, '')
			FROM universities_data.lecture_runs WHERE lecture_id = $1 AND run_id = $2 FOR UPDATE`, id, run).
			Scan(&finished, &interrupted, &version, &registeredQueue); err != nil {
			return err
		}
		switch {
		case version == 0:
			return pgx.ErrNoRows
		case queue != "" && registeredQueue != "" && queue != registeredQueue:
			return domain.ErrLectureDrainQueue
		case finished && interrupted == abort:
			return nil
		case interrupted:
			return domain.ErrLectureDrainAborted
		case finished:
			return domain.ErrLectureRunFinished
		}
		_, err := tx.Exec(ctx, `UPDATE universities_data.lecture_runs SET finished = true, interrupted = $3,
			interrupted_at = CASE WHEN $3 THEN clock_timestamp() ELSE NULL END
			WHERE lecture_id = $1 AND run_id = $2`, id, run, abort)
		return err
	})
}

func (r *lectureRepository) DrainRunStatus(ctx context.Context, id int64, run string) (completed, cleanupPending bool, err error) {
	var interrupted, cleanupDone bool
	err = r.db.QueryRow(ctx, `SELECT finished, interrupted, drain_cleanup_done FROM universities_data.lecture_runs
		WHERE lecture_id = $1 AND run_id = $2 AND drain_version = 1`, id, run).Scan(&completed, &interrupted, &cleanupDone)
	if err == nil && interrupted {
		return false, false, domain.ErrLectureDrainAborted
	}
	return completed, completed && !cleanupDone, err
}

func (r *lectureRepository) MarkDrainCleanup(ctx context.Context, id int64, run string) error {
	tag, err := r.db.Exec(ctx, `UPDATE universities_data.lecture_runs SET drain_cleanup_done = true
		WHERE lecture_id = $1 AND run_id = $2 AND drain_version = 1 AND finished AND NOT interrupted`, id, run)
	if err != nil || tag.RowsAffected() != 0 {
		return err
	}
	if _, _, err := r.DrainRunStatus(ctx, id, run); err != nil {
		return err
	}
	return domain.ErrLectureDrainPending
}

func (r *lectureRepository) ActiveDrainRun(ctx context.Context, id int64) (string, error) {
	rows, err := r.db.Query(ctx, `SELECT run_id FROM universities_data.lecture_runs
		WHERE lecture_id = $1 AND drain_version = 1 AND NOT interrupted AND NOT drain_cleanup_done LIMIT 2`, id)
	if err != nil {
		return "", err
	}
	run, err := pgx.CollectExactlyOneRow(rows, pgx.RowTo[string])
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return "", nil
	case errors.Is(err, pgx.ErrTooManyRows):
		return "", domain.ErrLectureDrainAmbiguous
	}
	return run, err
}

// Keep the old 200-only-for-success contract for recognizers predating outcomes.
func (r *lectureRepository) HasCommittedObservation(ctx context.Context, id int64, run, request string) (bool, error) {
	decision, err := r.ObservationOutcome(ctx, id, run, request)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	return decision.Outcome == "committed", err
}

func (r *lectureRepository) ObservationOutcome(ctx context.Context, id int64, run, request string) (domain.ObservationOutcome, error) {
	var result domain.ObservationOutcome
	err := r.db.QueryRow(ctx, `SELECT coalesce(o.outcome,'pending'), coalesce(o.reason,'')
        FROM universities_data.lecture_runs r
        LEFT JOIN visits.observation_outcomes o ON (o.lecture_id,o.run_id,o.request_id)=(r.lecture_id,r.run_id,$3)
        WHERE r.lecture_id=$1 AND r.run_id=$2 AND r.drain_version=1 AND NOT r.interrupted`, id, run, request).
		Scan(&result.Outcome, &result.Reason)
	return result, err
}

// RequestDrain persists intent before waiting for publishers, consumers or the archive.
// It does not mark the run finished. Retrying an already completed run is harmless.
func (r *lectureRepository) RequestDrain(ctx context.Context, id int64, run string) error {
	tag, err := r.db.Exec(ctx, `UPDATE universities_data.lecture_runs
        SET drain_requested_at=COALESCE(drain_requested_at, clock_timestamp())
        WHERE lecture_id=$1 AND run_id=$2 AND drain_version=1 AND NOT finished`, id, run)
	if err != nil || tag.RowsAffected() != 0 {
		return err
	}
	_, _, err = r.DrainRunStatus(ctx, id, run)
	return err
}

func (r *lectureRepository) CurrentDrain(ctx context.Context, id int64) (domain.DrainSnapshot, error) {
	result := domain.DrainSnapshot{LectureID: id, Version: 1, State: "none"}
	// One snapshot avoids pairing an old active ID with a later run's status.
	var run string
	var pending int
	err := r.db.QueryRow(ctx, `SELECT run_id, CASE
            WHEN drain_cleanup_done THEN 'completed'
            WHEN finished THEN 'cleanup_pending'
            WHEN drain_requested_at IS NOT NULL THEN 'stopping'
            ELSE 'running' END,
            count(*) FILTER (WHERE NOT drain_cleanup_done) OVER ()
        FROM universities_data.lecture_runs
        WHERE lecture_id=$1 AND drain_version=1 AND NOT interrupted
        ORDER BY drain_cleanup_done, started_at DESC, run_id DESC LIMIT 1`, id).Scan(&run, &result.State, &pending)
	if errors.Is(err, pgx.ErrNoRows) {
		return result, nil
	}
	if err != nil {
		return result, err
	}
	if pending > 1 {
		return result, domain.ErrLectureDrainAmbiguous
	}
	result.RunID = &run
	result.CleanupPending = result.State == "cleanup_pending"
	return result, nil
}
