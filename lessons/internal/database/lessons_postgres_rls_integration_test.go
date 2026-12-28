package database

import (
	"context"
	"encoding/base64"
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

	var systemRole string
	var systemBypass, systemSuperuser bool
	if err := systemPool.QueryRow(ctx, `
		SELECT current_user, role.rolbypassrls, role.rolsuper
		FROM pg_catalog.pg_roles AS role
		WHERE role.rolname = current_user
	`).Scan(&systemRole, &systemBypass, &systemSuperuser); err != nil {
		t.Fatalf("inspect system role flags: %v", err)
	}
	if systemRole != "lessons_system" || !systemBypass || systemSuperuser {
		t.Fatalf("unexpected system identity: role=%s BYPASSRLS=%t SUPERUSER=%t", systemRole, systemBypass, systemSuperuser)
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

	if _, err := tx.Exec(ctx, "SAVEPOINT cross_student_insert"); err != nil {
		_ = tx.Rollback(ctx)
		t.Fatalf("create cross-student insert savepoint: %v", err)
	}
	_, err = tx.Exec(ctx, `
		INSERT INTO lessons.course_enrollments(student_id, course_id, run_number, mode, status)
		VALUES ($1, $2, 99, 'ai', 'in_progress')
	`, studentB, courseID)
	if err == nil {
		_ = tx.Rollback(ctx)
		t.Fatalf("runtime inserted a course enrollment for another student")
	}
	pgErr, ok := err.(*pgconn.PgError)
	if !ok || pgErr.Code != "42501" {
		_ = tx.Rollback(ctx)
		if ok {
			t.Fatalf("cross-student insert returned SQLSTATE %s, want 42501", pgErr.Code)
		}
		t.Fatalf("cross-student insert returned non-PostgreSQL error: %v", err)
	}
	if _, err := tx.Exec(ctx, "ROLLBACK TO SAVEPOINT cross_student_insert"); err != nil {
		_ = tx.Rollback(ctx)
		t.Fatalf("rollback rejected cross-student insert: %v", err)
	}
	if _, err := tx.Exec(ctx, "RELEASE SAVEPOINT cross_student_insert"); err != nil {
		_ = tx.Rollback(ctx)
		t.Fatalf("release cross-student insert savepoint: %v", err)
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

	// Create a token bound to the current transaction/backend, then corrupt
	// only the HMAC bytes so the verifier reaches and rejects signature validation.
	invalidTx, err := runtimePool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		t.Fatalf("begin invalid-signature transaction: %v", err)
	}
	var invalidTxID int64
	var invalidBackendPID int32
	if err := invalidTx.QueryRow(ctx, `SELECT txid_current(), pg_backend_pid()`).Scan(&invalidTxID, &invalidBackendPID); err != nil {
		_ = invalidTx.Rollback(ctx)
		t.Fatalf("read invalid-signature transaction binding: %v", err)
	}
	validForInvalidTx := signStudentContext(t, key, keyID, studentA, invalidTxID, invalidBackendPID)
	tokenParts := strings.SplitN(validForInvalidTx, ".", 2)
	if len(tokenParts) != 2 {
		_ = invalidTx.Rollback(ctx)
		t.Fatalf("signed context token has invalid shape")
	}
	signature, err := base64.RawURLEncoding.DecodeString(tokenParts[1])
	if err != nil || len(signature) == 0 {
		_ = invalidTx.Rollback(ctx)
		t.Fatalf("decode signed context signature: %v", err)
	}
	signature[0] ^= 0xff
	invalidSignatureToken := tokenParts[0] + "." + base64.RawURLEncoding.EncodeToString(signature)
	if _, err := invalidTx.Exec(ctx, `SELECT set_config('app.rls_context', $1, true)`, invalidSignatureToken); err != nil {
		_ = invalidTx.Rollback(ctx)
		t.Fatalf("set invalid-signature token: %v", err)
	}
	var invalidCount int
	err = invalidTx.QueryRow(ctx, `SELECT count(*) FROM lessons.course_enrollments`).Scan(&invalidCount)
	_ = invalidTx.Rollback(ctx)
	if err == nil {
		t.Fatalf("database accepted a token with a modified HMAC signature")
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


// TestLessonsPublishedSnapshotsAndCourseInvariants exercises real database
// triggers/constraints against a disposable migrated database. It needs only
// the system pool because the assertions target authoring and immutable records.
func TestLessonsPublishedSnapshotsAndCourseInvariants(t *testing.T) {
	systemURL := strings.TrimSpace(os.Getenv("LESSONS_TEST_SYSTEM_DATABASE_URL"))
	if systemURL == "" {
		t.Skip("LESSONS_TEST_SYSTEM_DATABASE_URL is required for Lessons schema integration tests")
	}
	cfg, err := pgxpool.ParseConfig(systemURL)
	if err != nil {
		t.Fatalf("parse system database URL: %v", err)
	}
	pool, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatalf("open lessons_system pool: %v", err)
	}
	defer pool.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := pool.Ping(ctx); err != nil {
		t.Fatalf("ping lessons_system: %v", err)
	}
	tx, err := pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		t.Fatalf("begin disposable invariant transaction: %v", err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()

	suffix := strconv.FormatInt(time.Now().UnixNano(), 10)
	var categoryID, courseID, lessonID, firstVersionID, secondVersionID int64
	var sortOrder int
	if err := tx.QueryRow(ctx, `
		SELECT COALESCE(max(sort_order), 0) + 1 FROM lessons.course_categories
	`).Scan(&sortOrder); err != nil {
		t.Fatalf("allocate category ordering: %v", err)
	}
	if err := tx.QueryRow(ctx, `
		INSERT INTO lessons.course_categories(title, sort_order, is_default)
		VALUES ($1, $2, false)
		RETURNING id
	`, "C3-C integration "+suffix, sortOrder).Scan(&categoryID); err != nil {
		t.Fatalf("insert disposable category: %v", err)
	}
	expectSavepointFailure(t, ctx, tx, "course_insert_cannot_bypass_publication", `
		INSERT INTO lessons.courses(category_id, slug, title, status, published_at)
		VALUES ($1, $2, 'Direct published insert must fail', 'published', now())
	`, categoryID, "c3c-invalid-published-"+suffix)
	if err := tx.QueryRow(ctx, `
		INSERT INTO lessons.courses(category_id, slug, title, status)
		VALUES ($1, $2, $3, 'draft')
		RETURNING id
	`, categoryID, "c3c-integration-"+suffix, "C3-C immutable snapshots").Scan(&courseID); err != nil {
		t.Fatalf("insert disposable course: %v", err)
	}
	if err := tx.QueryRow(ctx, `
		INSERT INTO lessons.lessons DEFAULT VALUES RETURNING id
	`).Scan(&lessonID); err != nil {
		t.Fatalf("insert lesson identity: %v", err)
	}
	expectSavepointFailure(t, ctx, tx, "lesson_version_insert_cannot_bypass_publication", `
		INSERT INTO lessons.lesson_versions(lesson_id, version_number, title, status, published_at)
		VALUES ($1, 99, 'Direct published insert must fail', 'published', now())
	`, lessonID)
	if err := tx.QueryRow(ctx, `
		INSERT INTO lessons.lesson_versions(lesson_id, version_number, title, status)
		VALUES ($1, 1, 'Version one', 'draft')
		RETURNING id
	`, lessonID).Scan(&firstVersionID); err != nil {
		t.Fatalf("insert first draft version: %v", err)
	}
	var firstQuestionID int64
	if err := tx.QueryRow(ctx, `
		INSERT INTO lessons.lesson_questions(lesson_version_id, question_number, prompt, answer_type)
		VALUES ($1, 1, 'Question one', 'single_choice')
		RETURNING id
	`, firstVersionID).Scan(&firstQuestionID); err != nil {
		t.Fatalf("insert first draft question: %v", err)
	}
	var firstOptionID, secondOptionID int64
	if err := tx.QueryRow(ctx, `
		INSERT INTO lessons.question_options(question_id, option_key, option_text, sort_order, is_correct)
		VALUES ($1, 'a', 'Correct option', 1, true)
		RETURNING id
	`, firstQuestionID).Scan(&firstOptionID); err != nil {
		t.Fatalf("insert correct question option: %v", err)
	}
	if err := tx.QueryRow(ctx, `
		INSERT INTO lessons.question_options(question_id, option_key, option_text, sort_order, is_correct)
		VALUES ($1, 'b', 'Incorrect option', 2, false)
		RETURNING id
	`, firstQuestionID).Scan(&secondOptionID); err != nil {
		t.Fatalf("insert incorrect question option: %v", err)
	}
	if _, err := tx.Exec(ctx, `
		UPDATE lessons.lesson_versions SET status = 'published' WHERE id = $1
	`, firstVersionID); err != nil {
		t.Fatalf("publish valid lesson version: %v", err)
	}

	expectSavepointFailure(t, ctx, tx, "published_question_immutable", `
		UPDATE lessons.lesson_questions SET prompt = 'tampered' WHERE id = $1
	`, firstQuestionID)
	expectSavepointFailure(t, ctx, tx, "published_version_immutable", `
		UPDATE lessons.lesson_versions SET title = 'tampered' WHERE id = $1
	`, firstVersionID)

	if _, err := tx.Exec(ctx, `
		INSERT INTO lessons.course_lessons(course_id, lesson_id, position)
		VALUES ($1, $2, 1)
	`, courseID, lessonID); err != nil {
		t.Fatalf("link first lesson to draft course: %v", err)
	}
	var secondLessonID int64
	if err := tx.QueryRow(ctx, `
		INSERT INTO lessons.lessons DEFAULT VALUES RETURNING id
	`).Scan(&secondLessonID); err != nil {
		t.Fatalf("insert second lesson identity: %v", err)
	}
	expectSavepointFailure(t, ctx, tx, "duplicate_course_position", `
		INSERT INTO lessons.course_lessons(course_id, lesson_id, position)
		VALUES ($1, $2, 1)
	`, courseID, secondLessonID)

	if _, err := tx.Exec(ctx, `
		UPDATE lessons.courses SET status = 'published' WHERE id = $1
	`, courseID); err != nil {
		t.Fatalf("publish structurally valid course: %v", err)
	}
	expectSavepointFailure(t, ctx, tx, "published_course_delete", `
		DELETE FROM lessons.courses WHERE id = $1
	`, courseID)

	const externalStudentID int64 = 9876543210123
	var courseEnrollmentID int64
	if err := tx.QueryRow(ctx, `
		INSERT INTO lessons.course_enrollments(
			student_id, course_id, run_number, mode, curator_staff_id, status
		)
		VALUES ($1, $2, 1, 'curator', 9001, 'in_progress')
		RETURNING id
	`, externalStudentID, courseID).Scan(&courseEnrollmentID); err != nil {
		t.Fatalf("insert course enrollment: %v", err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO lessons.course_enrollment_lessons(course_enrollment_id, lesson_id, lesson_version_id, position)
		VALUES ($1, $2, $3, 1)
	`, courseEnrollmentID, lessonID, firstVersionID); err != nil {
		t.Fatalf("pin first lesson version in course enrollment: %v", err)
	}
	expectSavepointFailure(t, ctx, tx, "course_run_snapshot_immutable", `
		UPDATE lessons.course_enrollment_lessons
		SET lesson_version_id = $1
		WHERE course_enrollment_id = $2 AND lesson_id = $3
	`, firstVersionID+1, courseEnrollmentID, lessonID)

	var lessonEnrollmentID, answerID, attemptID int64
	if err := tx.QueryRow(ctx, `
		INSERT INTO lessons.lesson_enrollments(
			student_id, lesson_id, lesson_version_id, course_enrollment_id, mode,
			current_question_id, status, started_at, completed_at
		)
		VALUES ($1, $2, $3, $4, 'curator', $5, 'completed', now(), now())
		RETURNING id
	`, externalStudentID, lessonID, firstVersionID, courseEnrollmentID, firstQuestionID).Scan(&lessonEnrollmentID); err != nil {
		t.Fatalf("insert completed lesson enrollment: %v", err)
	}
	if err := tx.QueryRow(ctx, `
		INSERT INTO lessons.student_answers(enrollment_id, lesson_version_id, question_id, answer_text)
		VALUES ($1, $2, $3, '')
		RETURNING id
	`, lessonEnrollmentID, firstVersionID, firstQuestionID).Scan(&answerID); err != nil {
		t.Fatalf("insert current student answer: %v", err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO lessons.student_answer_options(answer_id, question_id, option_id)
		VALUES ($1, $2, $3)
	`, answerID, firstQuestionID, firstOptionID); err != nil {
		t.Fatalf("insert current selected option: %v", err)
	}
	if err := tx.QueryRow(ctx, `
		INSERT INTO lessons.answer_attempts(
			answer_id, enrollment_id, lesson_version_id, question_id, idempotency_key,
			submitted_answer_text, processing_status
		)
		VALUES ($1, $2, $3, $4, '00000000-0000-4000-8000-000000000001', '', 'pending')
		RETURNING id
	`, answerID, lessonEnrollmentID, firstVersionID, firstQuestionID).Scan(&attemptID); err != nil {
		t.Fatalf("insert immutable answer attempt: %v", err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO lessons.answer_attempt_options(attempt_id, question_id, option_id)
		VALUES ($1, $2, $3)
	`, attemptID, firstQuestionID, firstOptionID); err != nil {
		t.Fatalf("insert answer attempt option snapshot: %v", err)
	}
	expectSavepointFailure(t, ctx, tx, "duplicate_answer_idempotency_key", `
		INSERT INTO lessons.answer_attempts(
			answer_id, enrollment_id, lesson_version_id, question_id, idempotency_key,
			submitted_answer_text, processing_status
		)
		VALUES ($1, $2, $3, $4, '00000000-0000-4000-8000-000000000001', '', 'pending')
	`, answerID, lessonEnrollmentID, firstVersionID, firstQuestionID)
	expectSavepointFailure(t, ctx, tx, "answer_attempt_snapshot_immutable", `
		UPDATE lessons.answer_attempts SET submitted_answer_text = 'tampered' WHERE id = $1
	`, attemptID)
	expectSavepointFailure(t, ctx, tx, "attempt_option_snapshot_immutable", `
		UPDATE lessons.answer_attempt_options SET option_id = $1 WHERE attempt_id = $2
	`, secondOptionID, attemptID)
	if _, err := tx.Exec(ctx, `
		INSERT INTO lessons.answer_attempt_reviews(answer_attempt_id, curator_staff_id, decision, feedback)
		VALUES ($1, 9001, 'approved', '')
	`, attemptID); err != nil {
		t.Fatalf("insert curator review record: %v", err)
	}
	expectSavepointFailure(t, ctx, tx, "curator_review_history_immutable", `
		UPDATE lessons.answer_attempt_reviews SET decision = 'needs_revision' WHERE answer_attempt_id = $1
	`, attemptID)
	expectSavepointFailure(t, ctx, tx, "duplicate_curator_review", `
		INSERT INTO lessons.answer_attempt_reviews(answer_attempt_id, curator_staff_id, decision, feedback)
		VALUES ($1, 9001, 'approved', '')
	`, attemptID)

	if err := tx.QueryRow(ctx, `
		INSERT INTO lessons.lesson_versions(lesson_id, version_number, title, status)
		VALUES ($1, 2, 'Version two', 'draft')
		RETURNING id
	`, lessonID).Scan(&secondVersionID); err != nil {
		t.Fatalf("insert second draft version: %v", err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO lessons.lesson_questions(lesson_version_id, question_number, prompt, answer_type)
		VALUES ($1, 1, 'Question one revised', 'free_text')
	`, secondVersionID); err != nil {
		t.Fatalf("insert question in second draft: %v", err)
	}
	if _, err := tx.Exec(ctx, `
		UPDATE lessons.lesson_versions
		SET status = 'archived', updated_at = clock_timestamp()
		WHERE id = $1
	`, firstVersionID); err != nil {
		t.Fatalf("archive first lesson version: %v", err)
	}
	if _, err := tx.Exec(ctx, `
		UPDATE lessons.lesson_versions
		SET status = 'published'
		WHERE id = $1
	`, secondVersionID); err != nil {
		t.Fatalf("publish second lesson version: %v", err)
	}
	var pinnedVersionID int64
	if err := tx.QueryRow(ctx, `
		SELECT lesson_version_id
		FROM lessons.course_enrollment_lessons
		WHERE course_enrollment_id = $1 AND lesson_id = $2
	`, courseEnrollmentID, lessonID).Scan(&pinnedVersionID); err != nil {
		t.Fatalf("read pinned lesson snapshot: %v", err)
	}
	if pinnedVersionID != firstVersionID {
		t.Fatalf("existing course run changed lesson version from %d to %d", firstVersionID, pinnedVersionID)
	}
	expectSavepointFailure(t, ctx, tx, "archived_version_delete", `
		DELETE FROM lessons.lesson_versions WHERE id = $1
	`, firstVersionID)

	// Roll back the fixture transaction; none of the disposable rows survive.
	if err := tx.Rollback(ctx); err != nil {
		t.Fatalf("rollback disposable invariant transaction: %v", err)
	}
}

func expectSavepointFailure(t *testing.T, ctx context.Context, tx pgx.Tx, name, statement string, args ...any) {
	t.Helper()
	if _, err := tx.Exec(ctx, "SAVEPOINT "+name); err != nil {
		t.Fatalf("create savepoint %s: %v", name, err)
	}
	if _, err := tx.Exec(ctx, statement, args...); err == nil {
		_ = tx.RollbackTo(ctx, name)
		t.Fatalf("statement unexpectedly succeeded; expected database invariant %s", name)
	}
	if _, err := tx.Exec(ctx, "ROLLBACK TO SAVEPOINT "+name); err != nil {
		t.Fatalf("recover from expected database error at %s: %v", name, err)
	}
	if _, err := tx.Exec(ctx, "RELEASE SAVEPOINT "+name); err != nil {
		t.Fatalf("release savepoint %s: %v", name, err)
	}
}
