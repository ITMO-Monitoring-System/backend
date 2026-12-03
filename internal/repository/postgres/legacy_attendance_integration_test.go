package postgres_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"monitoring_backend/internal/domain"
	"monitoring_backend/internal/repository/postgres"
	"monitoring_backend/internal/service"
)

func TestLegacyAttendanceAcrossRestarts(t *testing.T) {
	dsn := os.Getenv("ITMO_TEST_CATALOG_DSN")
	if dsn == "" {
		dsn = os.Getenv("ITMO_TEST_ATTENDANCE_DSN")
	}
	if dsn == "" {
		t.Skip("set ITMO_TEST_CATALOG_DSN to an isolated migrated PostgreSQL database")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	db, err := pgxpool.New(ctx, dsn)
	requireNoError(t, err)
	defer db.Close()

	student := fmt.Sprintf("legacy-attendance-%d", time.Now().UnixNano())
	other := student + "-other"
	var lectureID, subjectID int64
	err = db.QueryRow(ctx, `WITH students AS (
        INSERT INTO cores.users (isu, first_name, last_name) VALUES ($1, 'Test', 'Student'), ($2, 'Test', 'Other') RETURNING isu
    ), subject AS (INSERT INTO universities_data.subjects (name) VALUES ($1) RETURNING id)
    INSERT INTO universities_data.lectures (date, subject_id, teacher_id)
    SELECT now(), subject.id, students.isu FROM subject, students WHERE students.isu = $1 RETURNING id, subject_id`,
		student, other).Scan(&lectureID, &subjectID)
	requireNoError(t, err)
	defer func() {
		for _, stmt := range []struct {
			sql string
			arg any
		}{
			{`DELETE FROM visits.lectures_visiting WHERE lecture_id = $1`, lectureID},
			{`DELETE FROM universities_data.lectures WHERE id = $1`, lectureID},
			{`DELETE FROM universities_data.subjects WHERE id = $1`, subjectID},
			{`DELETE FROM cores.users WHERE isu = ANY($1)`, []string{student, other}},
		} {
			if _, err := db.Exec(context.Background(), stmt.sql, stmt.arg); err != nil {
				t.Errorf("clean up attendance fixture: %v", err)
			}
		}
	}()
	repo := postgres.NewLectureVisitsRepository(db)
	runs := postgres.NewLectureRepository(db)
	requireNoError(t, runs.SetRunFinished(ctx, lectureID, "", false))
	observed := time.Now().UTC().Truncate(time.Microsecond)
	visit := domain.LectureVisit{LectureID: lectureID, UserID: student, Date: observed, RequestID: "first"}
	first, err := repo.Add(ctx, visit)
	requireNoError(t, err)
	if first.AttendanceID == 0 || first.RunID == "" || first.Duplicate {
		t.Fatalf("first observation: %+v", first)
	}

	requireNoError(t, runs.SetRunFinished(ctx, lectureID, "", false))
	requireNoError(t, runs.InterruptRun(ctx, lectureID, ""))
	requireNoError(t, runs.SetRunFinished(ctx, lectureID, "", false))
	// Rebuild the service as after a process restart. A conflicting replay must
	// still return the original student and timestamp, without creating a mark.
	visit.UserID = other
	visit.Date = observed.Add(-time.Minute)
	replay, err := service.NewVisitService(postgres.NewLectureVisitsRepository(db)).AddUserVisitsLecture(ctx, visit)
	requireNoError(t, err)
	if !replay.Duplicate || replay.AttendanceID != first.AttendanceID || replay.RunID != first.RunID ||
		replay.User.ISU != student || !replay.ObservedAt.Equal(observed) {
		t.Fatalf("conflicting redelivery: %+v", replay)
	}

	visit.UserID = student
	visit.Date = observed.Add(time.Second)
	visit.RequestID = "second"
	type outcome struct {
		observation *domain.RecordedObservation
		err         error
	}
	outcomes := make(chan outcome, 8)
	for i := 0; i < cap(outcomes); i++ {
		go func(visit domain.LectureVisit) {
			result, err := repo.Add(ctx, visit)
			outcomes <- outcome{result, err}
		}(visit)
	}
	var newCount int
	for i := 0; i < cap(outcomes); i++ {
		result := <-outcomes
		requireNoError(t, result.err)
		if result.observation.AttendanceID != first.AttendanceID {
			t.Fatalf("concurrent delivery returned mark %d", result.observation.AttendanceID)
		}
		if !result.observation.Duplicate {
			newCount++
		}
	}
	if newCount != 1 {
		t.Fatalf("concurrent deliveries created %d observations", newCount)
	}

	latest := visit.Date
	visit.RequestID = "late"
	visit.Date = observed.Add(-time.Second)
	late, err := service.NewVisitService(repo).AddUserVisitsLecture(ctx, visit)
	requireNoError(t, err)
	if late.Duplicate || !late.ObservedAt.Equal(visit.Date) || !late.LastSeenAt.Equal(latest) {
		t.Fatalf("out-of-order observation: %+v", late)
	}

	visit.RequestID = ""
	for i := 0; i < 2; i++ {
		result, err := repo.Add(ctx, visit)
		requireNoError(t, err)
		if result.AttendanceID != first.AttendanceID || result.Duplicate {
			t.Fatalf("unidentified observation: %+v", result)
		}
	}
	requireNoError(t, runs.SetRunFinished(ctx, lectureID, "", true))
	requireNoError(t, runs.SetRunFinished(ctx, lectureID, "", false))
	visit.RequestID = "first"
	visit.Date = observed
	nextRun, err := repo.Add(ctx, visit)
	requireNoError(t, err)
	if nextRun.AttendanceID == first.AttendanceID || nextRun.RunID == first.RunID || nextRun.Duplicate || !nextRun.LastSeenAt.Equal(visit.Date) {
		t.Fatalf("next launch reused an attendance mark: %+v", nextRun)
	}
	requireNoError(t, runs.SetRunFinished(ctx, lectureID, "b25ce672-4df6-4b64-a48b-b95a04c0ea0d", false))
	if _, err := repo.Add(ctx, visit); !errors.Is(err, domain.ErrInvalidObservationRun) {
		t.Fatalf("ambiguous untagged delivery: %v", err)
	}
	var marks, observations int
	err = db.QueryRow(ctx, `SELECT count(DISTINCT v.id), count(o.request_id)
        FROM visits.lectures_visiting v LEFT JOIN visits.lecture_observations o USING (run_id, user_id)
        WHERE v.lecture_id = $1`, lectureID).Scan(&marks, &observations)
	requireNoError(t, err)
	if marks != 2 || observations != 6 {
		t.Fatalf("two launches produced %d marks and %d observations", marks, observations)
	}
}
