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
	"monitoring_backend/internal/config"
	"monitoring_backend/internal/http/handlers/user"
	"monitoring_backend/internal/http/router"
	"monitoring_backend/internal/repository/postgres"
	"monitoring_backend/internal/service"
)

func TestUpdateProfilePatronymic(t *testing.T) {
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

	isu := fmt.Sprintf("profile-test-%d", time.Now().UnixNano())
	if _, err := db.Exec(ctx, `
		INSERT INTO cores.users (isu, first_name, last_name, patronymic)
		VALUES ($1, 'Иван', 'Иванов', 'Петрович')
	`, isu); err != nil {
		t.Fatal(err)
	}
	defer func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := db.Exec(cleanupCtx, "DELETE FROM cores.users WHERE isu = $1", isu); err != nil {
			t.Errorf("clean profile fixture: %v", err)
		}
	}()

	jwt := auth.NewJWTManager("profile-test", time.Minute)
	token, err := jwt.Generate(isu, "student")
	if err != nil {
		t.Fatal(err)
	}
	handler := router.New(router.Dependencies{
		JWTManager: jwt,
		User:       user.NewUserHandler(service.NewUserService(postgres.NewUserRepository(db), nil), config.FaceUploadConfig{}),
	})
	for _, tc := range []struct {
		name       string
		payload    string
		status     int
		firstName  string
		patronymic string
	}{
		{"omitted preserves existing value", `{"first_name":" Иван ","last_name":"Иванов"}`, 200, "Иван", "Петрович"},
		{"invalid type preserves existing value", `{"first_name":"Не сохранится","last_name":"Иванов","patronymic":123}`, 400, "Иван", "Петрович"},
		{"NUL is a validation error", `{"first_name":"Иван\u0000","last_name":"Иванов"}`, 400, "Иван", "Петрович"},
		{"null clears existing value", `{"first_name":"Иван","last_name":"Иванов","patronymic":null}`, 200, "Иван", ""},
		{"string replaces existing value", `{"first_name":"Иван","last_name":"Иванов","patronymic":" Иванович "}`, 200, "Иван", "Иванович"},
		{"blank clears existing value", `{"first_name":"Иван","last_name":"Иванов","patronymic":" "}`, 200, "Иван", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPut, "/api/user/me", strings.NewReader(tc.payload)).WithContext(ctx)
			req.Header.Set("Authorization", "Bearer "+token)
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Code != tc.status {
				t.Fatalf("status = %d, want %d, response: %s", rec.Code, tc.status, rec.Body.String())
			}

			var firstName, patronymic string
			if err := db.QueryRow(ctx, "SELECT first_name, COALESCE(patronymic, '') FROM cores.users WHERE isu = $1", isu).
				Scan(&firstName, &patronymic); err != nil {
				t.Fatal(err)
			}
			if firstName != tc.firstName || patronymic != tc.patronymic {
				t.Fatalf("saved name = %q %q, want %q %q", firstName, patronymic, tc.firstName, tc.patronymic)
			}
			if tc.status == http.StatusOK {
				var result user.ProfileResponse
				if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil {
					t.Fatal(err)
				}
				if result.ISU != isu || result.FirstName != firstName ||
					(patronymic == "" && result.Patronymic != nil) ||
					(patronymic != "" && (result.Patronymic == nil || *result.Patronymic != patronymic)) {
					t.Fatalf("response differs from stored profile: %s", rec.Body.String())
				}
			}
		})
	}
}
