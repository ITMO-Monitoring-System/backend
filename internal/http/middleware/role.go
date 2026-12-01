package middleware

import (
	"net/http"

	"monitoring_backend/internal/http/response"
)

func RequireRole(required string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			role, _ := Role(r.Context())
			if role != required {
				response.WriteError(w, http.StatusForbidden, required+" only")
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}
