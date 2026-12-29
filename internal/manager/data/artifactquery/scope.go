// Package artifactquery scopes created_by queries before counting or paging.
package artifactquery

import (
	"context"

	"gorm.io/gorm"

	"github.com/ongridio/ongrid/internal/manager/biz/artifact"
)

// ForCaller leaves internal scheduler and reconciliation queries intact.
// All user routes supply a verified tenant. Tools explicitly bind their actor.
func ForCaller(ctx context.Context, db *gorm.DB) *gorm.DB {
	q := db.WithContext(ctx)
	if id, bound := artifact.Caller(ctx); bound && !artifact.IsAdmin(ctx) {
		if id == 0 {
			return q.Where("1 = 0")
		}
		return q.Where("created_by = ?", id)
	}
	return q
}
