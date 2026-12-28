package rlscontext

import (
	"context"
	"testing"
)

func TestTokenFromContext(t *testing.T) {
	if _, ok := TokenFromContext(context.Background()); ok {
		t.Fatal("empty context must not contain a token")
	}
	const token = "token-issued-by-user"
	ctx := WithToken(context.Background(), token)
	got, ok := TokenFromContext(ctx)
	if !ok || got != token {
		t.Fatalf("TokenFromContext = %q, %t; want %q, true", got, ok, token)
	}
}
