package middleware

import (
	"net/http"

	"github.com/ongridio/ongrid/internal/manager/biz/artifact"
)

func ArtifactAccess(ids map[uint64]bool) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			next.ServeHTTP(w, r.WithContext(artifact.GrantAdmin(r.Context(), ids)))
		})
	}
}
