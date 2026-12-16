package lecture

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gorilla/mux"

	"monitoring_backend/internal/domain"
	"monitoring_backend/internal/repository/postgres"
)

func TestDurableObservationOutcomeAndStopRecovery(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	db := createIsolatedLectureDB(t, ctx)
	exec := func(sql string) {
		t.Helper()
		if _, err := db.Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO cores.users(isu,first_name,last_name) VALUES ('owner','T','T'),('cascade','A','A');
        INSERT INTO universities_data.subjects(id,name) VALUES (9,'Outcome');
        INSERT INTO universities_data.lectures(id,date,subject_id,teacher_id)
        VALUES(9,now(),9,'owner'),(10,now(),9,'owner')`)
	const run = "3527f097-3231-4513-abbf-4abdd9d25a5b"
	runs := postgres.NewLectureRepository(db)
	visits := postgres.NewLectureVisitsRepository(db)
	checkState := func(want string) {
		t.Helper()
		state, err := postgres.NewLectureRepository(db).CurrentDrain(ctx, 9)
		if err != nil || state.State != want || state.CleanupPending != (want == "cleanup_pending") ||
			(want == "none") != (state.RunID == nil) || (state.RunID != nil && *state.RunID != run) {
			t.Fatalf("want %s, got %+v err=%v", want, state, err)
		}
	}
	checkState("none")
	if _, err := runs.StartDrainRun(ctx, 9, run, "results"); err != nil {
		t.Fatal(err)
	}
	checkState("running")
	visit := domain.LectureVisit{LectureID: 9, RunID: run, RequestID: "first", UserID: "cascade", Date: time.Now()}
	checkResult := func(request, outcome, reason string, legacyCode int) {
		t.Helper()
		m := NewManager(nil, "", postgres.NewLectureRepository(db))
		req := mux.SetURLVars(httptest.NewRequestWithContext(ctx, "GET", "/", nil), map[string]string{
			"lecture_id": "9", "run_id": run, "request_id": request,
		})
		w := httptest.NewRecorder()
		m.ObservationOutcome(w, req)
		var got struct {
			domain.ObservationOutcome
			Request string `json:"request_id"`
			Version int    `json:"outcome_version"`
		}
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &got) != nil || got.Version != 1 || got.Request != request ||
			got.Outcome != outcome || got.Reason != reason {
			t.Fatalf("outcome %d %s", w.Code, w.Body)
		}
		w = httptest.NewRecorder()
		m.ObservationCommitted(w, req)
		if w.Code != legacyCode {
			t.Fatalf("legacy response %d", w.Code)
		}
	}
	checkResult("first", "pending", "", 404)
	first, err := visits.Add(ctx, visit)
	if err != nil {
		t.Fatal(err)
	}
	conflict := visit
	conflict.UserID = "owner"
	if replay, err := visits.Add(ctx, conflict); err != nil || !replay.Duplicate ||
		replay.AttendanceID != first.AttendanceID || replay.User.ISU != first.User.ISU || !replay.ObservedAt.Equal(first.ObservedAt) {
		t.Fatalf("replayed success did not return the original observation: %+v %v", replay, err)
	}
	exec(`DELETE FROM cores.users WHERE isu='cascade'`)
	checkResult("first", "committed", "", 200)
	visit.UserID = "owner"
	if replay, err := visits.Add(ctx, visit); err != nil || !replay.Duplicate {
		t.Fatalf("cascade replay %+v %v", replay, err)
	}
	visit.RequestID = "second"
	visit.UserID = "cascade"
	// A different FK, a trigger failure and a failed outcome write must all be retryable.
	exec(`CREATE FUNCTION fail_other_fk() RETURNS trigger LANGUAGE plpgsql AS $$
        BEGIN RAISE EXCEPTION 'test' USING ERRCODE='23503', CONSTRAINT='some_other_fkey', SCHEMA='visits', TABLE='lectures_visiting'; END $$;
        CREATE TRIGGER other_fk BEFORE INSERT ON visits.lectures_visiting FOR EACH ROW EXECUTE FUNCTION fail_other_fk()`)
	if _, err := visits.Add(ctx, visit); err == nil {
		t.Fatal("unrelated FK classified as deleted student")
	}
	checkResult("second", "pending", "", 404)
	exec(`DROP TRIGGER other_fk ON visits.lectures_visiting;
        CREATE TRIGGER storage_failure BEFORE UPDATE ON visits.observation_outcomes FOR EACH ROW EXECUTE FUNCTION fail_other_fk()`)
	if _, err := visits.Add(ctx, visit); err == nil {
		t.Fatal("failed refusal write acknowledged")
	}
	checkResult("second", "pending", "", 404)
	exec(`DROP TRIGGER storage_failure ON visits.observation_outcomes`)
	if v, err := visits.Add(ctx, visit); err != nil || v.RejectionReason != "student_missing" || v.Duplicate {
		t.Fatalf("missing student %+v %v", v, err)
	}
	checkResult("second", "rejected", "student_missing", 404)
	exec(`INSERT INTO cores.users(isu,first_name,last_name) VALUES ('cascade','B','B')`)
	if v, err := visits.Add(ctx, visit); err != nil || !v.Duplicate || v.RejectionReason != "student_missing" {
		t.Fatalf("replayed refusal %+v %v", v, err)
	}
	visit.LectureID = 10
	if _, err := visits.Add(ctx, visit); !errors.Is(err, domain.ErrInvalidObservationRun) {
		t.Fatalf("foreign run: %v", err)
	}
	visit.LectureID = 9
	visit.RequestID = "broken"
	visit.InvalidResult = true
	if v, err := visits.Add(ctx, visit); err != nil || v.RejectionReason != "invalid_result" {
		t.Fatalf("invalid result %+v %v", v, err)
	}
	checkResult("broken", "rejected", "invalid_result", 404)
	if err := runs.RequestDrain(ctx, 9, run); err != nil {
		t.Fatal(err)
	}
	checkState("stopping")
	if err := runs.FinishDrainRun(ctx, 9, run, "results", false); err != nil {
		t.Fatal(err)
	}
	checkState("cleanup_pending")
	if _, err := runs.StartDrainRun(ctx, 9, "3527f097-3231-4513-abbf-4abdd9d25a5c", "results"); !errors.Is(err, domain.ErrLectureDrainPending) {
		t.Fatal(err)
	}
	if err := runs.MarkDrainCleanup(ctx, 9, run); err != nil {
		t.Fatal(err)
	}
	checkState("completed")
	result, err := visits.GetRunObservations(ctx, "owner", 9, run)
	if err != nil || result.RejectedCount != 2 || len(result.Items) != 0 {
		t.Fatalf("unexpected attendance %+v %v", result, err)
	}
	var count int
	if err := db.QueryRow(ctx, `SELECT count(*) FROM visits.lectures_visiting`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("false visits %d %v", count, err)
	}
}
