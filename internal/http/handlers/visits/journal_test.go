package visits

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/mux"

	"monitoring_backend/internal/auth"
	"monitoring_backend/internal/http/middleware"
)

type journalStub struct {
	visitsService
	calls      int
	teacherISU string
	lectureID  int64
	runID      string
	result     *LectureJournal
	err        error
}

func (s *journalStub) GetLectureJournal(_ context.Context, teacherISU string, lectureID int64, runID string) (*LectureJournal, error) {
	s.calls++
	s.teacherISU, s.lectureID, s.runID = teacherISU, lectureID, runID
	return s.result, s.err
}

func TestGetLectureJournal(t *testing.T) {
	const run = "ab222222-2222-4222-8222-222222222222"
	jwt := auth.NewJWTManager("journal-unit-test", time.Hour)
	token := func(isu, role string) string {
		t.Helper()
		value, err := jwt.Generate(isu, role)
		if err != nil {
			t.Fatal(err)
		}
		return "Bearer " + value
	}
	teacher := token("001234", "teacher")
	for _, tt := range []struct {
		name   string
		auth   string
		id     string
		query  string
		status int
		runID  string
	}{
		{"lecture", teacher, "701", "", 200, ""},
		{"run", teacher, "701", "run_id=" + run, 200, run},
		{"uppercase", teacher, "701", "run_id=" + strings.ToUpper(run), 200, run},
		{"missing token", "", "701", "", 401, ""},
		{"empty identity", token(" ", "teacher"), "701", "", 401, ""},
		{"student", token("001234", "student"), "701", "", 403, ""},
		{"admin", token("001234", "admin"), "701", "", 403, ""},
		{"invalid lecture", teacher, "bad", "", 400, ""},
		{"zero", teacher, "0", "", 400, ""},
		{"negative", teacher, "-1", "", 400, ""},
		{"overflow", teacher, "9223372036854775808", "", 400, ""},
		{"empty", teacher, "701", "run_id=", 400, ""},
		{"no value", teacher, "701", "run_id", 400, ""},
		{"invalid", teacher, "701", "run_id=abc", 400, ""},
		{"invalid separators", teacher, "701", "run_id=" + strings.ReplaceAll(run, "-", "_"), 400, ""},
		{"extra whitespace", teacher, "701", "run_id=" + run + "%20", 400, ""},
		{"repeated", teacher, "701", "run_id=" + run + "&run_id=" + run, 400, ""},
		{"encoded duplicate", teacher, "701", "run_id=" + run + "&run%5fid=", 400, ""},
		{"malformed escape", teacher, "701", "run_id=%ZZ", 400, ""},
		{"malformed duplicate", teacher, "701", "run_id=" + run + "&run_id=%ZZ", 400, ""},
		{"semicolon", teacher, "701", "run_id=" + run + ";run_id=", 400, ""},
		{"array", teacher, "701", "run_id[]=" + run, 400, ""},
		{"unknown key", teacher, "701", "runId=" + run, 400, ""},
		{"override identity", teacher, "701", "run_id=" + run + "&teacher_id=other", 400, ""},
		{"missing journal", teacher, "701", "", 404, ""},
		{"database error", teacher, "701", "run_id=" + run, 500, run},
	} {
		t.Run(tt.name, func(t *testing.T) {
			service := &journalStub{}
			switch tt.status {
			case 200:
				service.result = &LectureJournal{LectureID: 701, Groups: []string{}, Items: []AttendanceRow{}}
			case 500:
				service.err = errors.New("private database details")
			}
			handler := NewVisitsHandler(service)
			router := mux.NewRouter()
			router.Use(middleware.NoStore, middleware.JWT(jwt))
			router.HandleFunc("/{lecture_id}/journal", handler.GetLectureJournal)
			req := httptest.NewRequest(http.MethodGet, "/"+tt.id+"/journal", nil)
			req.URL.RawQuery = tt.query
			req.Header.Set("Authorization", tt.auth)
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			if rec.Code != tt.status {
				t.Fatalf("status = %d, want %d, body = %s", rec.Code, tt.status, rec.Body)
			}
			if rec.Header().Get("Cache-Control") != "no-store" {
				t.Fatal("missing Cache-Control: no-store")
			}
			switch tt.status {
			case 400, 401, 403:
				if service.calls != 0 {
					t.Fatal("rejected request reached service")
				}
			default:
				if service.calls != 1 || service.teacherISU != "001234" || service.lectureID != 701 || service.runID != tt.runID {
					t.Fatalf("unexpected service call: %+v", service)
				}
			}
			if tt.status == 404 && strings.TrimSpace(rec.Body.String()) != `{"error":"not_found"}` {
				t.Fatalf("unexpected 404 body: %s", rec.Body)
			}
			if tt.status == 500 && strings.Contains(rec.Body.String(), service.err.Error()) {
				t.Fatalf("leaked internal error: %s", rec.Body)
			}
		})
	}
}

func TestTeacherReportGapSeconds(t *testing.T) {
	for query, want := range map[string]int{
		"": 900, "gap_seconds=120": 120, "gap_seconds=95": 95,
		"gap_seconds=5": 5, "gap_seconds=600": 600,
		"gap_seconds=601": 601, "gap_seconds=900": 900,
		"gap_seconds=4": 0, "gap_seconds=901": 0, "gap_seconds=": 0,
		"gap_seconds=5&gap_seconds=7": 0, "gap_seconds=5.1": 0,
		"gap_seconds=%ZZ": 0, "gap_seconds=abc": 0, "gap_seconds[]=90": 0,
	} {
		req := httptest.NewRequest(http.MethodGet, "/report?"+query, nil)
		filter, err := parseTeacherReportFilter(req)
		if want == 0 && err == nil || want != 0 && (err != nil || filter.GapSeconds != want) {
			t.Errorf("%q: gap = %d, err = %v, want %d (0 means invalid)", query, filter.GapSeconds, err, want)
		}
	}
}
