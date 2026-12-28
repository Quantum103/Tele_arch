package repository

import (
	"context"
	"errors"
	"fmt"

	"github.com/Quantum103/Tele_arch/lessons/internal/domain"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// studentRLSIdentity is attached only by repository methods after they receive
// an authenticated student identity from the application/service layer.
type studentRLSIdentity struct {
	studentID  int64
	telegramID int64
}

type studentRLSContextKey struct{}

type systemRLSContextKey struct{}

// StudentRLSContextIssuer is implemented only by a trusted signer. The signer
// receives metadata from the exact active transaction and must issue a unique,
// short-lived token bound to that transaction and backend.
type StudentRLSContextIssuer interface {
	IssueStudentContext(ctx context.Context, studentID, transactionID int64, backendPID int32) (string, error)
}

// withSystemAccess is reserved for repository operations that have their own
// staff/service authorization checks. Missing a student scope never grants it.
func withSystemAccess(ctx context.Context) context.Context {
	return context.WithValue(ctx, systemRLSContextKey{}, true)
}

func withStudentRLS(ctx context.Context, studentID int64) context.Context {
	if studentID <= 0 {
		return ctx
	}
	return context.WithValue(ctx, studentRLSContextKey{}, studentRLSIdentity{studentID: studentID})
}

func withTelegramRLS(ctx context.Context, telegramID int64) context.Context {
	if telegramID <= 0 {
		return ctx
	}
	return context.WithValue(ctx, studentRLSContextKey{}, studentRLSIdentity{telegramID: telegramID})
}

// scopedPool is deny-by-default: student operations use lessons_runtime with a
// User-issued, transaction-bound signed RLS token. Explicitly authorized service
// operations may select lessons_system; no unsigned GUC can establish identity.
type scopedPool struct {
	studentPool *pgxpool.Pool
	systemPool  *pgxpool.Pool
	issuer      StudentRLSContextIssuer
}

// newScopedPool keeps the existing one-pool constructor useful for focused tests.
func newScopedPool(pool *pgxpool.Pool) *scopedPool {
	return newScopedPoolWithPools(pool, pool)
}

func newScopedPoolWithPools(studentPool, systemPool *pgxpool.Pool, issuers ...StudentRLSContextIssuer) *scopedPool {
	var issuer StudentRLSContextIssuer
	if len(issuers) > 0 {
		issuer = issuers[0]
	}
	return &scopedPool{studentPool: studentPool, systemPool: systemPool, issuer: issuer}
}

func (p *scopedPool) begin(ctx context.Context, options pgx.TxOptions) (pgx.Tx, error) {
	if p == nil {
		return nil, errors.New("repository database pool is not configured")
	}
	identity, studentScoped := ctx.Value(studentRLSContextKey{}).(studentRLSIdentity)
	systemScoped, _ := ctx.Value(systemRLSContextKey{}).(bool)
	if studentScoped && systemScoped {
		return nil, errors.New("conflicting PostgreSQL student and system access contexts")
	}

	// Unmarked calls deliberately remain on lessons_runtime. Only repository
	// methods that explicitly opt into withSystemAccess can use lessons_system.
	selectedPool := p.studentPool
	if systemScoped {
		selectedPool = p.systemPool
	}
	if selectedPool == nil {
		return nil, errors.New("repository database pool is not configured")
	}
	tx, err := selectedPool.BeginTx(ctx, options)
	if err != nil {
		return nil, err
	}

	if studentScoped {
		if p.issuer == nil {
			_ = tx.Rollback(ctx)
			return nil, domain.ErrDatabaseContextUnavailable
		}
		var transactionID int64
		var backendPID int32
		if err := tx.QueryRow(ctx, `SELECT txid_current(), pg_backend_pid()`).Scan(&transactionID, &backendPID); err != nil {
			_ = tx.Rollback(ctx)
			return nil, err
		}
		token, err := p.issuer.IssueStudentContext(ctx, identity.studentID, transactionID, backendPID)
		if err != nil || token == "" {
			_ = tx.Rollback(ctx)
			if err != nil {
				return nil, fmt.Errorf("%w: trusted signer unavailable: %v", domain.ErrDatabaseContextUnavailable, err)
			}
			return nil, domain.ErrDatabaseContextUnavailable
		}
		_, err = tx.Exec(ctx, `
			SELECT set_config('app.rls_context', $1, true)
		`, token)
		if err != nil {
			_ = tx.Rollback(ctx)
			return nil, err
		}
	}
	return tx, nil
}

func (p *scopedPool) Begin(ctx context.Context) (pgx.Tx, error) {
	return p.begin(ctx, pgx.TxOptions{})
}

func (p *scopedPool) BeginTx(ctx context.Context, options pgx.TxOptions) (pgx.Tx, error) {
	return p.begin(ctx, options)
}

func (p *scopedPool) Exec(ctx context.Context, sql string, arguments ...any) (pgconn.CommandTag, error) {
	tx, err := p.begin(ctx, pgx.TxOptions{})
	if err != nil {
		return pgconn.CommandTag{}, err
	}
	tag, err := tx.Exec(ctx, sql, arguments...)
	if err != nil {
		_ = tx.Rollback(ctx)
		return pgconn.CommandTag{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return pgconn.CommandTag{}, err
	}
	return tag, nil
}

func (p *scopedPool) QueryRow(ctx context.Context, sql string, arguments ...any) pgx.Row {
	tx, err := p.begin(ctx, pgx.TxOptions{})
	if err != nil {
		return errorRow{err: err}
	}
	return scopedRow{row: tx.QueryRow(ctx, sql, arguments...), tx: tx, ctx: ctx}
}

func (p *scopedPool) Query(ctx context.Context, sql string, arguments ...any) (pgx.Rows, error) {
	tx, err := p.begin(ctx, pgx.TxOptions{})
	if err != nil {
		return nil, err
	}
	rows, err := tx.Query(ctx, sql, arguments...)
	if err != nil {
		_ = tx.Rollback(ctx)
		return nil, err
	}
	return &scopedRows{Rows: rows, tx: tx, ctx: ctx}, nil
}

type errorRow struct{ err error }

func (r errorRow) Scan(...any) error { return r.err }

type scopedRow struct {
	row pgx.Row
	tx  pgx.Tx
	ctx context.Context
}

func (r scopedRow) Scan(destination ...any) error {
	if err := r.row.Scan(destination...); err != nil {
		_ = r.tx.Rollback(r.ctx)
		return err
	}
	return r.tx.Commit(r.ctx)
}

type scopedRows struct {
	pgx.Rows
	tx        pgx.Tx
	ctx       context.Context
	finished  bool
	scanErr   error
	finishErr error
}

func (r *scopedRows) Next() bool {
	if r.finished {
		return false
	}
	next := r.Rows.Next()
	if !next {
		r.finish()
	}
	return next
}

func (r *scopedRows) Scan(destination ...any) error {
	err := r.Rows.Scan(destination...)
	if err != nil {
		r.scanErr = err
		r.finish()
	}
	return err
}

func (r *scopedRows) Err() error {
	err := r.Rows.Err()
	if !r.finished && err != nil {
		r.finish()
	}
	return errors.Join(err, r.finishErr)
}

func (r *scopedRows) Close() {
	r.finish()
}

func (r *scopedRows) finish() {
	if r.finished {
		return
	}
	r.finished = true
	rowsErr := r.Rows.Err()
	r.Rows.Close()
	if r.scanErr != nil || rowsErr != nil {
		r.finishErr = errors.Join(r.scanErr, rowsErr, r.tx.Rollback(r.ctx))
		return
	}
	r.finishErr = r.tx.Commit(r.ctx)
}
