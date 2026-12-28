package repository

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// This optional real-PostgreSQL test verifies that only the signed-context GUC
// is set by the repository wrapper and that transaction-local values are cleared
// after COMMIT and ROLLBACK. Set TEST_DATABASE_URL to a disposable database.
func TestSignedRLSContextDoesNotLeakAcrossPooledTransactions(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("TEST_DATABASE_URL"))
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL is not configured")
	}
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatalf("parse TEST_DATABASE_URL: %v", err)
	}
	cfg.MaxConns = 1
	cfg.MinConns = 1
	pool, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatalf("open test PostgreSQL pool: %v", err)
	}
	defer pool.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := pool.Ping(ctx); err != nil {
		t.Fatalf("ping test PostgreSQL: %v", err)
	}

	scoped := newScopedPoolWithPools(pool, pool)
	if _, err := scoped.begin(withStudentRLS(ctx, 701), pgx.TxOptions{}); err == nil {
		t.Fatal("student-scoped operations without a User-issued signed token must fail closed")
	}

	assertCleared := func(stage string) {
		t.Helper()
		var token, unsignedStudent, unsignedTelegram string
		err := pool.QueryRow(ctx, `
			SELECT COALESCE(current_setting('app.rls_context', true), ''),
			       COALESCE(current_setting('app.rls_student_id', true), ''),
			       COALESCE(current_setting('app.rls_telegram_id', true), '')
		`).Scan(&token, &unsignedStudent, &unsignedTelegram)
		if err != nil {
			t.Fatalf("%s: inspect transaction-local GUCs: %v", stage, err)
		}
		if token != "" || unsignedStudent != "" || unsignedTelegram != "" {
			t.Fatalf("%s: context leaked across transaction boundary: token=%q student=%q telegram=%q",
				stage, token, unsignedStudent, unsignedTelegram)
		}
	}

	const signedToken = "trusted-issuer-token-placeholder"
	issuer := &testStudentRLSContextIssuer{token: signedToken}
	scoped = newScopedPoolWithPools(pool, pool, issuer)
	studentCtx := withStudentRLS(ctx, 701)
	tx, err := scoped.begin(studentCtx, pgx.TxOptions{})
	if err != nil {
		t.Fatalf("begin signed student transaction: %v", err)
	}
	var token, unsignedStudent, unsignedTelegram string
	var transactionID int64
	var backendPID int32
	if err := tx.QueryRow(ctx, `
		SELECT COALESCE(current_setting('app.rls_context', true), ''),
		       COALESCE(current_setting('app.rls_student_id', true), ''),
		       COALESCE(current_setting('app.rls_telegram_id', true), ''),
		       txid_current(), pg_backend_pid()
	`).Scan(&token, &unsignedStudent, &unsignedTelegram, &transactionID, &backendPID); err != nil {
		_ = tx.Rollback(ctx)
		t.Fatalf("inspect signed student context inside transaction: %v", err)
	}
	if token != signedToken {
		_ = tx.Rollback(ctx)
		t.Fatalf("signed context not set transaction-locally: got %q", token)
	}
	if issuer.studentID != 701 || issuer.transactionID != transactionID || issuer.backendPID != backendPID {
		_ = tx.Rollback(ctx)
		t.Fatalf("issuer did not receive transaction-bound student claims: %+v", issuer)
	}
	if unsignedStudent != "" || unsignedTelegram != "" {
		_ = tx.Rollback(ctx)
		t.Fatalf("unsigned identity GUCs must not be set: student=%q telegram=%q", unsignedStudent, unsignedTelegram)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit signed student transaction: %v", err)
	}
	assertCleared("after commit")

	tx, err = scoped.begin(studentCtx, pgx.TxOptions{})
	if err != nil {
		t.Fatalf("begin signed student rollback transaction: %v", err)
	}
	if err := tx.Rollback(ctx); err != nil {
		t.Fatalf("rollback signed student transaction: %v", err)
	}
	assertCleared("after rollback")
}


type testStudentRLSContextIssuer struct {
	token         string
	studentID     int64
	transactionID int64
	backendPID    int32
}

func (i *testStudentRLSContextIssuer) IssueStudentContext(
	_ context.Context,
	studentID, transactionID int64,
	backendPID int32,
) (string, error) {
	i.studentID = studentID
	i.transactionID = transactionID
	i.backendPID = backendPID
	return i.token, nil
}
