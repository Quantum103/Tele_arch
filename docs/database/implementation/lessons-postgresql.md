# Lessons Service PostgreSQL implementation

**Status:** implementation branch; review and real PostgreSQL verification required.  
**Migration:** `000002_lessons_persistence.up.sql`  
**Dependency:** Platform security foundation migration `000001`  
**Initial branch base SHA:** `a6b5baee526fe721c8d5fd651b4bfbb5a2da3ac2`  
**Synchronized target HEAD before PR:** `ed31df183dd797205951989cb48af4c1bfe7b19d`  
**Branch:** `implementation/postgresql-lessons`

## 1. Ownership boundary

Lessons owns course content and educational learning records. Student Identity, Telegram identity, account status, staff roles and current Curator Assignments remain owned by User Service. Auth remains the owner of staff authentication and authorization revisions. Platform owns the central audit ledger and signed-context verification primitives.

The Lessons schema stores only opaque external `student_id` and `curator_staff_id` values where the learning domain needs a reference or a historical snapshot. There are deliberately no foreign keys into `user` or `auth` schemas, no local student identity table, and no direct SQL to User/Auth relations.

The C1-D table `audit_events` is a shared Platform concern, not Lessons-owned. This migration therefore does not create `lessons.audit_events` or grant Lessons direct access to `platform.audit_events`. It creates `lessons.audit_outbox` as a local transactional outbox for Lessons-generated audit facts. A Platform audit relay/ingestion contract remains a separate integration requirement.

## 2. Lessons-owned tables

The C1-D Lessons-owned set contains 22 domain tables:

| Area | Tables |
|---|---|
| Catalog | `course_categories`, `courses`, `course_lessons` |
| Lesson identity and snapshots | `lessons`, `lesson_versions` |
| Question content | `lesson_questions`, `question_options`, `question_criteria`, `question_common_mistakes` |
| Bible references | `bible_passages`, `question_bible_passages` |
| Learning runs | `course_enrollments`, `course_enrollment_lessons`, `lesson_enrollments` |
| Answers and review | `student_answers`, `student_answer_options`, `answer_attempts`, `answer_attempt_options`, `answer_attempt_reviews` |
| Bible cache and publishing | `bible_chapters`, `bible_chapter_telegraph_links`, `bible_chapter_telegraph_jobs` |

Additional Lessons-owned infrastructure table: `audit_outbox`. It is not a replacement for the Platform ledger.

The migration creates PKs, FK constraints within Lessons, unique/check constraints, indexes, defaults, timestamps and explicit delete/update behavior. External identity columns have positive-ID checks but no cross-service FK.

## 3. Course and lesson lifecycle

- Categories are ordered; a default category is seeded.
- Courses start as drafts and can be published only when every course lesson has a published version with at least one question.
- A published course's membership is append-only. A new lesson may be appended while its first version is still a draft; it becomes visible to the published catalog when its version is published. Existing enrollment snapshots are not rewritten.
- Course position is unique per course. Advisory transaction locking serializes category ordering and course-run allocation.
- Course starts pin `lesson_id`, `lesson_version_id` and position in `course_enrollment_lessons`.
- Public catalog queries use the runtime pool. Staff authoring and publication repositories use the explicitly passed system pool after the existing staff authorization middleware has run.

## 4. Immutable lesson versions

A lesson has stable identity and separately numbered versions. Draft questions/options/criteria/common mistakes/Bible references can be edited only while the parent version is draft. Publication serializes against content writes by locking the lesson version and child question rows. Published and archived versions cannot be deleted; published snapshots cannot be edited or reactivated after archive.

Version publication requires questions. Single-choice questions require at least two options and exactly one correct option; multiple-choice questions require at least two options and at least one correct option. The course publication trigger locks candidate lesson versions while validating the complete course.

Composite FK constraints keep course-run snapshots, lesson enrollments, questions, answers and attempts attached to the exact lesson version used by that student. A new draft revision therefore does not rewrite the version referenced by existing enrollments or answer history.

## 5. Enrollment, progress and User Service integration

A course enrollment records an external student ID, course run, selected mode and optional curator snapshot. Lesson enrollment and progress are Lessons-owned. The current User Service APIs remain responsible for identity, account activity, course-mode policy, current curator assignment, assigned-student lists and curator authorization.

Lessons calls User Service through the existing internal service client for student lookups and curator authorization. No SQL crosses into User/Auth-owned schemas.

### Signed student RLS context — integration dependency

Lessons does not accept a pre-signed token in the Student DTO and does not cache or reuse a token across transactions. C2 tokens are bound to both `txid_current()` and `pg_backend_pid()`; reusing a token from an HTTP identity response in another repository transaction would be invalid and unsafe.

The repository wrapper exposes an injectable `StudentRLSContextIssuer` contract. For each student-scoped operation it:
1. begins the selected `lessons_runtime` transaction;
2. reads `txid_current()` and `pg_backend_pid()` from that exact transaction;
3. asks the trusted issuer for a short-lived User-origin token bound to the student ID, transaction ID and backend PID;
4. sets the returned token only with transaction-local `set_config('app.rls_context', token, true)`;
5. fails closed and rolls back with `ErrDatabaseContextUnavailable` if no trusted issuer is configured or signing fails.

The repository constructors accept an optional issuer for a future approved implementation. **No concrete issuer is wired in this branch.** C2 explicitly says the canonical signer is not integrated into Auth/User/Lessons and the HMAC key is not mounted into ordinary service containers. The current User Service Student DTO and identity endpoints also do not expose an approved token-signing contract. Lessons must not sign as `issuer=user`, read the protected HMAC key itself, or fall back to unsigned `app.rls_student_id`/`app.rls_telegram_id` settings.

As a result, student-scoped PostgreSQL operations currently return service-unavailable (HTTP 503) until a trusted signer implementation is provisioned and injected. Identity lookup/authorization may still succeed, but access to RLS-protected student rows remains unavailable. This is an explicit integration blocker, not a completed User Service token exchange.

## 6. Answers and curator review

Current answers and selected options are written atomically in the submission transaction. Each attempt stores an immutable submitted-text/selected-option snapshot and a unique per-enrollment idempotency key. Processing state transitions are constrained to pending → running → completed/failed. Finalized evaluation content and curator review history cannot be rewritten.

Review records are append-only for the attempt and use the domain's existing decisions `approved` and `needs_revision`. Curator access is checked through User Service before and again inside the review workflow. A review does not mutate the student's submitted snapshot. Course completion after curator review is computed transactionally from the pinned lesson versions and latest attempt reviews.

Runtime receives column-level SELECT on question prompts and option text only. It cannot read expected answer, correctness flags, scoring criteria or curator-only common-mistake material through its database role. Curator/evaluator flows use the explicitly selected system pool after service authorization.

## 7. Bible content and Telegraph jobs

`bible_chapters` is a local cache keyed by translation/book/chapter and stores source metadata plus content SHA-256. `bible_chapter_telegraph_links` identifies the exact cached content version. `bible_chapter_telegraph_jobs` is a durable queue and is intentionally not FK-bound to the cache: a job may be queued before the chapter is fetched.

The Telegraph worker:
1. waits for Lessons readiness;
2. idempotently backfills published Bible references;
3. claims work with `FOR UPDATE SKIP LOCKED`, lease expiry and a random lease token;
4. loads/validates the chapter through `BibleChapterService`;
5. reuses an existing link for the same content hash or calls Telegraph;
6. persists the link and acknowledges only the current lease owner;
7. retries with bounded exponential backoff and marks jobs failed after 10 attempts.

The worker starts only when `LESSONS_TELEGRAPH_ACCESS_TOKEN` or `LESSONS_TELEGRAPH_ACCESS_TOKEN_FILE` is configured. Without it, the HTTP service starts and the worker is disabled. Shutdown cancels active work and leaves an interrupted lease to expire for recovery. The external Telegraph API has no idempotency key; a process crash after remote page creation but before the local link is saved can still create an orphan/duplicate remote page on retry. Local job/link state remains recoverable and duplicate local links are constrained.

## 8. RLS and database pools

- `lessons_runtime` is the default pool, must be NOSUPERUSER/NOBYPASSRLS, and owns public catalog reads, student-scoped learning, submissions, Bible cache and queue operations.
- `lessons_system` is selected only by explicit repository composition for staff authoring/publication, User-authorized curator review, evaluation worker transitions, dashboard and privacy workflows. The role is a transitional C0 BYPASSRLS role; it is not the default pool.
- Student learning tables use ENABLE + FORCE ROW LEVEL SECURITY. Policies derive student identity only through `lessons.current_student_id()`, which calls C2 `platform.current_rls_context('lessons','lessons','learning','access','student')`.
- The migration does not trust legacy unsigned identity GUCs.
- `search_path` is set explicitly on Lessons SQL functions; repository SQL table references are schema-qualified.
- Runtime cannot CREATE in the Lessons schema and receives no broad SELECT on answer-key columns.

The system pool remains a transitional privileged boundary from C0/C2. A follow-up must replace broad BYPASSRLS operations with registered signed actor/system-operation contexts or narrowly scoped Platform-owned security functions, then revoke the legacy system role. The current branch does not claim that migration is complete.

## 9. Migration and configuration

Global migration version `000002` is reserved for Lessons in `docs/database/migration-version-registry.md` and depends on Platform migration `000001`. Filename:

`db/migrations/000002_lessons_persistence.up.sql`

Apply it only through the shared Migration Engine. The engine is responsible for global advisory locking, immutable migration checksums, ordered application and history validation. Do not edit the file after it has been applied to an environment; ship any later correction under a new global version.

Lessons config reads:
- `LESSONS_DATABASE_URL` / `LESSONS_DATABASE_URL_FILE`;
- `LESSONS_SYSTEM_DATABASE_URL` / `LESSONS_SYSTEM_DATABASE_URL_FILE`;
- optional `LESSONS_TELEGRAPH_ACCESS_TOKEN` / `LESSONS_TELEGRAPH_ACCESS_TOKEN_FILE`;
- optional `LESSONS_TELEGRAPH_AUTHOR_NAME`.

The application never accepts migrator credentials. The system URL is required because the current service has explicitly authorized administrative/background repository paths.

## 10. Readiness

The Lessons readiness checker pings the runtime pool, verifies all required Lessons tables, validates the effective role is exactly `lessons_runtime` with neither BYPASSRLS nor SUPERUSER, and verifies the Lessons and C2 context helper/verifier functions and schema privilege. It deliberately does not connect with system or migrator credentials for readiness.

## 11. Tests and local commands

Run each Go module independently:

```sh
cd lessons
GOWORK=off go test ./...
GOWORK=off go vet ./...
GOWORK=off go build ./...
```

The real-PostgreSQL RLS integration test is opt-in and requires a disposable database with migrations 000001/000002 applied, an active C2 HMAC key provisioned, and both roles configured. The test signs a User-origin context directly with the existing C2 signer only inside the disposable test harness; production Lessons code does not mint that token:

```sh
LESSONS_TEST_RUNTIME_DATABASE_URL='postgres://lessons_runtime:...@localhost:5432/tele_arch?sslmode=disable' \
LESSONS_TEST_SYSTEM_DATABASE_URL='postgres://lessons_system:...@localhost:5432/tele_arch?sslmode=disable' \
LESSONS_TEST_CONTEXT_HMAC_KEY_FILE='/secure/test/platform-context-hmac-key' \
LESSONS_TEST_CONTEXT_KEY_ID='[provisioned-key-id]' \
GOWORK=off go test ./internal/database -run TestLessonsRuntimeRLSIsolation -count=1 -v
```

This test verifies runtime/system role flags, signed student row isolation, ignored unsigned GUC spoofing, cross-student insert denial, invalid HMAC, transaction replay denial and transaction-local context cleanup. A second real-PostgreSQL test verifies course/version publication, immutable question/version snapshots, unique course order, answer-attempt idempotency, immutable answer snapshots and curator review history. A repository wrapper test verifies the injectable signer receives the exact active transaction ID/backend and settings are cleared after COMMIT/ROLLBACK. Use only a disposable database: the test creates and removes course/category/enrollment fixtures.

Migration integration tests are part of the shared PostgreSQL Migration Engine suite and must execute against a disposable PostgreSQL 18 instance:

```sh
cd db/migrate
TELE_ARCH_MIGRATION_TEST_DATABASE_URL='postgres://postgres:...@localhost:5432/tele_arch?sslmode=disable' go test -count=1 -v ./...
```

**Execution status for this branch:** no Go or real-PostgreSQL pass is claimed. This environment has Go 1.23.2 while project modules require Go 1.27.0; Docker and `psql` are unavailable. The Go-modules workflow was extended to run for `implementation/**` pushes and PRs targeting `integration/postgresql-foundation`. A compile-time test defect found during review (undeclared local count variable in the invalid-HMAC test) was corrected. However, the latest Go-module and PostgreSQL 18 Actions jobs terminate before executing any workflow step: GitHub reports empty `steps`, `runner_id=0`, and no runner name; job logs are unavailable. This indicates the jobs never acquired a runner, so it is not evidence that the source tests passed or failed. Re-run these checks when GitHub Actions can provision a runner, then run the opt-in PostgreSQL RLS suite with provisioned test secrets. Do not treat skipped or unstarted tests as passed.

## 12. Outstanding integration requirements

1. Implement and securely provision a trusted `StudentRLSContextIssuer` that obtains a User-origin signature for each exact active Lessons transaction/backend. The current branch contains the injection contract and transaction binding but no concrete issuer; student RLS operations intentionally fail closed until it is provided.
2. Run the Lessons module's Go test/vet/build using Go 1.27 and run the real PostgreSQL RLS test with a provisioned C2 key.
3. Validate migration 000002 by the shared Runner on PostgreSQL 18, including checksum/history and second-run idempotency.
4. Implement a Platform audit outbox relay/ingestion contract; `lessons.audit_outbox` is durable local state but is not yet drained into `platform.audit_events`.
5. Replace the transitional `lessons_system` BYPASSRLS role with registered system-operation contexts or narrowly scoped security functions.
6. Confirm Telegraph access token secret delivery in the deployment configuration. The application supports `_FILE`, but a deployment must mount/provide it to enable the worker.
