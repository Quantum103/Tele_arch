package rlscontext

import "context"

type contextTokenKey struct{}

// WithToken attaches a service-signed database context token to a request context.
// Tokens must be issued by the owning identity service; this package never mints
// or upgrades an unsigned identity into a database credential.
func WithToken(ctx context.Context, token string) context.Context {
	return context.WithValue(ctx, contextTokenKey{}, token)
}

// TokenFromContext returns the signed token supplied by the owning service.
func TokenFromContext(ctx context.Context) (string, bool) {
	token, ok := ctx.Value(contextTokenKey{}).(string)
	return token, ok && token != ""
}
