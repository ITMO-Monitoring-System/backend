package app

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"monitoring_backend/internal/auth"
	"monitoring_backend/internal/config"
	"monitoring_backend/internal/http/handlers/lecture"
)

func TestLectureScheduleAPI(t *testing.T) {
	dsn := os.Getenv("ITMO_TEST_CATALOG_DSN")
	if dsn == "" {
		t.Skip("set ITMO_TEST_CATALOG_DSN to a disposable migrated database")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	db, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	_, err = db.Exec(ctx, `
        INSERT INTO cores.users (isu, first_name, last_name) VALUES
            ('t2-owner','Test','Owner'), ('t2-other','Test','Other');
        INSERT INTO universities_data.subjects (id, name) VALUES (9820, 'T2 Schedule Test');
        INSERT INTO universities_data.departments (id, code, name) VALUES
            (9820, 'T2-1', 'T2 First Stream'), (9821, 'T2-2', 'T2 Second Stream');
        INSERT INTO universities_data.groups (code, department_id) VALUES ('T2G1',9820), ('T2G2',9821);
    `)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		_, err := db.Exec(context.Background(), `
            DELETE FROM visits.lectures_visiting WHERE lecture_id IN (
                SELECT id FROM universities_data.lectures WHERE teacher_id IN ('t2-owner','t2-other'));
            DELETE FROM universities_data.lectures_groups WHERE lecture_id IN (
                SELECT id FROM universities_data.lectures WHERE teacher_id IN ('t2-owner','t2-other'));
            DELETE FROM universities_data.lectures WHERE teacher_id IN ('t2-owner','t2-other');
            DELETE FROM universities_data.groups WHERE code IN ('T2G1','T2G2');
            DELETE FROM universities_data.departments WHERE id IN (9820,9821);
            DELETE FROM universities_data.subjects WHERE id = 9820;
            DELETE FROM cores.users WHERE isu IN ('t2-owner','t2-other');
        `)
		if err != nil {
			t.Error(err)
		}
	}()

	jwt := auth.NewJWTManager("lecture-schedule-test", time.Minute)
	owner, err := jwt.Generate("t2-owner", "teacher")
	if err != nil {
		t.Fatal(err)
	}
	other, err := jwt.Generate("t2-other", "teacher")
	if err != nil {
		t.Fatal(err)
	}
	student, err := jwt.Generate("t2-other", "student")
	if err != nil {
		t.Fatal(err)
	}
	router := New(&config.Config{}, db, jwt).server.Handler
	send := func(method, path, token, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body)).WithContext(ctx)
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		res := httptest.NewRecorder()
		router.ServeHTTP(res, req)
		return res
	}
	check := func(res *httptest.ResponseRecorder, status int, message string) {
		t.Helper()
		if res.Code != status || !strings.Contains(res.Body.String(), message) {
			t.Fatalf("want %d with %q, got %d %s", status, message, res.Code, res.Body)
		}
	}
	item := func(res *httptest.ResponseRecorder) lecture.LectureResponse {
		t.Helper()
		var result lecture.LectureResponse
		if err := json.Unmarshal(res.Body.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		return result
	}

	check(send(http.MethodGet, "/api/health", "", ""), http.StatusOK, "ok")
	check(send(http.MethodGet, "/api/service/ready", "", ""), http.StatusServiceUnavailable, `"snapshot":"pending"`)
	const base = "/api/lectures"
	const body = `{"date":"2031-10-01T09:00:00Z","duration_minutes":60,"room":"  Корпус   301 ","camera":" Webcam ","subject_id":9820,"group_ids":["T2G1","T2G2","T2G1"],"teacher_id":"t2-other"}`
	check(send(http.MethodPost, base, "", body), http.StatusUnauthorized, "")
	check(send(http.MethodPost, base, student, body), http.StatusForbidden, "")
	check(send(http.MethodPost, base, owner, strings.Replace(body, ":60,", ":0,", 1)), http.StatusBadRequest, "длительность")
	check(send(http.MethodPost, base, owner, strings.ReplaceAll(body, "T2G1", "T2-MISSING")), http.StatusBadRequest, "групп")

	created := send(http.MethodPost, base, owner, body)
	check(created, http.StatusCreated, "")
	first := item(created)
	if first.TeacherID != "t2-owner" || first.Room != "Корпус 301" || first.Camera != "Webcam" ||
		first.DurationMinutes != 60 || !reflect.DeepEqual(first.GroupIDs, []string{"T2G1", "T2G2"}) ||
		!reflect.DeepEqual(first.DepartmentIDs, []int64{9820, 9821}) || first.HasAttendance || first.Revision != 1 {
		t.Fatalf("unexpected created lecture: %+v", first)
	}
	path := fmt.Sprintf("%s/%d", base, first.ID)
	const snapshotID = "7e84ed3d-c627-47d1-946d-e76b98f33665"
	const nextSnapshotID = "42a20f33-e922-4674-8eac-ca64a94b20c2"
	snapshotPath := func(runID string) string {
		return fmt.Sprintf("/api/visits/teacher/lectures/%d/runs/%s/observations", first.ID, runID)
	}
	_, err = db.Exec(ctx, `
		INSERT INTO universities_data.lecture_runs (lecture_id, run_id, finished, interrupted)
		VALUES ($1, $2, true, true), ($1, $3, false, false)
	`, first.ID, snapshotID, nextSnapshotID)
	if err != nil {
		t.Fatal(err)
	}
	check(send(http.MethodGet, snapshotPath(snapshotID), "", ""), http.StatusUnauthorized, "")
	check(send(http.MethodGet, snapshotPath(snapshotID), student, ""), http.StatusForbidden, "")
	check(send(http.MethodGet, snapshotPath(snapshotID), other, ""), http.StatusNotFound, "")
	check(send(http.MethodGet, snapshotPath("bad-id"), owner, ""), http.StatusBadRequest, "")
	check(send(http.MethodGet, snapshotPath(snapshotID), owner, ""), http.StatusOK, `"state":"interrupted","observations":[]`)
	check(send(http.MethodGet, snapshotPath(nextSnapshotID), owner, ""), http.StatusOK, `"state":"running","observations":[]`)
	if _, err := db.Exec(ctx, `DELETE FROM universities_data.lecture_runs WHERE lecture_id = $1`, first.ID); err != nil {
		t.Fatal(err)
	}
	check(send(http.MethodPut, path, other, body), http.StatusNotFound, "")
	check(send(http.MethodDelete, path, other, ""), http.StatusNotFound, "")
	check(send(http.MethodDelete, path, student, ""), http.StatusForbidden, "")
	check(send(http.MethodPost, base, other, strings.ReplaceAll(body, "Корпус", "корпус")), http.StatusConflict, "аудитории")

	const adjacentBody = `{"date":"2031-10-01T10:00:00Z","room":"Корпус 301","subject_id":9820,"group_ids":["T2G1"]}`
	adjacent := send(http.MethodPost, base, other, adjacentBody)
	check(adjacent, http.StatusCreated, "")
	second := item(adjacent)
	if second.DurationMinutes != 90 {
		t.Fatalf("unexpected default duration: %d", second.DurationMinutes)
	}
	check(send(http.MethodPut, path, owner, strings.Replace(body, ":60,", ":61,", 1)), http.StatusConflict, "аудитории")

	const update = `{"date":"2031-10-01T09:00:00Z","subject_id":9820,"group_ids":["T2G2"],"camera":""}`
	updated := send(http.MethodPut, path, owner, update)
	check(updated, http.StatusOK, "")
	got := item(updated)
	if got.Room != first.Room || got.DurationMinutes != first.DurationMinutes || got.Camera != "" ||
		!reflect.DeepEqual(got.GroupIDs, []string{"T2G2"}) || got.Revision != first.Revision+1 {
		t.Fatalf("unexpected updated lecture: %+v", got)
	}
	list := send(http.MethodGet, "/api/teachers/t2-owner/lectures", "", "")
	check(list, http.StatusOK, first.Room)

	const edit = `{"date":"2031-10-01T09:00:00Z","subject_id":9820,"group_ids":["%s"],"room":"%s","expected_revision":%d}`
	edited := send(http.MethodPut, path, owner, fmt.Sprintf(edit, "T2G1", "Корпус 401", got.Revision))
	check(edited, http.StatusOK, "")
	newer := item(edited)
	if newer.Revision != got.Revision+1 {
		t.Fatalf("want next revision, got %d", newer.Revision)
	}
	stale := send(http.MethodPut, path, owner, fmt.Sprintf(edit, "T2G2", first.Room, got.Revision))
	check(stale, http.StatusConflict, "лекция уже изменилась")
	current := send(http.MethodGet, path, "", "")
	check(current, http.StatusOK, "")
	if stored := item(current); !reflect.DeepEqual(stored, newer) {
		t.Fatalf("stale edit changed the lecture: %+v", stored)
	}

	const controlPath = "/api/lecture"
	ownRun := fmt.Sprintf(`{"lecture_id":%d,"queue":"t2-results","run_id":"t2-run"}`, first.ID)
	// The catalog test has no broker configured. The owner reaches the start handler after authorization.
	check(send(http.MethodPost, controlPath+"/start", owner, ownRun), http.StatusInternalServerError, "amqp_url")
	if _, err := db.Exec(ctx, `INSERT INTO universities_data.lecture_runs (lecture_id, run_id) VALUES ($1, 't2-run')`, first.ID); err != nil {
		t.Fatal(err)
	}
	for _, action := range []string{"/start", "/stop"} {
		check(send(http.MethodPost, controlPath+action, "", ownRun), http.StatusUnauthorized, "")
		check(send(http.MethodPost, controlPath+action, student, ownRun), http.StatusForbidden, "teacher only")
		check(send(http.MethodPost, controlPath+action, other, ownRun), http.StatusForbidden, "lecture owner only")
	}
	check(send(http.MethodPut, path, owner, update), http.StatusConflict, "остановите")
	check(send(http.MethodDelete, path, owner, ""), http.StatusConflict, "остановите")
	check(send(http.MethodPost, controlPath+"/stop", owner, ownRun), http.StatusOK, "ok")
	check(send(http.MethodPost, "/api/service/lecture/stop", "", ownRun), http.StatusOK, "ok")
	if status := item(send(http.MethodGet, path, "", "")).Status; status != "completed" {
		t.Fatalf("want completed after stopping own lecture, got %q", status)
	}
	if _, err := db.Exec(ctx, `INSERT INTO visits.lectures_visiting (lecture_id, user_id, date) VALUES ($1,'t2-other',now())`, first.ID); err != nil {
		t.Fatal(err)
	}
	check(send(http.MethodDelete, path, owner, ""), http.StatusConflict, "посещаемости")
	details := send(http.MethodGet, path, "", "")
	check(details, http.StatusOK, "")
	if !item(details).HasAttendance {
		t.Fatal("lecture with attendance was not flagged")
	}
	secondPath := fmt.Sprintf("%s/%d", base, second.ID)
	deleted := send(http.MethodDelete, secondPath, other, "")
	check(deleted, http.StatusNoContent, "")
	if deleted.Body.Len() != 0 {
		t.Fatal("204 response must have an empty body")
	}
	check(send(http.MethodGet, secondPath, "", ""), http.StatusNotFound, "")

	const concurrentBody = `{"date":"2031-10-01T09:00:00Z","room":"Корпус %s","subject_id":9820,"group_ids":["T2G1"]}`
	results := make(chan *httptest.ResponseRecorder, 2)
	for token, suffix := range map[string]string{owner: "Ё401", other: "ё401"} {
		go func() {
			results <- send(http.MethodPost, base, token, fmt.Sprintf(concurrentBody, suffix))
		}()
	}
	var createdCount, conflictCount int
	for range 2 {
		res := <-results
		switch {
		case res.Code == http.StatusCreated:
			createdCount++
		case res.Code == http.StatusConflict && bytes.Contains(res.Body.Bytes(), []byte("аудитории")):
			conflictCount++
		default:
			t.Fatalf("unexpected concurrent booking response: %d %s", res.Code, res.Body)
		}
	}
	if createdCount != 1 || conflictCount != 1 {
		t.Fatalf("want one booking and one conflict, got %d and %d", createdCount, conflictCount)
	}
}
