package router_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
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

func TestAssignRoles(t *testing.T) {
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

	isu := fmt.Sprintf("bulk-roles-%d", time.Now().UnixNano())
	concurrentISU := isu + "-concurrent"
	if _, err := db.Exec(ctx, "INSERT INTO cores.users (isu, first_name, last_name) VALUES ($1,'Test','Roles'),($2,'Test','Concurrent')", isu, concurrentISU); err != nil {
		t.Fatal(err)
	}
	defer func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := db.Exec(cleanupCtx, "DELETE FROM cores.users WHERE isu IN ($1,$2)", isu, concurrentISU); err != nil {
			t.Errorf("clean roles fixtures: %v", err)
		}
	}()

	jwt := auth.NewJWTManager("bulk-roles-test", time.Minute)
	repo := postgres.NewUserRepository(db)
	handler := router.New(router.Dependencies{
		JWTManager: jwt,
		User:       user.NewUserHandler(service.NewUserService(repo, nil), config.FaceUploadConfig{}),
	})
	admin, err := jwt.Generate("test-admin", "admin")
	if err != nil {
		t.Fatal(err)
	}
	teacher, err := jwt.Generate("test-teacher", "teacher")
	if err != nil {
		t.Fatal(err)
	}

	call := func(method, path, token, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body)).WithContext(ctx)
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}
	assign := func(account, token, fields string) *httptest.ResponseRecorder {
		return call(http.MethodPost, "/api/user/admin/roles", token, fmt.Sprintf(`{"isu":%q,%s}`, account, fields))
	}
	assertRoles := func(t *testing.T, account string, want ...string) {
		t.Helper()
		roles, err := repo.GetRoles(ctx, account)
		slices.Sort(roles)
		if err != nil || !slices.Equal(roles, want) {
			t.Fatalf("stored roles = %v, want %v, error: %v", roles, want, err)
		}
	}

	t.Run("legacy response and atomic batch", func(t *testing.T) {
		for _, tc := range []struct {
			token, fields, body string
			status              int
			roles               []string
		}{
			{teacher, `"roles":["student","teacher"]`, "", 403, nil},
			{admin, `"role":"student"`, `"ok"`, 201, []string{"student"}},
			{admin, `"roles":["admin","student"]`, "", 409, []string{"student"}},
			{admin, `"roles":["teacher","unknown"]`, "", 400, []string{"student"}},
			{admin, `"roles":["teacher","admin"]`, fmt.Sprintf(`{"isu":%q,"roles":["teacher","admin"]}`, isu), 201, []string{"admin", "student", "teacher"}},
		} {
			rec := assign(isu, tc.token, tc.fields)
			if rec.Code != tc.status || (tc.body != "" && strings.TrimSpace(rec.Body.String()) != tc.body) {
				t.Fatalf("assign %s: got %d %s, want %d %s", tc.fields, rec.Code, rec.Body, tc.status, tc.body)
			}
			assertRoles(t, isu, tc.roles...)
		}
	})

	t.Run("missing user", func(t *testing.T) {
		if rec := call(http.MethodGet, "/api/user/roles?isu=missing-"+isu, admin, ""); rec.Code != http.StatusNotFound {
			t.Fatalf("lookup returned %d: %s", rec.Code, rec.Body)
		}
		if rec := assign("missing-"+isu, admin, `"roles":["student","teacher"]`); rec.Code != http.StatusNotFound {
			t.Fatalf("assign returned %d: %s", rec.Code, rec.Body)
		}
	})

	t.Run("opposite orders produce one success and one conflict", func(t *testing.T) {
		_, err := db.Exec(ctx, `
			CREATE FUNCTION cores.pause_bulk_roles_test() RETURNS trigger LANGUAGE plpgsql AS $$
			BEGIN
				PERFORM pg_sleep(0.15);
				RETURN NEW;
			END;
			$$;
			CREATE TRIGGER pause_bulk_roles_test AFTER INSERT ON cores.users_roles FOR EACH ROW
			WHEN (NEW.isu LIKE 'bulk-roles-%-concurrent')
			EXECUTE FUNCTION cores.pause_bulk_roles_test();
		`)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if _, err := db.Exec(ctx, `
				DROP TRIGGER pause_bulk_roles_test ON cores.users_roles;
				DROP FUNCTION cores.pause_bulk_roles_test();
			`); err != nil {
				t.Errorf("clean trigger: %v", err)
			}
		})
		start := make(chan struct{})
		out := make(chan *httptest.ResponseRecorder, 2)
		for _, fields := range []string{`"roles":["teacher","admin"]`, `"roles":["admin","teacher"]`} {
			go func() {
				<-start
				out <- assign(concurrentISU, admin, fields)
			}()
		}
		close(start)
		a, b := <-out, <-out
		statuses := []int{a.Code, b.Code}
		slices.Sort(statuses)
		if !slices.Equal(statuses, []int{http.StatusCreated, http.StatusConflict}) {
			t.Fatalf("statuses = %v, responses: %s | %s", statuses, a.Body, b.Body)
		}
		assertRoles(t, concurrentISU, "admin", "teacher")
	})
}
