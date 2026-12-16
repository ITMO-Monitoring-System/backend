package app

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"monitoring_backend/internal/auth"
	"monitoring_backend/internal/config"
	"monitoring_backend/internal/domain"
	"monitoring_backend/internal/http/handlers/visits"
	"monitoring_backend/internal/repository/postgres"
	"monitoring_backend/internal/testutil"
)

const journalPath = "/api/visits/teacher/lectures/701/journal"
const reportPath = "/api/visits/teacher/41/report"

type journalAPI struct {
	db                    *pgxpool.Pool
	handler               http.Handler
	owner, other, student string
}

func newJournalAPI(t *testing.T, tracer pgx.QueryTracer) *journalAPI {
	t.Helper()
	return journalTestAPI(t, tracer, false)
}

func journalTestAPI(t *testing.T, tracer pgx.QueryTracer, fixedClock bool) *journalAPI {
	t.Helper()
	db := testutil.NewLectureDB(t, t.Context(), "../../migrations")
	api := &journalAPI{db: db}
	api.exec(t, `
        INSERT INTO cores.users VALUES
            ('teacher','Test','Teacher',NULL), ('other','Test','Other',NULL),
            ('001001','Вера','Андреева','Олеговна'), ('001002','Антон','Белов','Ильич'),
            ('001003','Мария','Волкова',NULL), ('001004','Пётр','Громов','Петрович'),
            ('001005','Пётр','Громов','Петрович'), ('009999','Test','Outsider',NULL);
        INSERT INTO universities_data.departments (id,code,name) VALUES (1,'TEST','Test');
        INSERT INTO universities_data.groups VALUES ('M3101',1),('M3102',1),('M3103',1);
        INSERT INTO universities_data.students_groups VALUES
            ('001001','M3101'),('001002','M3101'),('001003','M3101'),('001004','M3102'),('001005','M3102');
        INSERT INTO universities_data.subjects VALUES (41,'Физика');
        INSERT INTO universities_data.lectures (id, date, subject_id, teacher_id) VALUES
            (701,'2026-12-16T13:55:00Z',41,'teacher'),(702,now() - interval '1 day',41,'other');
        INSERT INTO universities_data.lectures_groups (lecture_id, group_id) VALUES (701,'M3103'),(701,'M3102'),(701,'M3101');
    `)
	jwt := auth.NewJWTManager("journal-test", 5*time.Minute)
	token := func(isu, role string) string {
		t.Helper()
		value, err := jwt.Generate(isu, role)
		if err != nil {
			t.Fatal(err)
		}
		return value
	}
	api.owner, api.other, api.student = token("teacher", "teacher"), token("other", "teacher"), token("001001", "student")
	if tracer != nil || fixedClock {
		cfg := db.Config()
		if fixedClock {
			// Only the app connections in this disposable database see a fixed
			// transaction_timestamp(). Neither HTTP bodies nor durations are patched.
			api.exec(t, `CREATE SCHEMA fixture;
				CREATE TABLE fixture.clock (instant timestamptz NOT NULL);
				INSERT INTO fixture.clock VALUES ('2026-12-16T14:18:20Z');
				CREATE FUNCTION fixture.transaction_timestamp() RETURNS timestamptz
					LANGUAGE sql STABLE AS 'SELECT instant FROM fixture.clock'`)
			cfg.ConnConfig.RuntimeParams["search_path"] = "fixture,pg_catalog,public"
		}
		cfg.ConnConfig.Tracer = tracer
		var err error
		db, err = pgxpool.NewWithConfig(t.Context(), cfg)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(db.Close)
	}
	cfg := &config.Config{LectureTimeZones: config.LectureTimeZones{Rooms: map[string]string{"Test East": "Asia/Yekaterinburg", "Test West": "Europe/Kaliningrad", "Test DST": "Europe/Berlin"}}}
	api.handler = New(cfg, db, jwt).server.Handler
	return api
}

func (a *journalAPI) exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	if _, err := a.db.Exec(t.Context(), sql, args...); err != nil {
		t.Fatal(err)
	}
}

func (a *journalAPI) get(t *testing.T, path, token string, want int) []byte {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	w := httptest.NewRecorder()
	a.handler.ServeHTTP(w, req)
	if w.Code != want {
		t.Fatalf("%s: want %d, got %d: %.500s", path, want, w.Code, w.Body.String())
	}
	if strings.Contains(path, "/journal") && w.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("journal must not be cached")
	}
	return w.Body.Bytes()
}

func (a *journalAPI) journal(t *testing.T, path, state string) visits.LectureJournal {
	t.Helper()
	var result visits.LectureJournal
	if err := json.Unmarshal(a.get(t, path, a.owner, 200), &result); err != nil {
		t.Fatal(err)
	}
	if result.State != state || result.Items == nil || result.Groups == nil {
		t.Fatalf("%s: want %s and non-null arrays, got %s (%d items, %d groups)", path, state, result.State, len(result.Items), len(result.Groups))
	}
	return result
}

func (a *journalAPI) report(t *testing.T, query string) visits.TeacherReport {
	t.Helper()
	var result visits.TeacherReport
	if err := json.Unmarshal(a.get(t, reportPath+query, a.owner, 200), &result); err != nil {
		t.Fatal(err)
	}
	return result
}

// Compare the wire format, including missing/extra fields, nulls and JSON types.
// Normalize only equivalent RFC3339 offsets. The live clock is checked separately.
func journalJSON(t *testing.T, body []byte) map[string]any {
	t.Helper()
	var obj map[string]any
	if err := json.Unmarshal(body, &obj); err != nil {
		t.Fatal(err)
	}
	normalize := func(m map[string]any) {
		for k, v := range m {
			if s, ok := v.(string); ok {
				if stamp, err := time.Parse(time.RFC3339Nano, s); err == nil {
					m[k] = stamp.UTC().Format(time.RFC3339Nano)
				}
			}
		}
	}
	normalize(obj)
	if run, ok := obj["run"].(map[string]any); ok {
		normalize(run)
	}
	items, ok := obj["items"].([]any)
	if !ok {
		t.Fatalf("expected items array: %s", body)
	}
	for _, item := range items {
		row, ok := item.(map[string]any)
		if !ok {
			t.Fatalf("expected attendance row: %v", item)
		}
		normalize(row)
	}
	return obj
}

func TestLectureJournalExamples(t *testing.T) {
	a := journalTestAPI(t, nil, true)
	ctx := t.Context()
	var example struct {
		Inputs struct {
			Runs         []visits.JournalRun
			Observations []struct {
				RunID string `json:"run_id"`
				ISU   string
				Times []time.Time
			}
			Completed visits.JournalRun `json:"completed_variant"`
		}
		Responses map[string]json.RawMessage
	}
	data, err := os.ReadFile("testdata/journal-examples.json")
	if err != nil {
		t.Fatal(err)
	}
	if err = json.Unmarshal(data, &example); err != nil {
		t.Fatal(err)
	}
	in := example.Inputs
	repo := postgres.NewLectureVisitsRepository(a.db)
	for _, run := range in.Runs {
		a.exec(t, `INSERT INTO universities_data.lecture_runs
            (lecture_id,run_id,started_at,drain_version,drain_queue) VALUES (701,$1,$2,1,'test-queue')`,
			run.RunID, run.StartedAt)
		for _, series := range in.Observations {
			if series.RunID != run.RunID {
				continue
			}
			for i, stamp := range series.Times {
				visit := domain.LectureVisit{LectureID: 701, UserID: series.ISU, RunID: run.RunID, Date: stamp, RequestID: fmt.Sprintf("%s-%d", series.ISU, i)}
				saved, err := repo.Add(ctx, visit)
				if err != nil || saved.Duplicate || saved.RejectionReason != "" {
					t.Fatalf("save: %+v %v", saved, err)
				}
				duplicate, err := repo.Add(ctx, visit)
				if err != nil || !duplicate.Duplicate || saved.AttendanceID != duplicate.AttendanceID {
					t.Fatalf("replay: %+v %v", duplicate, err)
				}
			}
		}
		if run.DrainRequestedAt != nil {
			a.exec(t, `UPDATE universities_data.lecture_runs SET drain_requested_at=$1,finished=true,drain_cleanup_done=true WHERE run_id=$2`, run.DrainRequestedAt, run.RunID)
		}
	}
	check := func(name, path string) visits.LectureJournal {
		t.Helper()

		body := a.get(t, path, a.owner, 200)
		var j visits.LectureJournal
		if err := json.Unmarshal(body, &j); err != nil {
			t.Fatal(err)
		}
		got, want := journalJSON(t, body), journalJSON(t, example.Responses[name])
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("%s: got %s, want %s", name, body, example.Responses[name])
		}
		t.Logf("journal-example %s %s", name, body)
		return j
	}
	current := journalPath + "?run_id=" + in.Completed.RunID
	check("active_run", current)
	if j := a.journal(t, journalPath, "running"); j.Run != nil || j.RunCount != 2 {
		t.Fatal("lecture selected an implicit run")
	}
	first := a.journal(t, journalPath+"?run_id="+in.Runs[0].RunID, "completed")
	if first.OutsideCount != 0 || first.RunCount != 2 || first.Items[0].PresentSeconds != 60 || first.Items[4].DetectionCount != 1 {
		t.Fatalf("first run: %+v", first)
	}
	a.exec(t, `UPDATE universities_data.lecture_runs SET finished=true,drain_requested_at=$1 WHERE run_id=$2`, in.Completed.DrainRequestedAt, in.Completed.RunID)
	a.exec(t, `UPDATE fixture.clock SET instant='2026-12-16T14:18:27Z'`)
	check("completed_run", current)
	all := check("completed_lecture", journalPath)

	query := "?date_from=" + all.ScheduledAt.UTC().Format("2006-01-02") + "&date_to=" + all.ScheduledAt.UTC().Format("2006-01-02")
	report := a.report(t, query+"&gap_seconds=900")
	if report.GapSeconds != 900 || report.CustomGap || len(report.Lectures) != 1 || !reflect.DeepEqual(report.Lectures[0].TeacherAssessment, all.TeacherAssessment) || report.Lectures[0].TimeZone != all.TimeZone || report.Lectures[0].DurationMinutes != all.DurationMinutes ||
		!reflect.DeepEqual(report.Lectures[0].Groups, all.Groups) || !reflect.DeepEqual(report.Items, all.Items) {
		t.Fatalf("journal vs report: %+v", report)
	}
	for _, sample := range []struct{ name, path, token string }{
		{"student", "/api/visits/lectures/41" + query + "&gap_seconds=1", a.student},
		{"period", reportPath + query, a.owner},
		{"catalog", "/api/teachers/teacher/lectures?from=2026-12-16&to=2026-12-16", a.owner},
	} {
		t.Logf("api-sample %s %s", sample.name, a.get(t, sample.path, sample.token, 200))
	}
	for gap, want := range map[string][2]int64{"": {1130, 121}, "&gap_seconds=120": {240, 0}, "&gap_seconds=180": {240, 121}, "&gap_seconds=90": {120, 0}} {
		whatIf := a.report(t, query+gap)
		if whatIf.CustomGap != (gap != "") {
			t.Errorf("custom_gap: %q", gap)
		}
		items := whatIf.Items
		if items[0].PresentSeconds != want[0] || items[3].PresentSeconds != want[1] {
			t.Errorf("gap %q: %+v", gap, items)
		}
	}
}

type journalQueries struct{ count atomic.Int32 }

func (q *journalQueries) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if !strings.HasPrefix(data.SQL, "begin") && data.SQL != "commit" {
		q.count.Add(1)
	}
	return ctx
}
func (*journalQueries) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func TestLectureJournalAccess(t *testing.T) {
	a := newJournalAPI(t, nil)
	const otherRun = "33333333-3333-4333-8333-333333333333"
	a.exec(t, `INSERT INTO universities_data.lecture_runs (lecture_id,run_id) VALUES (702,$1)`, otherRun)
	a.get(t, journalPath, "", 401)
	a.get(t, journalPath, "invalid", 401)
	a.get(t, journalPath, a.student, 403)
	a.get(t, journalPath+"?run_id=", a.owner, 400)
	a.get(t, "/api/visits/lectures/41", a.owner, 403)
	for _, path := range []string{reportPath, "/api/visits/teacher/41/lectures", "/api/visits/teacher/701/groups", "/api/visits/teacher/701/M3101/students"} {
		a.get(t, path, a.student, 403)
	}
	a.get(t, "/api/visits/teacher/701/groups", a.other, 404)
	a.get(t, "/api/visits/teacher/701/M3101/students", a.other, 404)
	a.get(t, "/api/visits/teacher/701/unknown/students", a.owner, 404)
	for _, tc := range []struct{ path, token string }{
		{journalPath, a.other},
		{strings.Replace(journalPath, "701", "702", 1), a.owner},
		{strings.Replace(journalPath, "701", "9223372036854775807", 1), a.owner},
		{journalPath + "?run_id=" + otherRun, a.owner},
		{journalPath + "?run_id=44444444-4444-4444-8444-444444444444", a.owner},
	} {
		if body := a.get(t, tc.path, tc.token, 404); strings.TrimSpace(string(body)) != `{"error":"not_found"}` {
			t.Fatalf("unexpected 404 body %s", body)
		}
	}
	// A query failure after checking ownership must not return an empty journal.
	a.exec(t, `ALTER VIEW visits.lecture_observation_history RENAME TO unavailable_history`)
	if body := a.get(t, journalPath, a.owner, 500); strings.Contains(string(body), "history") {
		t.Fatalf("database error disclosed: %s", body)
	}
}

func TestLectureJournalStates(t *testing.T) {
	a := newJournalAPI(t, nil)
	ctx := t.Context()
	a.exec(t, `UPDATE universities_data.lectures SET date=now()+interval '1 day' WHERE id=701`)
	j := a.journal(t, journalPath, "scheduled")
	if j.Assessment != "not_started" || j.ActualDurationUS != nil || j.RunCount != 0 || j.Run != nil || len(j.Items) != 5 || j.Items[0].LastSeenAt != nil {
		t.Fatalf("scheduled: %+v", j)
	}

	futureQuery := "?date_to=" + j.ScheduledAt.AddDate(0, 0, 1).UTC().Format(time.RFC3339)
	if report := a.report(t, futureQuery); len(report.Lectures) > 0 {
		t.Fatal("future unstarted or foreign lecture in report")
	}
	runs := postgres.NewLectureRepository(a.db)
	const run = "11111111-1111-4111-8111-111111111111"
	const path = journalPath + "?run_id=" + run
	const queue = "synthetic"
	if _, err := runs.StartDrainRun(ctx, 701, run, queue); err != nil {
		t.Fatal(err)
	}
	active := a.journal(t, path, "running")
	if active.Run == nil || active.Run.StartedAt.After(active.ServerNow) || !active.ScheduledAt.After(active.ServerNow) {
		t.Fatalf("early start: %+v", active)
	}
	a.journal(t, journalPath, "running")
	if active.ActualDurationUS == nil || *active.ActualDurationUS != active.ServerNow.Sub(active.Run.StartedAt).Microseconds() || active.Assessment != "provisional" {
		t.Fatalf("server clock and duration diverged: %+v", active)
	}
	if report := a.report(t, futureQuery); len(report.Lectures) != 1 || report.Lectures[0].Assessment != "provisional" {
		t.Fatal("early start not visible in explicitly selected period")
	}

	var boundary time.Time
	for i := range 2 {
		if err := runs.RequestDrain(ctx, 701, run); err != nil {
			t.Fatal(err)
		}
		stopping := a.journal(t, path, "stopping")
		stop := stopping.Run.DrainRequestedAt
		if stop == nil || stop.Before(active.Run.StartedAt) || stop.After(stopping.ServerNow) || (i == 1 && !stop.Equal(boundary)) {
			t.Fatalf("drain request %d: %+v", i, stopping.Run)
		}
		if stopping.ActualDurationUS == nil || *stopping.ActualDurationUS != stop.Sub(active.Run.StartedAt).Microseconds() {
			t.Fatal("timer still running after stop")
		}
		boundary = *stop
	}
	a.journal(t, journalPath, "stopping")
	if err := runs.FinishDrainRun(ctx, 701, run, queue, false); err != nil {
		t.Fatal(err)
	}
	if j := a.journal(t, path, "completed"); j.Run.DrainRequestedAt == nil || !j.Run.DrainRequestedAt.Equal(boundary) {
		t.Fatalf("completion changed the first stop time: %+v", j.Run)
	}
	if complete := a.journal(t, journalPath, "completed"); complete.Assessment != "incomplete" || !reflect.DeepEqual(complete.Issues, []string{"no_observations"}) || complete.ActualDurationUS == nil || *complete.ActualDurationUS != boundary.Sub(active.Run.StartedAt).Microseconds() {
		t.Fatalf("no observations: %+v", complete)
	}
	if err := runs.MarkDrainCleanup(ctx, 701, run); err != nil {
		t.Fatal(err)
	}

	const aborted = "22222222-2222-4222-8222-222222222222"
	if _, err := runs.StartDrainRun(ctx, 701, aborted, queue); err != nil {
		t.Fatal(err)
	}
	repo := postgres.NewLectureVisitsRepository(a.db)
	for range 2 {
		result, err := repo.Add(ctx, domain.LectureVisit{LectureID: 701, RunID: aborted, RequestID: "invalid", InvalidResult: true})
		if err != nil || result.RejectionReason != "invalid_result" {
			t.Fatalf("rejection: %+v %v", result, err)
		}
	}
	if err := runs.FinishDrainRun(ctx, 701, aborted, queue, true); err != nil {
		t.Fatal(err)
	}
	interrupted := a.journal(t, journalPath+"?run_id="+aborted, "interrupted")
	if interrupted.Assessment != "incomplete" || interrupted.ActualDurationUS == nil || !reflect.DeepEqual(interrupted.Issues, []string{"interrupted", "rejected"}) || interrupted.Run.InterruptedAt == nil || !interrupted.Run.InterruptedAt.After(interrupted.Run.StartedAt) ||
		interrupted.Run.DrainRequestedAt != nil || interrupted.RunCount != 2 || interrupted.RejectedCount != 1 || interrupted.InterruptedCount != 1 || interrupted.OutsideCount != 0 {
		t.Fatalf("interrupted: %+v %+v", interrupted, interrupted.Run)
	}
	mixed := a.journal(t, journalPath, "completed")
	if mixed.InterruptedCount != 1 || mixed.RejectedCount != 1 || mixed.RunCount != 2 || mixed.Run != nil || mixed.Items[0].DetectionCount != 0 {
		t.Fatalf("mixed: %+v", mixed)
	}
	if first := a.journal(t, path, "completed"); first.RejectedCount != 0 || first.InterruptedCount != 0 || first.RunCount != 2 {
		t.Fatalf("wrong scope: %+v", first)
	}
	a.exec(t, `UPDATE universities_data.lecture_runs SET interrupted=true,interrupted_at=started_at,
            drain_requested_at=NULL,drain_cleanup_done=false WHERE run_id=$1`, run)
	if j := a.journal(t, path, "interrupted"); j.Run.InterruptedAt != nil || j.ActualDurationUS != nil {
		t.Fatal("migration placeholder became a measured end time")
	}
	if j := a.journal(t, journalPath, "interrupted"); j.InterruptedCount != 2 {
		t.Fatalf("all interrupted: %+v", j)
	}
}

func TestLectureJournalHistoryAndZones(t *testing.T) {
	a := newJournalAPI(t, nil)
	a.exec(t, `
        UPDATE universities_data.lectures SET date='2001-12-16T21:00:00Z', duration_minutes=75 WHERE id=701;
        INSERT INTO universities_data.lectures(id,date,room,subject_id,teacher_id)
            VALUES (703,'2001-12-17T00:00:00Z','Test East',41,'teacher'),(704,'2001-12-17T21:00:00Z','',41,'teacher');
        INSERT INTO visits.lectures_visiting (lecture_id,user_id,date) VALUES
            (701,'001001','2001-12-16T23:59:59.600Z'),(701,'001001','2001-12-17T00:00:00Z'),
            (701,'001001','2001-12-17T00:00:00Z'),(701,'001001','2001-12-17T00:00:00.400Z'),
            (701,'009999','2001-12-16T21:05:00Z'),(701,'009999','2001-12-16T21:05:10Z');
    `)
	j := a.journal(t, journalPath, "completed")
	row := j.Items[0]
	if j.Run != nil || j.RunCount != 0 || j.OutsideCount != 1 || j.DurationMinutes != 75 || j.TimeZone != "Europe/Moscow" ||
		j.ActualDurationUS != nil || j.Assessment != "incomplete" || row.DetectionCount != 4 || row.PresentSeconds != 0 || row.LastSeenAt == nil || row.LastSeenAt.UTC().Format(time.RFC3339Nano) != "2001-12-17T00:00:00.4Z" {
		t.Fatalf("legacy history and rounding across UTC midnight: %+v", j)
	}
	empty := a.journal(t, strings.Replace(journalPath, "701", "703", 1), "scheduled")
	if len(empty.Groups) != 0 || len(empty.Items) != 0 || empty.TimeZone != "Asia/Yekaterinburg" {
		t.Fatalf("empty lecture: %+v", empty)
	}
	if recent := a.report(t, ""); len(recent.Lectures) != 0 {
		t.Fatal("old and foreign lectures should be outside default period")
	}
	const day = "?date_from=2001-12-17T00:00:00%2B03:00&date_to=2001-12-18T00:00:00%2B03:00&gap_seconds=120"
	report := a.report(t, day)
	if len(report.Lectures) != 2 || report.Lectures[0].TimeZone != j.TimeZone || report.Lectures[0].DurationMinutes != 75 ||
		report.Lectures[1].TimeZone != empty.TimeZone || report.Lectures[1].LectureID != 703 || !reflect.DeepEqual(j.Items, report.Items) {
		t.Fatalf("local date range: %+v", report)
	}
	body := a.get(t, reportPath+day, a.owner, 200)
	if !strings.Contains(string(body), `"last_seen_at":null`) {
		t.Fatal("missing explicit null in report")
	}
	a.exec(t, `DELETE FROM universities_data.lectures_groups WHERE lecture_id=701 AND group_id<>'M3103'`)
	none := a.journal(t, journalPath, "completed")
	if none.OutsideCount != 2 || len(none.Items) != 0 || !reflect.DeepEqual(none.Groups, []string{"M3103"}) {
		t.Fatalf("empty group: %+v", none)
	}
}

func TestLectureJournalLargeRoster(t *testing.T) {
	tracer := &journalQueries{}
	a := newJournalAPI(t, tracer)
	a.exec(t, `UPDATE universities_data.lectures SET date=now()-interval '1 hour' WHERE id=701`)
	check := func(size int) {
		t.Helper()
		tracer.count.Store(0)
		j := a.journal(t, journalPath, "scheduled")
		n := tracer.count.Load()
		t.Logf("%d students, %d queries excluding BEGIN/COMMIT", len(j.Items), n)
		if len(j.Items) != size || n != 3 {
			t.Fatalf("expected %d students in three queries", size)
		}
	}
	check(5)
	a.exec(t, `WITH students AS (
        INSERT INTO cores.users(isu,first_name,last_name)
        SELECT 'large-' || n,'Synthetic','Student' FROM generate_series(1,49995) n RETURNING isu
    )
    INSERT INTO universities_data.students_groups SELECT isu, 'M3101' FROM students`)
	if report := a.report(t, ""); len(report.Items) != 50000 {
		t.Fatalf("report size at limit: %d", len(report.Items))
	}
	a.exec(t, `INSERT INTO universities_data.students_groups VALUES ('009999','M3101')`)
	check(50001)
	if body := a.get(t, reportPath, a.owner, 400); !strings.Contains(string(body), domain.ErrReportTooLarge.Error()) || strings.Contains(string(body), `"items"`) {
		t.Fatalf("oversized report: %.200s", body)
	}
}
