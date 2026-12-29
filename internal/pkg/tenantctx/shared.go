package tenantctx

import "context"

type sharedKey struct{}

// WithSharedAccount marks a channel that reuses a service account to own
// sessions but has no verified individual Ongrid caller.
func WithSharedAccount(ctx context.Context) context.Context {
	return context.WithValue(ctx, sharedKey{}, true)
}

func SharedAccount(ctx context.Context) bool {
	shared, _ := ctx.Value(sharedKey{}).(bool)
	return shared
}
