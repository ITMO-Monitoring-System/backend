package app

import (
	"encoding/json"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"

	"monitoring_backend/internal/http/handlers/visits"
)

func decodeAttendance[T any](t *testing.T, data []byte) T {
	t.Helper()
	var result T
	if err := json.Unmarshal(data, &result); err != nil {
		t.Fatal(err)
	}
	return result
}

// Relative microseconds reconstructed from gap_est_s, not production timestamps.
// The first 0.704482 s and the tail after the last mark are never credited.
func TestLecture25Reconstruction(t *testing.T) {
	a := journalTestAPI(t, nil, true)
	data, err := os.ReadFile("testdata/lecture-25-offsets.json")
	if err != nil {
		t.Fatal(err)
	}
	offsets := decodeAttendance[[]int64](t, data)
	var old int64
	for i := 1; i < len(offsets); i++ {
		d := offsets[i] - offsets[i-1]
		if d > 0 && d <= 1_000_000 {
			old += d
		}
	}
	if len(offsets) != 54 || offsets[0] != 704482 || old != 6155254 {
		t.Fatalf("bad timeline, old policy %d us", old)
	}
	a.exec(t, `
		UPDATE fixture.clock SET instant='2026-12-16T15:00:00Z';
		UPDATE universities_data.lectures SET date='2026-12-16T14:09:00Z' WHERE id=701;
		INSERT INTO universities_data.lecture_runs(lecture_id,run_id,started_at,drain_requested_at,finished)
			VALUES (701,'11111111-1111-4111-8111-111111111111','2026-12-16T14:09:00Z','2026-12-16T14:27:20.55Z',true);
		INSERT INTO visits.lectures_visiting(lecture_id,run_id,user_id,date)
			VALUES (701,'11111111-1111-4111-8111-111111111111','001001','2026-12-16T14:09:00Z')`)
	a.exec(t, `INSERT INTO visits.lecture_observations(run_id,user_id,request_id,observed_at)
		SELECT '11111111-1111-4111-8111-111111111111','001001',n::text,'2026-12-16T14:09:00Z'::timestamptz+d*interval '1 microsecond'
		FROM unnest($1::bigint[]) WITH ORDINALITY AS t(d,n)`, offsets)
	const day = "?date_from=2026-12-16&date_to=2026-12-16"
	j := a.journal(t, journalPath, "completed")
	m := j.Items[0].Measurements
	if j.GapSeconds != 900 || j.Assessment != "final" || j.ActualDurationUS == nil || *j.ActualDurationUS != 1100550000 ||
		m.PresentUS != 1095448712 || m.PresentSeconds != 1095 || m.DetectionCount != 54 || m.LastSeenAt == nil {
		t.Fatalf("reconstruction: %+v", j)
	}
	t.Logf("54 matches, 1s: %d us, 900s: %d/%d us (%.6f%%)", old, m.PresentUS, *j.ActualDurationUS, 100*float64(m.PresentUS)/float64(*j.ActualDurationUS))
	for _, param := range []string{"", "&gap_seconds=1", "&gap_seconds=0", "&gap_seconds=0.1", "&gap_seconds=abc", "&gap_seconds=5&gap_seconds=30"} {
		data := a.get(t, "/api/visits/lectures/41"+day+param, a.student, 200)
		p := decodeAttendance[visits.GetStudentLecturesBySubjectResponse](t, data)
		if p.ISU != "001001" || p.Meta.Total != 1 || len(p.Items) != 1 || p.Snapshot != j.Snapshot ||
			!reflect.DeepEqual(p.Items[0].Measurements, m) || !reflect.DeepEqual(p.Items[0].LectureAssessment, j.LectureAssessment) {
			t.Fatalf("%q: %s", param, data)
		}
		for _, key := range []string{"rejected_count", "interrupted_count", "outside_count", "last_name", "001002", "request_id"} {
			if strings.Contains(string(data), key) {
				t.Fatalf("teacher field %s in profile", key)
			}
		}
	}
	teacher := decodeAttendance[visits.GetTeacherLecturesResponse](t, a.get(t, "/api/visits/teacher/41/lectures"+day, a.owner, 200))
	groups := decodeAttendance[visits.GetLectureGroupsResponse](t, a.get(t, "/api/visits/teacher/701/groups", a.owner, 200))
	group := decodeAttendance[visits.GetLectureGroupStudentsResponse](t, a.get(t, "/api/visits/teacher/701/M3101/students?gap_seconds=1", a.owner, 200))
	if len(teacher.Items) != 1 || teacher.Meta.Total != 1 || len(group.Items) != 3 || group.Meta.Total != 3 || group.Items[0].ISU != "001001" ||
		!reflect.DeepEqual(group.Items[0].Measurements, m) || teacher.Snapshot != j.Snapshot || groups.Snapshot != j.Snapshot || group.Snapshot != j.Snapshot {
		t.Fatal("legacy pages disagree with journal")
	}
	for _, meta := range []visits.TeacherAssessment{teacher.Items[0].TeacherAssessment, groups.TeacherAssessment, group.TeacherAssessment} {
		if !reflect.DeepEqual(meta, j.TeacherAssessment) {
			t.Fatalf("metadata mismatch: %+v", meta)
		}
	}
	for param, want := range map[string]int64{"": 1095448712, "&gap_seconds=30": 71053956, "&gap_seconds=120": 1095448712, "&gap_seconds=180": 1095448712, "&gap_seconds=900": 1095448712} {
		r := a.report(t, day+param)
		if len(r.Lectures) != 1 || len(r.Items) != 5 || r.Items[0].PresentUS != want || !reflect.DeepEqual(r.Lectures[0].TeacherAssessment, j.TeacherAssessment) ||
			r.CustomGap != (param != "" && param != "&gap_seconds=900") {
			t.Fatalf("report %q: %+v", param, r)
		}
	}
}

// A historical registration may use a blank text ID with a separate UUID.
// Two runs with a short pause contribute two separate intervals, rounded once.
func TestLectureRunBoundaries(t *testing.T) {
	a := journalTestAPI(t, nil, true)
	a.exec(t, `
		INSERT INTO universities_data.lecture_runs(lecture_id,run_id,legacy_attendance_run_id,started_at,drain_requested_at,finished) VALUES
		(701,'','11111111-1111-4111-8111-111111111111','2026-12-16T14:00:00Z','2026-12-16T14:01:00Z',true),
		(701,'22222222-2222-4222-8222-222222222222',NULL,'2026-12-16T14:02:00Z','2026-12-16T14:03:00Z',true);
		INSERT INTO visits.lectures_visiting(lecture_id,user_id,date,run_id)
		SELECT lecture_id,'001001',started_at,COALESCE(legacy_attendance_run_id,run_id::uuid) FROM universities_data.lecture_runs;
		INSERT INTO visits.lecture_observations(run_id,user_id,request_id,observed_at)
		SELECT run_id,user_id,n::text,date+n*interval '0.4 second' FROM visits.lectures_visiting CROSS JOIN generate_series(0,1) n`)
	const first = journalPath + "?run_id=11111111-1111-4111-8111-111111111111"
	const second = journalPath + "?run_id=22222222-2222-4222-8222-222222222222"
	for _, path := range []string{first, second, journalPath} {
		j := a.journal(t, path, "completed")
		n, seconds := int64(1), int64(0)
		if path == journalPath {
			n, seconds = 2, 1
		}
		if j.ActualDurationUS == nil || *j.ActualDurationUS != n*60000000 || j.Assessment != "final" || j.Items[0].PresentUS != n*400000 || j.Items[0].PresentSeconds != seconds || j.Items[0].DetectionCount != n*2 {
			t.Fatalf("sum: %+v", j)
		}
	}
	check := func(issue string, duration int64) {
		t.Helper()
		j := a.journal(t, journalPath, "completed")
		if j.Assessment != "incomplete" || !slices.Contains(j.Issues, issue) || (duration == 0 && j.ActualDurationUS != nil) || (duration > 0 && (j.ActualDurationUS == nil || *j.ActualDurationUS != duration)) {
			t.Fatalf("%s: %+v", issue, j)
		}
		if good := a.journal(t, second, "completed"); good.Assessment != "final" || good.Items[0].PresentUS != 400000 {
			t.Fatal("other run contaminated selection")
		}
	}
	for _, tc := range []struct{ end, issue string }{
		{"2026-12-16T14:02:01Z", "overlap"}, {"2026-12-16T13:59:59Z", "invalid_bounds"}, {"2026-12-16T15:00:00Z", "invalid_bounds"},
		{"", "missing_bounds"},
	} {
		a.exec(t, `UPDATE universities_data.lecture_runs SET drain_requested_at=NULLIF($1::text,'')::timestamptz WHERE run_id=''`, tc.end)
		check(tc.issue, 0)
	}
	a.exec(t, `UPDATE universities_data.lecture_runs SET interrupted=true,interrupted_at=started_at+interval '40 seconds' WHERE run_id=''`)
	check("interrupted", 100000000)
	a.exec(t, `UPDATE universities_data.lecture_runs SET drain_requested_at=started_at+interval '30 seconds' WHERE run_id=''`)
	check("interrupted", 90000000)
	a.exec(t, `UPDATE universities_data.lecture_runs SET interrupted=false,interrupted_at=NULL WHERE run_id='';
		INSERT INTO visits.lecture_observations(run_id,user_id,request_id,observed_at) VALUES
		('11111111-1111-4111-8111-111111111111','001001','early','2026-12-16T13:59:59.999999Z'),
		('11111111-1111-4111-8111-111111111111','001001','late','2026-12-16T14:00:30.000001Z')`)
	check("outside_bounds", 90000000)
	j := a.journal(t, first, "completed")
	if j.OutsideBoundsCount != 2 || j.Items[0].DetectionCount != 4 || j.Items[0].PresentUS != 400000 || j.Items[0].LastSeenAt == nil || j.Items[0].LastSeenAt.Nanosecond() != 1000 {
		t.Fatalf("outside facts: %+v", j)
	}
	a.exec(t, `UPDATE universities_data.lecture_runs SET run_id='legacy-text',legacy_attendance_run_id=NULL WHERE run_id=''`)
	check("unassigned_history", 0)
	if j := a.journal(t, journalPath, "completed"); j.Items[0].DetectionCount != 6 {
		t.Fatal("unassigned historical facts lost")
	}
}

// The report retains diagnostic rows. Consumers count only (lecture, ISU)
// pairs from final sessions and compare the unrounded times.
func TestAttendanceMixedPeriod(t *testing.T) {
	a := journalTestAPI(t, nil, true)
	a.exec(t, `
		UPDATE universities_data.lectures SET date='2026-12-16T13:00:00Z' WHERE id=701;
		INSERT INTO universities_data.lectures(id,date,teacher_id,subject_id)
			SELECT n,'2026-12-16T13:00:00Z'::timestamptz+(n-702)*interval '18 minutes','teacher',41 FROM generate_series(703,707) n;
		INSERT INTO universities_data.lectures_groups(lecture_id,group_id) VALUES
			(703,'M3101'),(704,'M3101'),(705,'M3101'),(706,'M3102'),(707,'M3102');
		INSERT INTO universities_data.lecture_runs(lecture_id,run_id,started_at,drain_requested_at,finished,interrupted,interrupted_at)
			SELECT id,gen_random_uuid()::text,date,CASE WHEN id IN (701,705) THEN date+interval '100 seconds' END,
				id<>706,id=704,CASE WHEN id=704 THEN date+interval '100 seconds' END
			FROM universities_data.lectures WHERE id IN (701,704,705,706);
		INSERT INTO visits.observation_outcomes(lecture_id,run_id,request_id,outcome,reason)
			SELECT lecture_id,run_id,'bad','rejected','student_missing' FROM universities_data.lecture_runs WHERE lecture_id=705;
		INSERT INTO visits.lectures_visiting(lecture_id,run_id,user_id,date)
			SELECT lecture_id,run_id::uuid,u,started_at FROM universities_data.lecture_runs CROSS JOIN
			unnest(ARRAY['001001','001002','001003','001004']) u WHERE lecture_id=701 OR (lecture_id IN (704,705) AND u='001001');
		INSERT INTO visits.lecture_observations(run_id,user_id,request_id,observed_at)
			SELECT run_id,user_id,user_id,date FROM visits.lectures_visiting;
		INSERT INTO visits.lecture_observations(run_id,user_id,request_id,observed_at)
			SELECT run_id,user_id,user_id||'-2',date+d*interval '1 microsecond' FROM visits.lectures_visiting
			JOIN (VALUES ('001001',80000000),('001002',100000000),('001003',79999000),('001004',30000000)) m(u,d)
			ON user_id=u WHERE lecture_id=701`)
	const day = "?date_from=2026-12-16&date_to=2026-12-16"
	r := a.report(t, day)
	if len(r.Lectures) != 5 || len(r.Items) != 16 {
		t.Fatalf("period includes future class or lost diagnostic rows: %+v", r)
	}
	want := []string{"final", "not_started", "incomplete", "incomplete", "provisional"}
	for i, l := range r.Lectures {
		if l.Assessment != want[i] {
			t.Fatalf("class %d: %+v", i, l)
		}
	}
	if r.Lectures[2].InterruptedCount != 1 || !slices.Equal(r.Lectures[2].Issues, []string{"interrupted"}) ||
		r.Lectures[3].RejectedCount != 1 || !slices.Equal(r.Lectures[3].Issues, []string{"rejected"}) {
		t.Fatalf("period quality: %+v", r.Lectures)
	}
	final := r.Lectures[0]
	if final.ActualDurationUS == nil || *final.ActualDurationUS != 100000000 {
		t.Fatal("missing reliable denominator")
	}
	var pairs, recognized, met int
	for _, item := range r.Items {
		if item.LectureID != final.LectureID {
			continue
		}
		pairs++
		if item.DetectionCount > 0 {
			recognized++
		}
		if item.PresentUS*100 >= 80**final.ActualDurationUS {
			met++
		}
	}
	if pairs != 5 || recognized != 4 || met != 2 || pairs-recognized != 1 {
		t.Fatalf("pairs=%d recognized=%d met=%d", pairs, recognized, met)
	}
	t.Logf("final: expected %d, recognized %d, >=80%% %d, without marks %d, excluded %d", pairs, recognized, met, pairs-recognized, len(r.Lectures)-1)
	a.exec(t, `DELETE FROM universities_data.lectures_groups WHERE lecture_id=705`)
	if l := a.report(t, day).Lectures[3]; len(l.Groups) != 0 || l.RejectedCount != 1 || l.Assessment != "incomplete" || l.OutsideCount != 1 {
		t.Fatalf("empty roster lost issues: %+v", l)
	}
	student := a.get(t, "/api/visits/lectures/41"+day, a.student, 200)
	p := decodeAttendance[visits.GetStudentLecturesBySubjectResponse](t, student)
	if p.Meta.Total != 3 || len(p.Items) != 3 || p.Items[0].Assessment != "incomplete" || strings.Contains(string(student), "rejected_count") || strings.Contains(string(student), "student_missing") {
		t.Fatalf("student history: %s", student)
	}
}

// Validate the exact numeric inputs clients receive at both thresholds, and
// the two denominators used for a weighted period percentage.
func TestAttendancePercentageInputs(t *testing.T) {
	a := journalTestAPI(t, nil, true)
	type thresholdCase struct {
		Present   int64 `json:"present_us"`
		Duration  int64 `json:"actual_duration_us"`
		Threshold int64 `json:"threshold_pct"`
		Met       bool
	}
	type measuredPair struct {
		Present  int64 `json:"numerator_us"`
		Duration int64 `json:"denominator_us"`
	}
	var cases struct {
		Thresholds  []thresholdCase `json:"threshold_cases"`
		Aggregation struct {
			Items   []measuredPair
			Percent int64 `json:"expected_percent"`
		}
	}
	data, err := os.ReadFile("testdata/cases.json")
	if err != nil {
		t.Fatal(err)
	}
	if err = json.Unmarshal(data, &cases); err != nil || len(cases.Thresholds) != 4 || len(cases.Aggregation.Items) != 2 {
		t.Fatalf("invalid cases: %v", err)
	}
	var intervals, durations []int64
	for _, tc := range cases.Thresholds {
		intervals = append(intervals, tc.Present)
		durations = append(durations, tc.Duration)
	}
	for _, tc := range cases.Aggregation.Items {
		intervals = append(intervals, tc.Present)
		durations = append(durations, tc.Duration)
	}
	a.exec(t, `
		WITH lectures AS (
			INSERT INTO universities_data.lectures(id,date,teacher_id,subject_id)
			SELECT 800+n,'2026-12-15T10:00:00Z'::timestamptz+n*interval '1 hour','teacher',41
			FROM generate_series(1,cardinality($1::bigint[])) n RETURNING id,date
		), runs AS (
			INSERT INTO universities_data.lecture_runs(lecture_id,run_id,started_at,drain_requested_at,finished)
			SELECT id,gen_random_uuid()::text,date,date+($1::bigint[])[id-800]*interval '1 microsecond',true FROM lectures
			RETURNING lecture_id,run_id,started_at
		), marks AS (
			INSERT INTO visits.lectures_visiting(lecture_id,run_id,user_id,date)
			SELECT lecture_id,run_id::uuid,'001001',started_at FROM runs RETURNING lecture_id,run_id,user_id,date
		)
		INSERT INTO visits.lecture_observations(run_id,user_id,request_id,observed_at)
		SELECT run_id,user_id,n::text,date+n*($2::bigint[])[lecture_id-800]*interval '1 microsecond'
			FROM marks CROSS JOIN generate_series(0,1) n`, durations, intervals)
	page := decodeAttendance[visits.GetStudentLecturesBySubjectResponse](t, a.get(t, "/api/visits/lectures/41?order=asc", a.student, 200))
	if len(page.Items) != len(intervals) {
		t.Fatalf("expected %d measured lectures, got %d", len(intervals), len(page.Items))
	}
	var numerator, denominator int64
	for i, item := range page.Items {
		if item.Assessment != "final" || item.PresentUS != intervals[i] || item.ActualDurationUS == nil || *item.ActualDurationUS != durations[i] {
			t.Fatalf("pair %d: %+v", i, item)
		}
		if i < len(cases.Thresholds) {
			tc := cases.Thresholds[i]
			if (100*item.PresentUS >= tc.Threshold**item.ActualDurationUS) != tc.Met {
				t.Fatalf("threshold %d: %+v", i, item)
			}
			continue
		}
		numerator += item.PresentUS
		denominator += *item.ActualDurationUS
	}
	if 100*numerator != cases.Aggregation.Percent*denominator {
		t.Fatalf("weighted share: %d / %d", numerator, denominator)
	}
}
