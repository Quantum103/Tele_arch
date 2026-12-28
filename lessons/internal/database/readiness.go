package database

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5/pgxpool"
)

// ReadinessChecker verifies that the runtime pool can reach the expected
// Lessons-owned schema and the C2 verifier without using system or migrator
// credentials.
type ReadinessChecker struct {
	pool *pgxpool.Pool
}

func NewReadinessChecker(pool *pgxpool.Pool) *ReadinessChecker {
	return &ReadinessChecker{pool: pool}
}

func (r *ReadinessChecker) Ping(ctx context.Context) error {
	if r == nil || r.pool == nil {
		return fmt.Errorf("Lessons runtime PostgreSQL pool is not configured")
	}
	return r.pool.Ping(ctx)
}

func (r *ReadinessChecker) CheckReady(ctx context.Context) error {
	if err := r.Ping(ctx); err != nil {
		return fmt.Errorf("ping Lessons runtime PostgreSQL: %w", err)
	}

	requiredTables := []string{
		"course_categories", "courses", "course_lessons",
		"lessons", "lesson_versions", "lesson_questions",
		"question_options", "question_criteria", "question_common_mistakes",
		"bible_passages", "question_bible_passages",
		"course_enrollments", "course_enrollment_lessons", "lesson_enrollments",
		"student_answers", "student_answer_options", "answer_attempts",
		"answer_attempt_options", "answer_attempt_reviews",
		"bible_chapters", "bible_chapter_telegraph_links", "bible_chapter_telegraph_jobs",
		"audit_outbox",
	}
	var tableCount int
	if err := r.pool.QueryRow(ctx, `
		SELECT count(*)::integer
		FROM unnest($1::text[]) AS required(name)
		WHERE pg_catalog.to_regclass(pg_catalog.format('%I.%I', 'lessons', required.name)) IS NOT NULL
	`, requiredTables).Scan(&tableCount); err != nil {
		return fmt.Errorf("inspect Lessons schema tables: %w", err)
	}
	if tableCount != len(requiredTables) {
		return fmt.Errorf("Lessons schema is incomplete: found %d of %d required tables", tableCount, len(requiredTables))
	}

	var currentRole string
	var bypassRLS, superuser, schemaUsage bool
	var lessonsContextFunction, platformContextFunction, platformVerifierFunction bool
	err := r.pool.QueryRow(ctx, `
		SELECT current_user,
		       role.rolbypassrls,
		       role.rolsuper,
		       pg_catalog.has_schema_privilege(current_user, 'lessons', 'USAGE'),
		       pg_catalog.to_regprocedure('lessons.current_student_id()') IS NOT NULL
		         AND pg_catalog.has_function_privilege(current_user, 'lessons.current_student_id()', 'EXECUTE'),
		       pg_catalog.to_regprocedure('platform.current_rls_context(text,text,text,text,text)') IS NOT NULL
		         AND pg_catalog.has_function_privilege(current_user, 'platform.current_rls_context(text,text,text,text,text)', 'EXECUTE'),
		       pg_catalog.to_regprocedure('platform.verify_rls_context(text,text,text,text,text,text)') IS NOT NULL
		         AND pg_catalog.has_function_privilege(current_user, 'platform.verify_rls_context(text,text,text,text,text,text)', 'EXECUTE')
		FROM pg_catalog.pg_roles AS role
		WHERE role.rolname = current_user
	`).Scan(&currentRole, &bypassRLS, &superuser, &schemaUsage,
		&lessonsContextFunction, &platformContextFunction, &platformVerifierFunction)
	if err != nil {
		return fmt.Errorf("inspect Lessons runtime grants and security functions: %w", err)
	}
	if currentRole != "lessons_runtime" || bypassRLS || superuser {
		return fmt.Errorf("Lessons runtime identity is unsafe: role=%s BYPASSRLS=%t SUPERUSER=%t", currentRole, bypassRLS, superuser)
	}
	if !schemaUsage || !lessonsContextFunction || !platformContextFunction || !platformVerifierFunction {
		return fmt.Errorf("Lessons runtime is missing required schema privileges or C2 security functions")
	}
	return nil
}
