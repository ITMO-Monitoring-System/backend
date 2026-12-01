package router_test

import (
	"bytes"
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
	"monitoring_backend/internal/http/router"
	"monitoring_backend/internal/repository/postgres"
	"monitoring_backend/internal/service"
)

func TestBulkCreateGroups(t *testing.T) {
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

	prefix := fmt.Sprintf("a5-%x", time.Now().UnixNano())
	var departmentID int64
	if err := db.QueryRow(ctx, "INSERT INTO universities_data.departments (code, name) VALUES ($1, $1) RETURNING id", prefix).Scan(&departmentID); err != nil {
		t.Fatal(err)
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := db.Exec(cleanup, "DELETE FROM universities_data.groups WHERE department_id = $1", departmentID); err != nil {
			t.Errorf("clean group fixtures: %v", err)
		}
		if _, err := db.Exec(cleanup, "DELETE FROM universities_data.departments WHERE id = $1", departmentID); err != nil {
			t.Errorf("clean department fixture: %v", err)
		}
	}()

	jwt := auth.NewJWTManager("groups-test", time.Minute)
	admin, err := jwt.Generate("test-admin", "admin")
	if err != nil {
		t.Fatal(err)
	}
	teacher, err := jwt.Generate("test-teacher", "teacher")
	if err != nil {
		t.Fatal(err)
	}
	handlerFor := func(pool *pgxpool.Pool) http.Handler {
		return router.New(router.Dependencies{
			JWTManager: jwt,
			Group:      group.NewGroupHandler(service.NewGroupService(postgres.NewGroupRepository(pool))),
		})
	}
	handler := handlerFor(db)
	request := func(handler http.Handler, path, token string, body []byte) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(body)).WithContext(ctx)
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}
	bulkBody := func(id int64, codes ...string) []byte {
		body, err := json.Marshal(group.BulkCreateGroupsRequest{DepartmentID: id, Codes: codes})
		if err != nil {
			t.Fatal(err)
		}
		return body
	}
	expectStatus := func(t *testing.T, rec *httptest.ResponseRecorder, status int) {
		t.Helper()
		if rec.Code != status {
			t.Fatalf("got %d %s, want HTTP %d", rec.Code, rec.Body, status)
		}
	}

	existing := prefix + "-old"
	single, err := json.Marshal(group.CreateGroupRequest{DepartmentID: departmentID, Code: existing})
	if err != nil {
		t.Fatal(err)
	}
	t.Run("admin permissions for both write routes", func(t *testing.T) {
		expectStatus(t, request(handler, "/api/groups", "", single), http.StatusUnauthorized)
		expectStatus(t, request(handler, "/api/groups", teacher, single), http.StatusForbidden)
		expectStatus(t, request(handler, "/api/groups", admin, single), http.StatusCreated)
		payload := bulkBody(departmentID, existing)
		expectStatus(t, request(handler, "/api/groups/bulk", "", payload), http.StatusUnauthorized)
		expectStatus(t, request(handler, "/api/groups/bulk", teacher, payload), http.StatusForbidden)
	})

	bulk := func(id int64, codes ...string) *httptest.ResponseRecorder {
		return request(handler, "/api/groups/bulk", admin, bulkBody(id, codes...))
	}
	t.Run("invalid requests", func(t *testing.T) {
		expectStatus(t, bulk(-1, prefix), http.StatusBadRequest)
		expectStatus(t, bulk(departmentID, " \t", "\n"), http.StatusBadRequest)
		expectStatus(t, bulk(departmentID, make([]string, 101)...), http.StatusBadRequest)
		expectStatus(t, bulk(departmentID, strings.Repeat("x", 64<<10)), http.StatusRequestEntityTooLarge)
		expectStatus(t, bulk(1_000_000_000, prefix), http.StatusNotFound)
	})
	t.Run("creates usable codes in input order and reports skips", func(t *testing.T) {
		first, second := prefix+"-2", prefix+"-1"
		tooLong := strings.Repeat("Г", 26)
		rec := bulk(departmentID, " "+first+" ", existing, first, tooLong, "path/group", second)
		expectStatus(t, rec, http.StatusOK)
		var result group.BulkCreateGroupsResult
		if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		if len(result.Created) != 2 || result.Created[0].Code != first || result.Created[1].Code != second ||
			len(result.Skipped) != 4 || strings.Contains(rec.Body.String(), "SQLSTATE") {
			t.Fatalf("unexpected report: %s", rec.Body)
		}
		retry := bulk(departmentID, first, second)
		expectStatus(t, retry, http.StatusOK)
		if err := json.Unmarshal(retry.Body.Bytes(), &result); err != nil || len(result.Created) != 0 || len(result.Skipped) != 2 {
			t.Fatalf("unexpected retry report: %s, decode error: %v", retry.Body, err)
		}
		var count int
		if err := db.QueryRow(ctx, "SELECT count(*) FROM universities_data.groups WHERE department_id = $1", departmentID).Scan(&count); err != nil || count != 3 {
			t.Fatalf("expected 3 persisted groups, got %d: %v", count, err)
		}
	})
	t.Run("concurrent batches can share a code", func(t *testing.T) {
		shared := prefix + "-same"
		responses := make(chan *httptest.ResponseRecorder, 2)
		for _, suffix := range []string{"-one", "-two"} {
			body := bulkBody(departmentID, shared, prefix+suffix)
			go func() { responses <- request(handler, "/api/groups/bulk", admin, body) }()
		}
		created := 0
		skipped := 0
		for range 2 {
			rec := <-responses
			expectStatus(t, rec, http.StatusOK)
			var result group.BulkCreateGroupsResult
			if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil {
				t.Fatal(err)
			}
			created += len(result.Created)
			skipped += len(result.Skipped)
		}
		if created != 3 || skipped != 1 {
			t.Fatalf("concurrent batch totals: %d created, %d skipped", created, skipped)
		}
	})
	t.Run("database errors are returned as a safe 500", func(t *testing.T) {
		unavailable, err := pgxpool.New(ctx, dsn)
		if err != nil {
			t.Fatal(err)
		}
		unavailable.Close()
		rec := request(handlerFor(unavailable), "/api/groups/bulk", admin, bulkBody(departmentID, prefix))
		expectStatus(t, rec, http.StatusInternalServerError)
		if strings.Contains(rec.Body.String(), "closed pool") || strings.Contains(rec.Body.String(), "skipped") {
			t.Fatalf("unexpected failure response: %s", rec.Body)
		}
	})
}
