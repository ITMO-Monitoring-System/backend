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
	"monitoring_backend/internal/http/handlers/subject"
	"monitoring_backend/internal/http/router"
	"monitoring_backend/internal/repository/postgres"
	"monitoring_backend/internal/service"
)

func TestRenameSubject(t *testing.T) {
	dsn := os.Getenv("ITMO_TEST_CATALOG_DSN")
	if dsn == "" {
		t.Skip("set ITMO_TEST_CATALOG_DSN to an isolated migrated PostgreSQL database")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	db, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	original := fmt.Sprintf("subject-rename-%d", time.Now().UnixNano())
	duplicate := original + "-duplicate"
	var id int64
	if err := db.QueryRow(ctx, "INSERT INTO universities_data.subjects (name) VALUES ($1) RETURNING id", original).Scan(&id); err != nil {
		t.Fatal(err)
	}
	defer func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := db.Exec(cleanupCtx, "DELETE FROM universities_data.subjects WHERE id = $1 OR name = $2", id, duplicate); err != nil {
			t.Errorf("clean subject fixtures: %v", err)
		}
	}()
	if _, err := db.Exec(ctx, "INSERT INTO universities_data.subjects (name) VALUES ($1)", duplicate); err != nil {
		t.Fatal(err)
	}

	jwt := auth.NewJWTManager("subject-test", time.Minute)
	handler := router.New(router.Dependencies{
		JWTManager: jwt,
		Subject:    subject.NewSubjectHandler(service.NewSubjectService(db, postgres.NewSubjectRepository(db))),
	})
	longName := strings.Repeat("Ф", 125-len(original)) + original
	for _, tc := range []struct {
		label  string
		role   string
		id     int64
		name   string
		status int
		saved  string
	}{
		{"missing token", "", id, "changed", 401, original},
		{"non-admin", "teacher", id, "changed", 403, original},
		{"whitespace-only name", "admin", id, " \t\u00a0 ", 400, original},
		{"too long", "admin", id, longName + "й", 400, original},
		{"invalid character", "admin", id, "название\u0000", 400, original},
		{"duplicate after trimming", "admin", id, " " + duplicate + " ", 409, original},
		{"missing subject", "admin", 0, "valid", 404, original},
		{"valid name at boundary, with spaces", "admin", id, "\t " + longName + " ", 200, longName},
	} {
		t.Run(tc.label, func(t *testing.T) {
			body, _ := json.Marshal(subject.UpdateSubjectRequest{Name: tc.name})
			req := httptest.NewRequest(http.MethodPut, fmt.Sprintf("/api/subjects/%d", tc.id), bytes.NewReader(body)).WithContext(ctx)
			if tc.role != "" {
				token, err := jwt.Generate("subject-test", tc.role)
				if err != nil {
					t.Fatal(err)
				}
				req.Header.Set("Authorization", "Bearer "+token)
			}
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Code != tc.status {
				t.Fatalf("status = %d, want %d: %s", rec.Code, tc.status, rec.Body)
			}
			var actual string
			if err := db.QueryRow(ctx, "SELECT name FROM universities_data.subjects WHERE id = $1", id).Scan(&actual); err != nil || actual != tc.saved {
				t.Fatalf("stored name = %q, want %q, err = %v", actual, tc.saved, err)
			}
			if rec.Code == http.StatusOK {
				var result subject.SubjectResponse
				if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil || result.ID != id || result.Name != actual {
					t.Fatalf("unexpected updated subject: %s, err = %v", rec.Body, err)
				}
			}
		})
	}
}
