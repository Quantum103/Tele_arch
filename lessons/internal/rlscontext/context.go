package rlscontext

import "context"

type tokenKey struct{}

// WithToken attaches the opaque database context token issued by User/Auth.
// Lessons never signs or elevates an unsigned identity itself.
func WithToken(ctx context.Context, token string) context.Context {
	return context.WithValue(ctx, tokenKey{}, token)
}

// TokenFromContext returns the signed token supplied by the owning service.
func TokenFromContext(ctx context.Context) (string, bool) {
	token, ok := ctx.Value(tokenKey{}).(string)
	return token, ok && token != ""
}
