package router_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"monitoring_backend/internal/auth"
	"monitoring_backend/internal/http/handlers/group"
	"monitoring_backend/internal/http/handlers/lecture"
	"monitoring_backend/internal/http/router"
	"monitoring_backend/internal/repository/postgres"
	"monitoring_backend/internal/service"
)

func TestUpdateGroupRejectsStaleGroupAndLectureEdits(t *testing.T) {
	dsn := os.Getenv("ITMO_TEST_CATALOG_DSN")
	if dsn == "" {
		t.Skip("set ITMO_TEST_CATALOG_DSN to an isolated migrated PostgreSQL database")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	db, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	prefix := fmt.Sprintf("a7-%x", time.Now().UnixNano())
	oldCode, newCode := prefix+"-a", prefix+"-b"
	teacherISU := prefix + "-owner"
	var firstDepartment, secondDepartment, subjectID int64
	if err := db.QueryRow(ctx, "INSERT INTO universities_data.departments (code, name) VALUES ($1, $1) RETURNING id", prefix+"-d1").Scan(&firstDepartment); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(ctx, "INSERT INTO universities_data.departments (code, name) VALUES ($1, $1) RETURNING id", prefix+"-d2").Scan(&secondDepartment); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(ctx, "INSERT INTO universities_data.subjects (name) VALUES ($1) RETURNING id", prefix).Scan(&subjectID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(ctx, "INSERT INTO cores.users (isu, first_name, last_name) VALUES ($1, 'Test', 'Teacher')", teacherISU); err != nil {
		t.Fatal(err)
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		for _, command := range []struct {
			sql  string
			args []any
		}{
			{"DELETE FROM universities_data.lectures_groups WHERE lecture_id IN (SELECT id FROM universities_data.lectures WHERE teacher_id = $1)", []any{teacherISU}},
			{"DELETE FROM universities_data.lectures WHERE teacher_id = $1", []any{teacherISU}},
			{"DELETE FROM universities_data.groups WHERE department_id IN ($1, $2)", []any{firstDepartment, secondDepartment}},
			{"DELETE FROM universities_data.departments WHERE id IN ($1, $2)", []any{firstDepartment, secondDepartment}},
			{"DELETE FROM universities_data.subjects WHERE id = $1", []any{subjectID}},
			{"DELETE FROM cores.users WHERE isu = $1", []any{teacherISU}},
		} {
			if _, err := db.Exec(cleanup, command.sql, command.args...); err != nil {
				t.Errorf("clean group update fixtures: %v", err)
			}
		}
	}()

	jwt := auth.NewJWTManager("group-update-test", time.Minute)
	admin, err := jwt.Generate(prefix+"-admin", "admin")
	if err != nil {
		t.Fatal(err)
	}
	teacher, err := jwt.Generate(teacherISU, "teacher")
	if err != nil {
		t.Fatal(err)
	}
	handler := router.New(router.Dependencies{
		JWTManager: jwt,
		Group:      group.NewGroupHandler(service.NewGroupService(postgres.NewGroupRepository(db))),
		Lecture:    lecture.NewLectureHandler(service.NewLectureService(postgres.NewLectureRepository(db))),
	})
	send := func(method, path, token, body string, status int, dest any) string {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body)).WithContext(ctx)
		req.Header.Set("Authorization", "Bearer "+token)
		res := httptest.NewRecorder()
		handler.ServeHTTP(res, req)
		if res.Code != status {
			t.Fatalf("%s %s: got %d %s, want %d", method, path, res.Code, res.Body, status)
		}
		if dest != nil {
			if err := json.Unmarshal(res.Body.Bytes(), dest); err != nil {
				t.Fatal(err)
			}
		}
		return res.Body.String()
	}

	const groupsPath = "/api/groups"
	createGroupBody := fmt.Sprintf(`{"code":%q,"department_id":%d}`, oldCode, firstDepartment)
	var initial group.GroupResponse
	send(http.MethodPost, groupsPath, admin, createGroupBody, http.StatusCreated, &initial)
	var fetched group.GroupResponse
	send(http.MethodGet, groupsPath+"/"+oldCode, admin, "", http.StatusOK, &fetched)
	if initial.Revision <= 0 || initial != fetched {
		t.Fatalf("create and get returned different group versions: %+v %+v", initial, fetched)
	}
	groupPath := groupsPath + "/" + oldCode
	groupEdit := func(code string, department, revision int64) string {
		return fmt.Sprintf(`{"code":%q,"department_id":%d,"expected_revision":%d}`, code, department, revision)
	}

	schedule := func(code string, revision int64) string {
		return fmt.Sprintf(`{"date":"2031-12-10T12:00:00Z","subject_id":%d,"group_ids":[%q],"expected_revision":%d}`, subjectID, code, revision)
	}
	var initialLecture lecture.LectureResponse
	send(http.MethodPost, "/api/lectures", teacher, schedule(oldCode, 0), http.StatusCreated, &initialLecture)
	lecturePath := fmt.Sprintf("/api/lectures/%d", initialLecture.ID)

	send(http.MethodPut, groupPath, teacher, groupEdit(oldCode, secondDepartment, initial.Revision), http.StatusForbidden, nil)
	send(http.MethodPut, groupPath, admin, groupEdit(oldCode, secondDepartment, 0), http.StatusBadRequest, nil)
	var moved group.GroupResponse
	send(http.MethodPut, groupPath, admin, groupEdit(oldCode, secondDepartment, initial.Revision), http.StatusOK, &moved)
	if moved.Revision == initial.Revision || moved.DepartmentID != secondDepartment {
		t.Fatalf("unexpected moved group: %+v", moved)
	}
	if body := send(http.MethodPut, groupPath, admin, groupEdit(newCode, firstDepartment, initial.Revision), http.StatusConflict, nil); !strings.Contains(body, `"code":"group_changed"`) {
		t.Fatalf("expected a stale group response, got %s", body)
	}
	var renamed group.GroupResponse
	send(http.MethodPut, groupPath, admin, groupEdit(newCode, secondDepartment, moved.Revision), http.StatusOK, &renamed)
	if renamed.Code != newCode || renamed.Revision == moved.Revision {
		t.Fatalf("unexpected renamed group: %+v", renamed)
	}

	var reused group.GroupResponse
	send(http.MethodPost, groupsPath, admin, createGroupBody, http.StatusCreated, &reused)
	if reused.Revision == initial.Revision {
		t.Fatal("the new group reused the revision of the old group")
	}
	send(http.MethodPut, groupPath, admin, groupEdit(oldCode, secondDepartment, initial.Revision), http.StatusConflict, nil)
	send(http.MethodPut, lecturePath, teacher, schedule(oldCode, initialLecture.Revision), http.StatusConflict, nil)
	var currentLecture lecture.LectureResponse
	send(http.MethodGet, lecturePath, teacher, "", http.StatusOK, &currentLecture)
	if len(currentLecture.GroupIDs) != 1 || currentLecture.GroupIDs[0] != newCode ||
		currentLecture.Revision != initialLecture.Revision+2 {
		t.Fatalf("lecture did not keep its original group or revision: %+v", currentLecture)
	}
	send(http.MethodPut, lecturePath, teacher, schedule(newCode, currentLecture.Revision), http.StatusOK, nil)
}
