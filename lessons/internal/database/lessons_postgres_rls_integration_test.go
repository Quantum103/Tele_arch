package database

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Quantum103/Tele_arch/shared/pkg/rlscontext"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// TestLessonsRuntimeRLSIsolation requires a disposable database after migrations
// 000001 and 000002 have been applied and the C2 signing key has been provisioned.
// It intentionally skips when the three explicit test variables are absent.
func TestLessonsRuntimeRLSIsolation(t *testing.T) {
	runtimeURL := strings.TrimSpace(os.Getenv("LESSONS_TEST_RUNTIME_DATABASE_URL"))
	systemURL := strings.TrimSpace(os.Getenv("LESSONS_TEST_SYSTEM_DATABASE_URL"))
	keyFile := strings.TrimSpace(os.Getenv("LESSONS_TEST_CONTEXT_HMAC_KEY_FILE"))
	keyID := strings.TrimSpace(os.Getenv("LESSONS_TEST_CONTEXT_KEY_ID"))
	if runtimeURL == "" || systemURL == "" || keyFile == "" || keyID == "" {
		t.Skip("LESSONS_TEST_RUNTIME_DATABASE_URL, LESSONS_TEST_SYSTEM_DATABASE_URL, LESSONS_TEST_CONTEXT_HMAC_KEY_FILE, and LESSONS_TEST_CONTEXT_KEY_ID are required")
	}

	key, err := rlscontext.LoadKeyFile(keyFile)
	if err != nil {
		t.Fatalf("load disposable test HMAC key: %v", err)
	}

	runtimeCfg, err := pgxpool.ParseConfig(runtimeURL)
	if err != nil {
		t.Fatalf("parse runtime database URL: %v", err)
	}
	// Reuse the same backend after COMMIT to prove transaction-local cleanup.
	runtimeCfg.MaxConns = 1
	runtimeCfg.MinConns = 1
	runtimePool, err := pgxpool.NewWithConfig(context.Background(), runtimeCfg)
	if err != nil {
		t.Fatalf("open lessons_runtime pool: %v", err)
	}
	defer runtimePool.Close()

	systemCfg, err := pgxpool.ParseConfig(systemURL)
	if err != nil {
		t.Fatalf("parse system database URL: %v", err)
	}
	systemPool, err := pgxpool.NewWithConfig(context.Background(), systemCfg)
	if err != nil {
		t.Fatalf("open lessons_system pool: %v", err)
	}
	defer systemPool.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := runtimePool.Ping(ctx); err != nil {
		t.Fatalf("ping lessons_runtime: %v", err)
	}
	if err := systemPool.Ping(ctx); err != nil {
		t.Fatalf("ping lessons_system: %v", err)
	}

	var runtimeRole string
	var bypassRLS, superuser bool
	if err := runtimePool.QueryRow(ctx, `
		SELECT current_user, role.rolbypassrls, role.rolsuper
		FROM pg_catalog.pg_roles AS role
		WHERE role.rolname = current_user
	`).Scan(&runtimeRole, &bypassRLS, &superuser); err != nil {
		t.Fatalf("inspect runtime role flags: %v", err)
	}
	if runtimeRole != "lessons_runtime" || bypassRLS || superuser {
		t.Fatalf("unsafe runtime identity: role=%s BYPASSRLS=%t SUPERUSER=%t", runtimeRole, bypassRLS, superuser)
	}

	studentA := time.Now().UnixNano()
	studentB := studentA + 1
	slug := fmt.Sprintf("lessons-rls-it-%d", studentA)
	var categoryID, courseID int64
	if err := systemPool.QueryRow(ctx, `
		INSERT INTO lessons.course_categories(title, sort_order, is_default)
		VALUES ($1, (SELECT COALESCE(max(sort_order), 0) + 1 FROM lessons.course_categories), false)
		RETURNING id
	`, slug).Scan(&categoryID); err != nil {
		t.Fatalf("create disposable course category: %v", err)
	}
	defer func() {
		_, _ = systemPool.Exec(context.Background(), `DELETE FROM lessons.course_enrollments WHERE student_id IN ($1, $2)`, studentA, studentB)
		_, _ = systemPool.Exec(context.Background(), `DELETE FROM lessons.courses WHERE id = $1`, courseID)
		_, _ = systemPool.Exec(context.Background(), `DELETE FROM lessons.course_categories WHERE id = $1`, categoryID)
	}()
	if err := systemPool.QueryRow(ctx, `
		INSERT INTO lessons.courses(category_id, slug, title, status)
		VALUES ($1, $2, 'RLS integration test', 'draft')
		RETURNING id
	`, categoryID, slug).Scan(&courseID); err != nil {
		t.Fatalf("create disposable course: %v", err)
	}
	for index, studentID := range []int64{studentA, studentB} {
		if _, err := systemPool.Exec(ctx, `
			INSERT INTO lessons.course_enrollments(student_id, course_id, run_number, mode, status)
			VALUES ($1, $2, $3, 'ai', 'in_progress')
		`, studentID, courseID, index+1); err != nil {
			t.Fatalf("seed course enrollment for student %d: %v", index, err)
		}
	}

	tx, err := runtimePool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		t.Fatalf("begin signed student transaction: %v", err)
	}
	var transactionID int64
	var backendPID int32
	if err := tx.QueryRow(ctx, `SELECT txid_current(), pg_backend_pid()`).Scan(&transactionID, &backendPID); err != nil {
		_ = tx.Rollback(ctx)
		t.Fatalf("read transaction binding: %v", err)
	}
	token := signStudentContext(t, key, keyID, studentA, transactionID, backendPID)
	if _, err := tx.Exec(ctx, `
		SELECT set_config('app.rls_context', $1, true),
		       set_config('app.rls_student_id', $2, true),
		       set_config('app.rls_telegram_id', $3, true)
	`, token, strconv.FormatInt(studentB, 10), strconv.FormatInt(studentB, 10)); err != nil {
		_ = tx.Rollback(ctx)
		t.Fatalf("set signed context and forged legacy GUCs: %v", err)
	}

	rows, err := tx.Query(ctx, `SELECT student_id FROM lessons.course_enrollments ORDER BY student_id`)
	if err != nil {
		_ = tx.Rollback(ctx)
		t.Fatalf("query course enrollments under signed context: %v", err)
	}
	var visible []int64
	for rows.Next() {
		var studentID int64
		if err := rows.Scan(&studentID); err != nil {
			rows.Close()
			_ = tx.Rollback(ctx)
			t.Fatalf("scan visible student ID: %v", err)
		}
		visible = append(visible, studentID)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		_ = tx.Rollback(ctx)
		t.Fatalf("iterate visible enrollments: %v", err)
	}
	rows.Close()
	if len(visible) != 1 || visible[0] != studentA {
		_ = tx.Rollback(ctx)
		t.Fatalf("RLS returned student rows %v; want only %d despite forged unsigned GUCs", visible, studentA)
	}

	_, err = tx.Exec(ctx, `
		INSERT INTO lessons.course_enrollments(student_id, course_id, run_number, mode, status)
		VALUES ($1, $2, 99, 'ai', 'in_progress')
	`, studentB, courseID)
	if err == nil {
		_ = tx.Rollback(ctx)
		t.Fatalf("runtime inserted a course enrollment for another student")
	}
	if pgErr, ok := err.(*pgconn.PgError); ok && pgErr.Code != "42501" {
		_ = tx.Rollback(ctx)
		t.Fatalf("cross-student insert returned SQLSTATE %s, want 42501", pgErr.Code)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit signed student transaction: %v", err)
	}

	var leaked string
	if err := runtimePool.QueryRow(ctx, `SELECT COALESCE(current_setting('app.rls_context', true), '')`).Scan(&leaked); err != nil {
		t.Fatalf("inspect GUC after COMMIT: %v", err)
	}
	if leaked != "" {
		t.Fatalf("signed context leaked from transaction: %q", leaked)
	}

	// Replaying a token from the previous transaction/backend scope is rejected.
	replayTx, err := runtimePool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		t.Fatalf("begin replay transaction: %v", err)
	}
	if _, err := replayTx.Exec(ctx, `SELECT set_config('app.rls_context', $1, true)`, token); err != nil {
		_ = replayTx.Rollback(ctx)
		t.Fatalf("set replayed token: %v", err)
	}
	var count int
	err = replayTx.QueryRow(ctx, `SELECT count(*) FROM lessons.course_enrollments`).Scan(&count)
	_ = replayTx.Rollback(ctx)
	if err == nil {
		t.Fatalf("token replayed in another transaction was accepted (visible count %d)", count)
	}

	// An unsigned identity GUC without app.rls_context must fail closed.
	unsignedTx, err := runtimePool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		t.Fatalf("begin unsigned-context transaction: %v", err)
	}
	if _, err := unsignedTx.Exec(ctx, `
		SELECT set_config('app.rls_student_id', $1, true),
		       set_config('app.rls_telegram_id', $1, true)
	`, strconv.FormatInt(studentB, 10)); err != nil {
		_ = unsignedTx.Rollback(ctx)
		t.Fatalf("set forged legacy GUCs: %v", err)
	}
	err = unsignedTx.QueryRow(ctx, `SELECT count(*) FROM lessons.course_enrollments`).Scan(&count)
	_ = unsignedTx.Rollback(ctx)
	if err == nil {
		t.Fatalf("unsigned student identity GUCs unexpectedly authorized a query")
	}
}

func signStudentContext(
	t *testing.T,
	key []byte,
	keyID string,
	studentID int64,
	transactionID int64,
	backendPID int32,
) string {
	t.Helper()
	nonce, err := rlscontext.NewNonce()
	if err != nil {
		t.Fatalf("create RLS context nonce: %v", err)
	}
	now := time.Now().UTC()
	token, err := rlscontext.Sign(rlscontext.Claims{
		KeyID: keyID,
		Issuer: "user",
		Caller: "lessons-service",
		Audience: "lessons",
		Schema: "lessons",
		Resource: "learning",
		Action: "access",
		Type: rlscontext.StudentContext,
		SubjectID: strconv.FormatInt(studentID, 10),
		TransactionID: transactionID,
		BackendPID: backendPID,
		Nonce: nonce,
		IssuedAt: now,
		ExpiresAt: now.Add(2 * time.Minute),
	}, key)
	if err != nil {
		t.Fatalf("sign student context: %v", err)
	}
	return token
}
