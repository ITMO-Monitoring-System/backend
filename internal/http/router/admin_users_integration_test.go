package router_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"monitoring_backend/internal/auth"
	"monitoring_backend/internal/config"
	"monitoring_backend/internal/http/handlers/user"
	"monitoring_backend/internal/http/router"
	"monitoring_backend/internal/repository/postgres"
	"monitoring_backend/internal/service"
)

func TestAdminUsers(t *testing.T) {
	dsn := os.Getenv("ITMO_TEST_CATALOG_DSN")
	if dsn == "" {
		t.Skip("set ITMO_TEST_CATALOG_DSN to an isolated migrated PostgreSQL database")
	}
	ctx := t.Context()
	db, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	suffix := strconv.FormatInt(time.Now().UnixNano(), 10)
	adminA, adminB := "users-admin-a-"+suffix, "users-admin-b-"+suffix
	smaller, larger := "9"+suffix, "10"+suffix
	padded, legacy := "000"+smaller, "legacy-"+suffix
	pupils := []string{smaller, larger, padded, legacy}
	accounts := append([]string{adminA, adminB}, pupils...)
	groupCode := "T" + suffix
	var departmentID int64
	if err := db.QueryRow(ctx, `
		INSERT INTO universities_data.departments (code, name)
		VALUES ($1, $1) RETURNING id
	`, groupCode).Scan(&departmentID); err != nil {
		t.Fatal(err)
	}
	defer func() {
		for _, cleanup := range []struct {
			query string
			arg   any
		}{
			{`DELETE FROM cores.users WHERE isu = ANY($1)`, accounts},
			{`DELETE FROM universities_data.groups WHERE code = $1`, groupCode},
			{`DELETE FROM universities_data.departments WHERE id = $1`, departmentID},
		} {
			if _, err := db.Exec(ctx, cleanup.query, cleanup.arg); err != nil {
				t.Errorf("cleanup: %v", err)
			}
		}
	}()
	for _, seed := range []struct {
		query string
		args  []any
	}{
		{`INSERT INTO cores.users (isu, first_name, last_name, patronymic)
		  SELECT isu, 'Имя', 'Фамилия', 'Отчество' FROM unnest($1::text[]) AS ids(isu)`, []any{accounts}},
		{`INSERT INTO cores.users_roles (isu, role) VALUES ($1,'admin'),($2,'admin'),($3,'teacher')`,
			[]any{adminA, adminB, smaller}},
		{`INSERT INTO cores.users_roles (isu, role) SELECT isu, 'student' FROM unnest($1::text[]) AS ids(isu)`, []any{pupils}},
		{`INSERT INTO universities_data.groups (code, department_id) VALUES ($1,$2)`, []any{groupCode, departmentID}},
		{`INSERT INTO universities_data.students_groups (user_id, group_code)
		  SELECT isu, $2 FROM unnest($1::text[]) AS ids(isu)`, []any{pupils, groupCode}},
	} {
		if _, err := db.Exec(ctx, seed.query, seed.args...); err != nil {
			t.Fatal(err)
		}
	}

	jwt := auth.NewJWTManager("admin-users-test", time.Minute)
	handler := router.New(router.Dependencies{
		JWTManager: jwt,
		User:       user.NewUserHandler(service.NewUserService(postgres.NewUserRepository(db), nil), config.FaceUploadConfig{}),
	})
	token := func(isu, role string) string {
		t.Helper()
		value, err := jwt.Generate(isu, role)
		if err != nil {
			t.Fatal(err)
		}
		return value
	}
	adminTokenA, adminTokenB := token(adminA, "admin"), token(adminB, "admin")
	studentToken := token(smaller, "student")
	call := func(method, path, token, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body)).WithContext(ctx)
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}

	t.Run("filtered total and numeric sorting", func(t *testing.T) {
		for _, page := range []struct {
			params string
			isus   []string
		}{
			{"&sort=isu&limit=3", []string{padded, smaller, larger}},
			{"&sort=-isu&limit=4", []string{larger, smaller, padded, legacy}},
			{"&offset=8", nil},
		} {
			path := fmt.Sprintf("/api/users?role=student&department_id=%d&group_code=%s%s", departmentID, groupCode, page.params)
			rec := call(http.MethodGet, path, adminTokenA, "")
			var result user.ListUsersResponse
			if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &result) != nil {
				t.Fatalf("list returned %d %s", rec.Code, rec.Body)
			}
			var isus []string
			for _, row := range result.Users {
				isus = append(isus, row.ISU)
				if row.ISU == smaller && !slices.Equal(row.Roles, []string{"student", "teacher"}) {
					t.Fatalf("role filter truncated roles: %v", row.Roles)
				}
			}
			if !slices.Equal(isus, page.isus) || result.Users == nil || result.Total != len(pupils) || result.BulkDeleteLimit != 200 {
				t.Errorf("list %s returned %s, expected ISUs %v and total %d", page.params, rec.Body, page.isus, len(pupils))
			}
		}
	})

	t.Run("profile access and academic data", func(t *testing.T) {
		path := "/api/user/admin/profile?isu=" + url.QueryEscape(smaller)
		for _, check := range []struct {
			token string
			code  int
		}{{"", http.StatusUnauthorized}, {studentToken, http.StatusForbidden}, {adminTokenA, http.StatusOK}} {
			rec := call(http.MethodGet, path, check.token, "")
			if rec.Code != check.code {
				t.Fatalf("profile returned %d %s, expected %d", rec.Code, rec.Body, check.code)
			}
			if check.code != http.StatusOK {
				continue
			}
			var profile user.UserProfileResponse
			if err := json.Unmarshal(rec.Body.Bytes(), &profile); err != nil {
				t.Fatal(err)
			}
			if profile.ISU != smaller || profile.GroupCode == nil || *profile.GroupCode != groupCode ||
				profile.DepartmentName == nil || *profile.DepartmentName != groupCode ||
				!slices.Equal(profile.Roles, []string{"student", "teacher"}) {
				t.Fatalf("unexpected profile: %s", rec.Body)
			}
		}
		rec := call(http.MethodGet, "/api/user/admin/profile?isu=missing-"+suffix, adminTokenA, "")
		if rec.Code != http.StatusNotFound {
			t.Fatalf("missing profile returned %d %s", rec.Code, rec.Body)
		}
	})

	t.Run("single and bulk deletion protect own account", func(t *testing.T) {
		rec := call(http.MethodDelete, "/api/users/"+adminA, adminTokenA, "")
		if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "собственную учётную запись") {
			t.Fatalf("deleting own account returned %d %s", rec.Code, rec.Body)
		}
		rec = call(http.MethodDelete, "/api/users", adminTokenA, fmt.Sprintf(`{"isus":[%q,%q]}`, adminA, legacy))
		var result user.BulkDeleteUsersResult
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &result) != nil ||
			!slices.Equal(result.Deleted, []string{legacy}) || len(result.Skipped) != 1 || result.Skipped[0].ISU != adminA {
			t.Fatalf("bulk deletion returned %d %s", rec.Code, rec.Body)
		}
	})

	t.Run("concurrent deletions keep an administrator", func(t *testing.T) {
		start := make(chan struct{})
		out := make(chan *httptest.ResponseRecorder, 2)
		go func() {
			<-start
			out <- call(http.MethodDelete, "/api/users/"+adminB, adminTokenA, "")
		}()
		go func() {
			<-start
			out <- call(http.MethodDelete, "/api/users/"+adminA, adminTokenB, "")
		}()
		close(start)
		codes := make([]int, 0, 2)
		for range 2 {
			rec := <-out
			codes = append(codes, rec.Code)
			if rec.Code == http.StatusConflict && !strings.Contains(rec.Body.String(), "последнего администратора") {
				t.Errorf("unexpected conflict: %s", rec.Body)
			}
		}
		slices.Sort(codes)
		if !slices.Equal(codes, []int{http.StatusOK, http.StatusConflict}) {
			t.Fatalf("concurrent deletes returned %v", codes)
		}
	})
}
