package app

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
	"monitoring_backend/internal/config"
)

func TestAdminCatalogAccess(t *testing.T) {
	dsn := os.Getenv("ITMO_TEST_CATALOG_DSN")
	if dsn == "" {
		t.Skip("set ITMO_TEST_CATALOG_DSN to a disposable migrated database")
	}
	db, err := pgxpool.New(t.Context(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	code := fmt.Sprintf("admin-route-%x", time.Now().UnixNano())
	groupCode := fmt.Sprintf("g-%x", time.Now().UnixNano())
	if _, err := db.Exec(t.Context(), `INSERT INTO cores.users (isu, first_name, last_name) VALUES ($1, 'Test', 'Student')`, code); err != nil {
		t.Fatal(err)
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		for _, fixture := range []struct{ query, arg string }{
			{`DELETE FROM cores.users WHERE isu = $1`, code},
			{`DELETE FROM universities_data.groups WHERE code = $1`, groupCode},
			{`DELETE FROM universities_data.departments WHERE code = $1`, code},
			{`DELETE FROM universities_data.subjects WHERE name = $1`, code},
		} {
			if _, err := db.Exec(ctx, fixture.query, fixture.arg); err != nil {
				t.Errorf("clean admin catalog fixtures: %v", err)
			}
		}
	}()
	if _, err := db.Exec(t.Context(), `INSERT INTO cores.users_roles (isu, role) VALUES ($1, 'student')`, code); err != nil {
		t.Fatal(err)
	}

	jwt := auth.NewJWTManager("admin-route-test", time.Minute)
	issueToken := func(role string) string {
		t.Helper()
		token, err := jwt.Generate(code, role)
		if err != nil {
			t.Fatal(err)
		}
		return token
	}
	admin, teacher, student := issueToken("admin"), issueToken("teacher"), issueToken("student")
	handler := New(&config.Config{}, db, jwt).server.Handler
	request := func(method, path, body, token string, want int) []byte {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body)).WithContext(t.Context())
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != want {
			t.Fatalf("%s %s: got HTTP %d, want %d: %s", method, path, rec.Code, want, rec.Body)
		}
		return rec.Body.Bytes()
	}
	requestAsAdmin := func(method, path, body string, want int) []byte {
		t.Helper()
		request(method, path, body, "", http.StatusUnauthorized)
		request(method, path, body, teacher, http.StatusForbidden)
		request(method, path, body, student, http.StatusForbidden)
		return request(method, path, body, admin, want)
	}
	readID := func(body []byte) int64 {
		t.Helper()
		var result struct{ ID int64 }
		if err := json.Unmarshal(body, &result); err != nil || result.ID <= 0 {
			t.Fatalf("invalid create response %s: %v", body, err)
		}
		return result.ID
	}

	departmentID := readID(requestAsAdmin(http.MethodPost, "/api/departments",
		fmt.Sprintf(`{"code":%q,"name":%q}`, code, code), http.StatusCreated))
	subjectID := readID(requestAsAdmin(http.MethodPost, "/api/subjects",
		fmt.Sprintf(`{"name":%q}`, code), http.StatusCreated))
	request(http.MethodPost, "/api/groups",
		fmt.Sprintf(`{"code":%q,"department_id":%d}`, groupCode, departmentID), admin, http.StatusCreated)

	departmentPath := fmt.Sprintf("/api/departments/%d", departmentID)
	subjectPath := fmt.Sprintf("/api/subjects/%d", subjectID)
	// Registration and lecture planning both need to read these catalogs.
	for _, path := range []string{"/api/departments", departmentPath + "/groups", "/api/subjects", subjectPath} {
		request(http.MethodGet, path, "", "", http.StatusOK)
	}

	roles := requestAsAdmin(http.MethodGet, "/api/user/roles?isu="+code, "", http.StatusOK)
	if !strings.Contains(string(roles), `"roles":["student"]`) {
		t.Fatalf("unexpected roles: %s", roles)
	}
	membership := "/api/students/" + code + "/group"
	requestAsAdmin(http.MethodPut, membership, fmt.Sprintf(`{"group_code":%q}`, groupCode), http.StatusOK)
	if group := request(http.MethodGet, membership, "", admin, http.StatusOK); !strings.Contains(string(group), groupCode) {
		t.Fatalf("unexpected membership: %s", group)
	}
	requestAsAdmin(http.MethodDelete, membership, "", http.StatusOK)
	request(http.MethodGet, membership, "", admin, http.StatusNotFound)
	requestAsAdmin(http.MethodDelete, "/api/groups/"+groupCode, "", http.StatusNoContent)
	requestAsAdmin(http.MethodDelete, departmentPath, "", http.StatusNoContent)
	requestAsAdmin(http.MethodDelete, subjectPath, "", http.StatusNoContent)
	request(http.MethodGet, subjectPath, "", "", http.StatusNotFound)
}
