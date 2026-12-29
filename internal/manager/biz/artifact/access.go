// Package artifact defines the identity shared by hosted pages, reports,
// capture sessions and workflow results. Background jobs run without a
// request identity. Tool entry points always bind an actor, even if unknown.
package artifact

import (
	"context"

	"github.com/ongridio/ongrid/internal/pkg/tenantctx"
)

type actorKey struct{}
type adminKey struct{}

// WithActor binds a trusted tool invocation to its initiating account. A
// missing actor must never turn a tool invocation into a background job.
func WithActor(ctx context.Context, id uint64) context.Context {
	return context.WithValue(ctx, actorKey{}, id)
}

func Caller(ctx context.Context) (uint64, bool) {
	if id, ok := ctx.Value(actorKey{}).(uint64); ok {
		return id, true
	}
	t, ok := tenantctx.From(ctx)
	return t.UserID, ok
}

// GrantAdmin is called after JWT verification for explicitly configured admins.
func GrantAdmin(ctx context.Context, ids map[uint64]bool) context.Context {
	t, ok := tenantctx.From(ctx)
	if ok && t.Role == "admin" && t.UserID != 0 && ids[t.UserID] {
		return context.WithValue(ctx, adminKey{}, t.UserID)
	}
	return ctx
}

func IsAdmin(ctx context.Context) bool {
	grant, ok := ctx.Value(adminKey{}).(uint64)
	id, _ := Caller(ctx)
	return ok && grant == id
}

func CanAccess(ctx context.Context, owner uint64) bool {
	id, _ := Caller(ctx)
	return (id != 0 && id == owner) || IsAdmin(ctx)
}
