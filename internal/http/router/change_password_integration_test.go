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
	"golang.org/x/crypto/bcrypt"

	"monitoring_backend/internal/auth"
	authhandler "monitoring_backend/internal/http/handlers/auth"
	"monitoring_backend/internal/http/router"
	"monitoring_backend/internal/repository/postgres"
	"monitoring_backend/internal/service"
	"monitoring_backend/internal/service/common"
)

type gatedPasswordRepository struct {
	postgres.UserRepository
	read    chan<- struct{}
	release <-chan struct{}
}

func (r gatedPasswordRepository) GetUserPassword(ctx context.Context, isu string) (string, error) {
	hash, err := r.UserRepository.GetUserPassword(ctx, isu)
	if err != nil {
		return "", err
	}
	r.read <- struct{}{}
	select {
	case <-r.release:
		return hash, nil
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

func TestChangePassword(t *testing.T) {
	dsn := os.Getenv("ITMO_TEST_CATALOG_DSN")
	if dsn == "" {
		t.Skip("set ITMO_TEST_CATALOG_DSN to an isolated migrated PostgreSQL database")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	db, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	repo := postgres.NewUserRepository(db)

	isu := fmt.Sprintf("password-test-%d", time.Now().UnixNano())
	const currentPassword = "current-test-password"
	currentHash, err := common.HashPassword(currentPassword)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(ctx, "INSERT INTO cores.users (isu, first_name, last_name) VALUES ($1,'Test','Student')", isu); err != nil {
		t.Fatal(err)
	}
	defer func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := db.Exec(cleanupCtx, "DELETE FROM cores.users WHERE isu = $1", isu); err != nil {
			t.Errorf("clean password fixture: %v", err)
		}
	}()
	if _, err := db.Exec(ctx, "INSERT INTO cores.users_passwords (isu,password) VALUES ($1,$2)", isu, currentHash); err != nil {
		t.Fatal(err)
	}

	jwt := auth.NewJWTManager("password-test", time.Minute)
	token, err := jwt.Generate(isu, "student")
	if err != nil {
		t.Fatal(err)
	}
	newRouter := func(userRepo postgres.UserRepository) http.Handler {
		return router.New(router.Dependencies{
			JWTManager:  jwt,
			AuthHandler: authhandler.NewAuthHandler(service.NewAuthService(userRepo, jwt, nil, nil)),
		})
	}
	change := func(handler http.Handler, old, next string) *httptest.ResponseRecorder {
		payload, _ := json.Marshal(authhandler.ChangePasswordRequest{OldPassword: old, NewPassword: next})
		req := httptest.NewRequest(http.MethodPost, "/api/auth/change-password", strings.NewReader(string(payload))).WithContext(ctx)
		req.Header.Set("Authorization", "Bearer "+token)
		res := httptest.NewRecorder()
		handler.ServeHTTP(res, req)
		return res
	}
	handler := newRouter(repo)

	t.Run("bad current password keeps session usable", func(t *testing.T) {
		res := change(handler, "incorrect", "valid-new-password")
		if res.Code != http.StatusUnprocessableEntity {
			t.Fatalf("status = %d, want 422, response: %s", res.Code, res.Body)
		}
	})

	t.Run("password length counts characters and bytes", func(t *testing.T) {
		for _, next := range []string{"бвг", strings.Repeat("г", 37)} {
			res := change(handler, currentPassword, next)
			if res.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400, response: %s", res.Code, res.Body)
			}
		}
	})

	t.Run("commit failure preserves old password", func(t *testing.T) {
		_, err := db.Exec(ctx, `
			CREATE FUNCTION cores.reject_s3_password_change() RETURNS trigger LANGUAGE plpgsql AS $$
			BEGIN
				RAISE EXCEPTION 'injected commit failure';
			END;
			$$;
			CREATE CONSTRAINT TRIGGER reject_s3_password_change
			AFTER UPDATE ON cores.users_passwords
			DEFERRABLE INITIALLY DEFERRED FOR EACH ROW
			WHEN (NEW.isu LIKE 'password-test-%')
			EXECUTE FUNCTION cores.reject_s3_password_change();
		`)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if _, err := db.Exec(ctx, `
				DROP TRIGGER reject_s3_password_change ON cores.users_passwords;
				DROP FUNCTION cores.reject_s3_password_change();
			`); err != nil {
				t.Errorf("clean deferred trigger: %v", err)
			}
		})

		res := change(handler, currentPassword, "valid-new-password")
		if res.Code != http.StatusInternalServerError || strings.Contains(res.Body.String(), "injected") {
			t.Fatalf("want generic 500, got %d: %s", res.Code, res.Body)
		}
		if hash, err := repo.GetUserPassword(ctx, isu); err != nil || hash != currentHash {
			t.Fatalf("hash changed after failed commit or query errored: %v", err)
		}
	})

	t.Run("only one concurrent change succeeds", func(t *testing.T) {
		read := make(chan struct{}, 2)
		release := make(chan struct{})
		gated := newRouter(gatedPasswordRepository{UserRepository: repo, read: read, release: release})
		type result struct {
			password string
			response *httptest.ResponseRecorder
		}
		results := make(chan result, 2)
		for _, next := range []string{"first-new-password", "second-new-password"} {
			go func() { results <- result{next, change(gated, currentPassword, next)} }()
		}
		for range 2 {
			select {
			case <-read:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
		}
		close(release)

		var winner string
		var conflicts int
		for range 2 {
			result := <-results
			switch result.response.Code {
			case http.StatusOK:
				winner = result.password
			case http.StatusConflict:
				conflicts++
			default:
				t.Fatalf("unexpected status %d: %s", result.response.Code, result.response.Body)
			}
		}
		if winner == "" || conflicts != 1 {
			t.Fatalf("want one successful change and one conflict, got %d conflicts", conflicts)
		}
		hash, err := repo.GetUserPassword(ctx, isu)
		if err != nil || bcrypt.CompareHashAndPassword([]byte(hash), []byte(winner)) != nil {
			t.Fatalf("stored hash does not match the successful request: %v", err)
		}
	})
}
