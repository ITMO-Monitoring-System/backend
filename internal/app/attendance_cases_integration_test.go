package app

import (
	"encoding/json"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"monitoring_backend/internal/domain"
	"monitoring_backend/internal/http/handlers/visits"
	"monitoring_backend/internal/repository/postgres"
	"monitoring_backend/internal/service"
	"monitoring_backend/internal/ws"
)

type intervalCase struct {
	Name       string  `json:"name"`
	TimesUS    []int64 `json:"times_us"`
	ExpectedUS int64   `json:"expected_us"`
}

type attendanceFixtures struct {
	GapSeconds int            `json:"gap_seconds"`
	Intervals  []intervalCase `json:"intervals"`
	Replay     struct {
		Clock  time.Time `json:"clock"`
		Events []struct {
			RequestID string `json:"request_id"`
			TimeUS    int64  `json:"time_us"`
		} `json:"events"`
		ExpectedCount int   `json:"expected_count"`
		ExpectedUS    int64 `json:"expected_us"`
	} `json:"replay"`
}

func readAttendanceFixtures(t *testing.T) attendanceFixtures {
	t.Helper()
	data, err := os.ReadFile("testdata/cases.json")
	if err != nil {
		t.Fatal(err)
	}
	var f attendanceFixtures
	if err := json.Unmarshal(data, &f); err != nil {
		t.Fatal(err)
	}
	if len(f.Intervals) == 0 || f.GapSeconds != 900 || len(f.Replay.Events) != 4 || f.Replay.ExpectedCount != 3 {
		t.Fatal("incomplete attendance fixtures")
	}
	return f
}

func seedCompletedClass(t *testing.T, a *journalAPI) {
	t.Helper()
	a.exec(t, `
		UPDATE universities_data.lectures SET date='2001-12-16T14:00:00Z' WHERE id=701;
		INSERT INTO universities_data.lecture_runs(lecture_id,run_id,started_at,drain_requested_at,finished)
		SELECT id,gen_random_uuid()::text,date,date+interval '90 minutes',true
		FROM universities_data.lectures WHERE id=701;
	`)
}

func TestJournalIntervalCases(t *testing.T) {
	f := readAttendanceFixtures(t)
	a := newJournalAPI(t, nil)
	seedCompletedClass(t, a)
	// Two intervals below 0.5 seconds must add up before rounding.
	f.Intervals = append(f.Intervals, intervalCase{"sum_first", []int64{0, 400000, 800000}, 800000})
	a.exec(t, `
		WITH students AS (
			INSERT INTO cores.users(isu,first_name,last_name)
			SELECT name,'Test','Student' FROM jsonb_to_recordset($1::jsonb) AS c(name text)
			RETURNING isu
		)
		INSERT INTO universities_data.students_groups SELECT isu,'M3101' FROM students
	`, f.Intervals)
	a.exec(t, `
		WITH events AS (
			SELECT c.name, e.pos, r.run_id::uuid, r.started_at + e.us * interval '1 microsecond' AS observed_at
			FROM jsonb_to_recordset($1::jsonb) AS c(name text, times_us bigint[])
			CROSS JOIN LATERAL unnest(c.times_us) WITH ORDINALITY e(us,pos)
			CROSS JOIN universities_data.lecture_runs r WHERE r.lecture_id=701
		), marks AS (
			INSERT INTO visits.lectures_visiting(lecture_id,user_id,date,run_id)
			SELECT 701,name,min(observed_at),run_id FROM events GROUP BY name,run_id
			RETURNING user_id,run_id
		)
		INSERT INTO visits.lecture_observations(run_id,user_id,request_id,observed_at)
		SELECT m.run_id,m.user_id,m.user_id || '-' || e.pos,e.observed_at
		FROM marks m JOIN events e ON e.name=m.user_id AND e.run_id=m.run_id
	`, f.Intervals)
	j := a.journal(t, journalPath, "completed")
	if j.GapSeconds != f.GapSeconds || j.Assessment != "final" || len(j.Issues) != 0 ||
		j.ActualDurationUS == nil || *j.ActualDurationUS != 5_400_000_000 {
		t.Fatalf("unexpected interval class metadata: gap=%d assessment=%s issues=%v", j.GapSeconds, j.Assessment, j.Issues)
	}
	rows := make(map[string]visits.AttendanceRow)
	for _, row := range j.Items {
		rows[row.ISU] = row
	}
	for _, tc := range f.Intervals {
		t.Run(tc.Name, func(t *testing.T) {
			row, ok := rows[tc.Name]
			if !ok || row.DetectionCount != int64(len(tc.TimesUS)) || row.PresentUS != tc.ExpectedUS ||
				row.PresentSeconds != (tc.ExpectedUS+500_000)/1_000_000 {
				t.Fatalf("want %d detections and %d us, got %+v", len(tc.TimesUS), tc.ExpectedUS, row)
			}
			if len(tc.TimesUS) == 0 {
				if row.LastSeenAt != nil {
					t.Fatal("unexpected last_seen_at without detections")
				}
			} else if row.LastSeenAt == nil || row.LastSeenAt.Sub(j.ScheduledAt).Microseconds() != slices.Max(tc.TimesUS) {
				t.Fatalf("wrong last_seen_at: %v", row.LastSeenAt)
			}
		})
	}
}

func TestJournalObservationReplay(t *testing.T) {
	replay := readAttendanceFixtures(t).Replay
	a := newJournalAPI(t, nil)
	const run = "eeeeeeee-eeee-4eee-8eee-eeeeeeeeeeee"
	// Keep the fixture's relative times independent of the test machine's date.
	start := replay.Clock.AddDate(-25, 0, 0)
	a.exec(t, `UPDATE universities_data.lectures SET date=$1 WHERE id=701`, start)
	a.exec(t, `INSERT INTO universities_data.lecture_runs(lecture_id,run_id,started_at,drain_version,drain_queue)
		VALUES (701,$1,$2,1,'test-replay')`, run, start)

	hub := ws.NewHub(service.NewVisitService(postgres.NewLectureVisitsRepository(a.db)))
	server := httptest.NewServer(ws.Handler(hub))
	defer server.Close()
	dialer := websocket.Dialer{HandshakeTimeout: 5 * time.Second}
	conn, _, err := dialer.DialContext(t.Context(), "ws"+strings.TrimPrefix(server.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := conn.SetReadDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}
	subscribe := func(id string) {
		t.Helper()
		if err := conn.WriteJSON(map[string]string{"action": "subscribe", "lecture_id": "701", "request_id": id}); err != nil {
			t.Fatal(err)
		}
		var ack struct {
			Type      string `json:"type"`
			RequestID string `json:"request_id"`
		}
		if err := conn.ReadJSON(&ack); err != nil || ack.Type != "subscribed" || ack.RequestID != id {
			t.Fatalf("expected subscription %q, got %+v (%v)", id, ack, err)
		}
	}
	subscribe("ready")
	want := make(map[string]time.Time)
	for i, event := range replay.Events {
		if i == len(replay.Events)-1 {
			// The last distinct result arrives while draining, but was observed before stop.
			a.exec(t, `UPDATE universities_data.lecture_runs SET drain_requested_at=started_at+interval '1 minute' WHERE lecture_id=701`)
		}
		want[event.RequestID] = start.Add(time.Duration(event.TimeUS) * time.Microsecond)
		if err := hub.RecordObservation(t.Context(), domain.LectureVisit{
			LectureID: 701, UserID: "001001", RunID: run, RequestID: event.RequestID, Date: want[event.RequestID],
		}); err != nil {
			t.Fatal(err)
		}
	}
	type observation struct {
		LectureID    int64     `json:"lecture_id"`
		RunID        string    `json:"run_id"`
		RequestID    string    `json:"request_id"`
		AttendanceID int64     `json:"attendance_id"`
		ObservedAt   time.Time `json:"observed_at"`
	}
	live := make([]observation, replay.ExpectedCount)
	for i := range live {
		if err := conn.ReadJSON(&live[i]); err != nil {
			t.Fatal(err)
		}
	}
	// This acknowledgement is queued after all notifications. An extra duplicate
	// would be read in its place, without relying on a timeout to prove absence.
	subscribe("after-replay")
	path := "/api/visits/teacher/lectures/701/runs/" + run + "/observations"
	a.get(t, path, a.student, 403)
	a.get(t, path, a.other, 404)
	type history struct {
		State string        `json:"state"`
		Items []observation `json:"observations"`
	}
	stopping := decodeAttendance[history](t, a.get(t, path, a.owner, 200))
	a.exec(t, `UPDATE universities_data.lecture_runs SET finished=true WHERE lecture_id=701`)
	snapshot := decodeAttendance[history](t, a.get(t, path, a.owner, 200))
	if stopping.State != "stopping" || snapshot.State != "completed" || len(stopping.Items) != len(snapshot.Items) {
		t.Fatalf("unexpected stop transition: %+v -> %+v", stopping, snapshot)
	}
	for source, items := range map[string][]observation{"REST": snapshot.Items, "WS": live} {
		if len(items) != replay.ExpectedCount {
			t.Fatalf("%s: got %d events", source, len(items))
		}
		seen := make(map[string]bool)
		for _, item := range items {
			observedAt, ok := want[item.RequestID]
			if item.LectureID != 701 || item.RunID != run || item.AttendanceID <= 0 || item.AttendanceID != live[0].AttendanceID ||
				!ok || seen[item.RequestID] || !item.ObservedAt.Equal(observedAt) {
				t.Fatalf("%s: unexpected event %+v", source, item)
			}
			seen[item.RequestID] = true
		}
	}
	j := a.journal(t, journalPath+"?run_id="+run, "completed")
	if j.Assessment != "final" || j.ActualDurationUS == nil || *j.ActualDurationUS != 60_000_000 {
		t.Fatalf("unexpected replay assessment %s, issues %v", j.Assessment, j.Issues)
	}
	for _, row := range j.Items {
		if row.ISU == "001001" {
			if row.DetectionCount != int64(replay.ExpectedCount) || row.PresentUS != replay.ExpectedUS {
				t.Fatalf("incorrect replay total: %+v", row)
			}
			return
		}
	}
	t.Fatal("replayed student missing from journal")
}

func TestJournalHundredStudentsNinetyMinutes(t *testing.T) {
	tracer := &journalQueries{}
	a := newJournalAPI(t, tracer)
	seedCompletedClass(t, a)
	a.exec(t, `
		WITH students AS (
			INSERT INTO cores.users(isu,first_name,last_name)
			SELECT 'load-' || n,'Synthetic','Student' FROM generate_series(1,100) n RETURNING isu
		)
		INSERT INTO universities_data.students_groups SELECT isu,'M3101' FROM students;
		INSERT INTO visits.lectures_visiting(lecture_id,user_id,date,run_id)
		SELECT 701,u.isu,r.started_at,r.run_id::uuid
		FROM cores.users u CROSS JOIN universities_data.lecture_runs r
		WHERE u.isu LIKE 'load-%' AND r.lecture_id=701;
		INSERT INTO visits.lecture_observations(run_id,user_id,request_id,observed_at)
		SELECT v.run_id,v.user_id,v.user_id || '-' || n,v.date+n*interval '30 seconds'
		FROM visits.lectures_visiting v CROSS JOIN generate_series(0,180) n WHERE v.lecture_id=701;
	`)
	tracer.count.Store(0)
	j := a.journal(t, journalPath, "completed")
	queries := tracer.count.Load()
	if queries != 3 || len(j.Items) != 105 || j.OutsideCount != 0 || j.Assessment != "final" ||
		j.ActualDurationUS == nil || *j.ActualDurationUS != 5_400_000_000 {
		t.Fatalf("got %d queries, %d rows, assessment %s, issues %v", queries, len(j.Items), j.Assessment, j.Issues)
	}
	measured := make(map[string]bool)
	for _, row := range j.Items {
		if strings.HasPrefix(row.ISU, "load-") {
			measured[row.ISU] = true
			if row.DetectionCount != 181 || row.PresentUS != 5_400_000_000 || row.PresentSeconds != 5400 ||
				row.LastSeenAt == nil || row.LastSeenAt.Sub(j.ScheduledAt) != 90*time.Minute {
				t.Fatalf("incorrect 90-minute result: %+v", row)
			}
		} else if row.DetectionCount != 0 || row.LastSeenAt != nil || row.PresentUS != 0 {
			t.Fatalf("unexpected detection for fixture student: %+v", row)
		}
	}
	if len(measured) != 100 {
		t.Fatalf("got %d measured students", len(measured))
	}
	t.Logf("%d students × 181 observations, %d roster rows, %d queries excluding BEGIN/COMMIT", len(measured), len(j.Items), queries)
}
