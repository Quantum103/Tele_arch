package database

import (
	"context"
	"strings"
	"testing"

	"github.com/Quantum103/Tele_arch/user-service/internal/config"
)

func TestOpenRejectsNonRuntimeRoleBeforeConnecting(t *testing.T) {
	cfg := config.DatabaseConfig{
		Host: "127.0.0.1",
		Port: 5432,
		Name: "test",
		User: "bible_runtime",
		Password: "runtime-secret",
		SSLMode: "disable",
		MaxConns: 1,
		MinConns: 1,
	}
	_, err := Open(context.Background(), cfg)
	if err == nil {
		t.Fatal("Open() accepted a database role other than user_runtime")
	}
	if !strings.Contains(err.Error(), "user_runtime") {
		t.Fatalf("Open() error = %v, want explicit user_runtime requirement", err)
	}
}

func TestOpenRejectsInvalidPoolCapacity(t *testing.T) {
	cfg := config.DatabaseConfig{User: "user_runtime", MaxConns: 0}
	_, err := Open(context.Background(), cfg)
	if err == nil || !strings.Contains(err.Error(), "MaxConns") && !strings.Contains(err.Error(), "DATABASE_MAX_CONNS") {
		t.Fatalf("Open() error = %v, want invalid pool capacity", err)
	}
}
