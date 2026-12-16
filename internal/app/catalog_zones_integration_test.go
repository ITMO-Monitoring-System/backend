package app

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"monitoring_backend/internal/auth"
	"monitoring_backend/internal/config"
	"monitoring_backend/internal/http/handlers/lecture"
	"monitoring_backend/internal/testutil"
)

func TestLectureCatalogTimeZones(t *testing.T) {
	db := testutil.NewLectureDB(t, t.Context(), "../../migrations")
	if _, err := db.Exec(t.Context(), `
		INSERT INTO cores.users(isu,first_name,last_name) VALUES ('teacher','Test','Teacher');
		INSERT INTO universities_data.departments(id,code,name) VALUES (1,'TEST','Test');
		INSERT INTO universities_data.groups VALUES ('G1',1);
		INSERT INTO universities_data.subjects VALUES (41,'Test');
	`); err != nil {
		t.Fatal(err)
	}
	jwt := auth.NewJWTManager("catalog-test", time.Minute)
	token, err := jwt.Generate("teacher", "teacher")
	if err != nil {
		t.Fatal(err)
	}
	const west = "Europe/Kaliningrad"
	cfg := &config.Config{LectureTimeZones: config.LectureTimeZones{
		Rooms: map[string]string{"Test West": west, "Test DST": "Europe/Berlin"},
	}}
	h := New(cfg, db, jwt).server.Handler
	request := func(method, path, body string, status int, out any) {
		t.Helper()
		req := httptest.NewRequestWithContext(t.Context(), method, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != status {
			t.Fatalf("%s %s: got %d, want %d: %s", method, path, w.Code, status, w.Body)
		}
		if out != nil {
			if err := json.Unmarshal(w.Body.Bytes(), out); err != nil {
				t.Fatal(err)
			}
		}
	}
	const body = `{"date":"2026-12-08T21:59:00Z","room":"%s","subject_id":41,"group_ids":["G1"]}`
	var created, edited, card lecture.LectureResponse
	request(http.MethodPost, "/api/lectures", fmt.Sprintf(body, "Unknown"), 201, &created)
	path := fmt.Sprintf("/api/lectures/%d", created.ID)
	request(http.MethodPut, path, fmt.Sprintf(body, "  Test   West "), 200, &edited)
	request(http.MethodGet, path, "", 200, &card)
	var journal struct {
		Zone string `json:"time_zone"`
	}
	request(http.MethodGet, fmt.Sprintf("/api/visits/teacher/lectures/%d/journal", created.ID), "", 200, &journal)
	if created.TimeZone != "Europe/Moscow" || edited.TimeZone != west || card.TimeZone != west || journal.Zone != west {
		t.Fatalf("zones on creation, edit, read, journal: %q, %q, %q, %q", created.TimeZone, edited.TimeZone, card.TimeZone, journal.Zone)
	}
	const catalog = "/api/teachers/teacher/lectures"
	const instant = "?from=2026-12-08T21:59:00Z&to=2026-12-08T21:59:00Z"
	for _, list := range []string{catalog, "/api/subjects/41/lectures", "/api/groups/G1/lectures"} {
		var rows []lecture.LectureResponse
		request(http.MethodGet, list+instant, "", 200, &rows)
		if len(rows) != 1 || rows[0].ID != created.ID || rows[0].TimeZone != west {
			t.Errorf("%s: wrong lecture or zone at the inclusive RFC3339 boundary", list)
		}
	}

	if _, err := db.Exec(t.Context(), `
		INSERT INTO universities_data.lectures(id,date,subject_id,teacher_id,room) VALUES
			(101,'2026-12-08T21:59:00Z',41,'teacher','Unknown'),
			(102,'2026-12-08T22:00:00Z',41,'teacher','Test West'),
			(103,'2026-12-16T14:09:00Z',41,'teacher',''),
			(104,'2026-12-16T21:00:00Z',41,'teacher',''),
			(201,'2026-03-28T23:00:00Z',41,'teacher','Test DST'),
			(202,'2026-03-29T22:00:00Z',41,'teacher','Test DST'),
			(203,'2026-10-24T22:00:00Z',41,'teacher','Test DST'),
			(204,'2026-10-25T22:59:59.999999Z',41,'teacher','Test DST'),
			(205,'2026-10-25T23:00:00Z',41,'teacher','Test DST');
	`); err != nil {
		t.Fatal(err)
	}
	check := func(query string, want ...int64) {
		t.Helper()
		var rows []lecture.LectureResponse
		request(http.MethodGet, catalog+"?"+query, "", 200, &rows)
		var ids []int64
		for _, row := range rows {
			ids = append(ids, row.ID)
			if row.TimeZone != cfg.LectureTimeZones.Zone(row.Room) {
				t.Errorf("missing or inconsistent zone for lecture %d", row.ID)
			}
		}
		if !slices.Equal(ids, want) {
			t.Errorf("%s: got %v, want %v", query, ids, want)
		}
	}
	check("from=2026-12-08&to=2026-12-08", created.ID)
	check("from=2026-12-09&to=2026-12-09", 102, 101)
	check("from=2026-12-16&to=2026-12-16", 103)
	check("from=2026-12-16", 104, 103)
	check("to=2026-03-29", 201)
	check("from=2026-03-29&to=2026-03-29", 201)
	check("from=2026-10-25&to=2026-10-25", 204, 203)
	check("from=2026-12-09&to=2026-12-08T21:59:00Z", 101)
	check("from=2026-12-08T21:59:00Z&to=2026-12-08", created.ID)
	for _, query := range []string{"from=2026-12-09&to=2026-12-08", "to=2026-02-29", "from=", "to=2026-12-08&to=2026-12-09"} {
		request(http.MethodGet, catalog+"?"+query, "", 400, nil)
	}
}
