package app

import (
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"slices"
	"testing"
	"time"

	"monitoring_backend/internal/http/handlers/visits"
)

type visitDateCase struct {
	Zone  string    `json:"timezone"`
	From  string    `json:"from"`
	To    string    `json:"to"`
	Start time.Time `json:"start_inclusive"`
	End   time.Time `json:"end_exclusive"`
}

func seedAttendanceDay(t *testing.T, a *journalAPI, day visitDateCase) {
	t.Helper()
	room, ok := map[string]string{
		"Europe/Moscow": "", "Europe/Kaliningrad": "Test West", "Europe/Berlin": "Test DST",
	}[day.Zone]
	if !ok {
		t.Fatalf("no fixture room for %s", day.Zone)
	}
	a.exec(t, `UPDATE fixture.clock SET instant='2027-01-03T00:00:00Z'`)
	// 701 begins at 23:59 and observations continue into the following day.
	// 708 has the same absolute date but already falls on tomorrow at its site.
	a.exec(t, `UPDATE universities_data.lectures SET date=$1,room=$2 WHERE id=701`, day.End.Add(-time.Minute), room)
	a.exec(t, `
		INSERT INTO universities_data.lectures(id,date,room,subject_id,teacher_id) VALUES
			(703,$1::timestamptz-interval '1 microsecond',$3,41,'teacher'),
			(704,$1,$3,41,'teacher'),
			(705,$2::timestamptz-interval '1 microsecond',$3,41,'teacher'),
			(706,$2,$3,41,'teacher'),
			(707,$1+interval '17 hours 9 minutes',$3,41,'teacher'),
			(708,$2-interval '1 minute','Test East',41,'teacher')
	`, day.Start, day.End, room)
	a.exec(t, `
		INSERT INTO universities_data.lecture_runs(lecture_id,run_id,started_at,drain_requested_at,finished)
		SELECT id,gen_random_uuid()::text,date,date+interval '3 minutes',true
			FROM universities_data.lectures WHERE id=701;
		INSERT INTO visits.lectures_visiting(lecture_id,user_id,date,run_id)
		SELECT lecture_id,'001001',started_at,run_id::uuid FROM universities_data.lecture_runs WHERE lecture_id=701;
		INSERT INTO visits.lecture_observations(run_id,user_id,request_id,observed_at)
		SELECT run_id,user_id,'event-'||n,date+n*interval '2 minutes'
			FROM visits.lectures_visiting CROSS JOIN generate_series(0,1) n WHERE lecture_id=701;
		-- Multiple historical records for one lecture must not duplicate page items.
		INSERT INTO visits.lectures_visiting(lecture_id,user_id,date)
		SELECT id,'001001',date+n*interval '1 second'
			FROM universities_data.lectures CROSS JOIN generate_series(0,1) n WHERE id BETWEEN 703 AND 708;
	`)
}

type attendanceDateEndpoint struct{ name, path, token string }

type attendanceDateEntry struct {
	ID   int64     `json:"lecture_id"`
	Date time.Time `json:"date"`
	ISU  string    `json:"isu"`
	visits.LectureAssessment
	visits.Measurements
}

func (api attendanceDateEndpoint) check(t *testing.T, a *journalAPI, day visitDateCase, query string, total int, want ...int64) {
	t.Helper()
	var payload struct {
		Items    []attendanceDateEntry
		Lectures []attendanceDateEntry
		Meta     visits.PageMeta
	}
	if err := json.Unmarshal(a.get(t, api.path+"?"+query, api.token, 200), &payload); err != nil {
		t.Fatal(err)
	}
	rows := payload.Items
	if api.name == "report" {
		rows = payload.Lectures
	} else if payload.Meta.Total != total {
		t.Fatalf("%s: meta.total=%d, want %d", query, payload.Meta.Total, total)
	}
	var got []int64
	for _, row := range rows {
		got = append(got, row.ID)
		if row.ID == 701 {
			if row.Assessment != "final" || row.ActualDurationUS == nil || *row.ActualDurationUS != 180_000_000 {
				t.Fatalf("%s: wrong lecture assessment: %+v", query, row)
			}
		} else if row.Assessment != "incomplete" || row.ActualDurationUS != nil || (api.name == "student" && (row.DetectionCount != 2 || row.PresentUS != 0)) {
			t.Fatalf("%s: historical marks combined or lost: %+v", query, row)
		}
		zone := day.Zone
		if row.ID == 708 {
			zone = "Asia/Yekaterinburg"
		}
		if row.TimeZone != zone || (row.ID == 701 && !row.Date.Equal(day.End.Add(-time.Minute))) {
			t.Fatalf("%s: wrong lecture time or zone: %+v", query, row)
		}
	}
	if rows == nil || !slices.Equal(got, want) {
		t.Fatalf("%s: got %v, want %v", query, got, want)
	}
	if api.name != "teacher" && slices.Contains(want, 701) {
		n := 0
		for _, row := range payload.Items {
			if row.ID != 701 || (api.name == "report" && row.ISU != "001001") {
				continue
			}
			n++
			if row.DetectionCount != 2 || row.PresentUS != 120_000_000 ||
				row.LastSeenAt == nil || !row.LastSeenAt.Equal(day.End.Add(time.Minute)) {
				t.Fatalf("%s: lost observation past midnight: %+v", query, row)
			}
		}
		if n != 1 {
			t.Fatalf("%s: expected one row for student and lecture 701, got %d", query, n)
		}
	}
}

func TestAttendanceCalendarDays(t *testing.T) {
	data, err := os.ReadFile("testdata/cases.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases struct{ Dates []visitDateCase }
	if err := json.Unmarshal(data, &cases); err != nil || len(cases.Dates) != 4 {
		t.Fatalf("expected four date fixtures, got %d: %v", len(cases.Dates), err)
	}
	for _, day := range cases.Dates {
		t.Run(day.Zone+"/"+day.From, func(t *testing.T) {
			a := journalTestAPI(t, nil, true)
			seedAttendanceDay(t, a, day)
			local := "date_from=" + day.From + "&date_to=" + day.To
			absolute := "date_from=" + url.QueryEscape(day.Start.Format(time.RFC3339)) +
				"&date_to=" + url.QueryEscape(day.End.Format(time.RFC3339))
			for _, api := range []attendanceDateEndpoint{
				{"student", "/api/visits/lectures/41", a.student},
				{"teacher", "/api/visits/teacher/41/lectures", a.owner},
				{"report", reportPath, a.owner},
			} {
				t.Run(api.name, func(t *testing.T) {
					check := func(query string, total int, want ...int64) {
						t.Helper()
						api.check(t, a, day, query, total, want...)
					}
					check(local+"&order=asc", 4, 704, 707, 701, 705)
					check(absolute+"&order=asc", 5, 704, 707, 701, 708, 705)
					check("date_from="+day.From+"&date_to="+day.End.Format(time.RFC3339)+"&order=asc", 5, 704, 707, 701, 708, 705)
					check("date_from="+day.Start.Format(time.RFC3339)+"&date_to="+day.To+"&order=asc", 4, 704, 707, 701, 705)
					check("date_from="+day.From+"&order=asc", 6, 704, 707, 701, 708, 705, 706)
					check("date_to="+day.To+"&order=asc", 5, 703, 704, 707, 701, 705)
					reversed := fmt.Sprintf("?date_from=%s&date_to=%s", day.End.Format(time.RFC3339), day.Start.Format(time.RFC3339))
					a.get(t, api.path+reversed, api.token, 400)
					a.get(t, api.path+"?date_from=2026-12-17&date_to=2026-12-16", api.token, 400)
					a.get(t, api.path+"?date_from=2026-12-17&date_to=2026-12-16T00:00:00Z", api.token, 400)
					a.get(t, api.path+"?date_from=2026-12-17T00:00:00Z&date_to=2026-12-16", api.token, 400)
					if api.name == "report" {
						check("date_from=2026-01-01&date_to=2027-01-01", 7, 703, 704, 707, 701, 708, 705, 706)
						// The RFC3339 end is exclusive, so its 366th day ends one midnight later.
						check("date_from=2026-01-01T00:00:00Z&date_to=2027-01-02T00:00:00Z", 7, 703, 704, 707, 701, 708, 705, 706)
						a.get(t, reportPath+"?date_from=2026-01-01&date_to=2027-01-02", a.owner, 400)
						a.get(t, reportPath+"?date_from=2026-01-01&date_to=2027-01-02T00:00:00Z", a.owner, 400)
						a.get(t, reportPath+"?date_from=2026-01-01T00:00:00Z&date_to=2027-01-03T00:00:00Z", a.owner, 400)
					} else {
						check(local+"&order=desc&page_size=2", 4, 705, 701)
						check(local+"&order=asc&page_size=2&page=2", 4, 701, 705)
						check(local+"&order=asc&page_size=2&page=3", 4)
					}
				})
			}
		})
	}
}
