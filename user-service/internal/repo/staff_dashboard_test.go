package repository

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// dashboardScopeTestExecutor models the signed executor's deny-by-default
// contract. It rejects every database operation unless the caller supplied an
// authenticated actor scope or the repository explicitly selected User's
// signed service scope.
type dashboardScopeTestExecutor struct {
	checked int
}

func (e *dashboardScopeTestExecutor) hasScope(ctx context.Context) bool {
	if _, _, ok := ActorRLSIdentity(ctx); ok {
		return true
	}
	system, ok := ctx.Value(systemRLSContextKey{}).(bool)
	return ok && system
}

func (e *dashboardScopeTestExecutor) QueryRow(ctx context.Context, query string, _ ...any) pgx.Row {
	e.checked++
	if !e.hasScope(ctx) {
		return dashboardScopeTestRow{err: errors.New("database query has no signed RLS scope")}
	}

	switch {
	case strings.Contains(query, "role_codes &&"):
		return dashboardScopeTestRow{values: []any{true}}
	case strings.Contains(query, "COALESCE("):
		// The staff member has an active administrator role.
		return dashboardScopeTestRow{values: []any{true, false}}
	case strings.Contains(query, "count(*) FILTER"):
		return dashboardScopeTestRow{values: []any{int64(0), int64(0), int64(0)}}
	case strings.Contains(query, "SELECT EXISTS"):
		return dashboardScopeTestRow{values: []any{true}}
	default:
		return dashboardScopeTestRow{err: fmt.Errorf("unexpected dashboard query: %s", query)}
	}
}

func (e *dashboardScopeTestExecutor) Query(ctx context.Context, _ string, _ ...any) (pgx.Rows, error) {
	e.checked++
	if !e.hasScope(ctx) {
		return nil, errors.New("database query has no signed RLS scope")
	}
	return &dashboardScopeTestRows{}, nil
}

func (*dashboardScopeTestExecutor) Begin(context.Context) (pgx.Tx, error) {
	return nil, errors.New("unexpected Begin in dashboard test")
}

func (*dashboardScopeTestExecutor) BeginTx(context.Context, pgx.TxOptions) (pgx.Tx, error) {
	return nil, errors.New("unexpected BeginTx in dashboard test")
}

func (*dashboardScopeTestExecutor) Exec(context.Context, string, ...any) (pgconn.CommandTag, error) {
	return pgconn.CommandTag{}, errors.New("unexpected Exec in dashboard test")
}

type dashboardScopeTestRow struct {
	values []any
	err    error
}

func (r dashboardScopeTestRow) Scan(destinations ...any) error {
	if r.err != nil {
		return r.err
	}
	if len(destinations) != len(r.values) {
		return fmt.Errorf("scan destination count %d does not match value count %d", len(destinations), len(r.values))
	}
	for i, destination := range destinations {
		switch target := destination.(type) {
		case *bool:
			value, ok := r.values[i].(bool)
			if !ok {
				return fmt.Errorf("value %d is not bool", i)
			}
			*target = value
		case *int64:
			value, ok := r.values[i].(int64)
			if !ok {
				return fmt.Errorf("value %d is not int64", i)
			}
			*target = value
		default:
			return fmt.Errorf("unsupported dashboard scan destination %T", destination)
		}
	}
	return nil
}

// The query intentionally returns no students; the test is about scope
// propagation, not dashboard data aggregation.
type dashboardScopeTestRows struct {
	pgx.Rows
}

func (*dashboardScopeTestRows) Close()        {}
func (*dashboardScopeTestRows) Err() error     { return nil }
func (*dashboardScopeTestRows) Next() bool     { return false }

func TestGetDashboardIdentityStatisticsUsesSignedServiceRLSContext(t *testing.T) {
	executor := &dashboardScopeTestExecutor{}
	repository := NewStaffManagementRepository(executor)

	// This is the context shape of a service-token-authenticated internal call:
	// there is no browser staff-session actor context attached to the request.
	_, err := repository.GetDashboardIdentityStatistics(context.Background(), 42, "UTC", 30)
	if err != nil {
		t.Fatalf("GetDashboardIdentityStatistics() error = %v; want signed service scope", err)
	}
	if executor.checked < 4 {
		t.Fatalf("checked %d database operations, want dashboard queries to run", executor.checked)
	}
}
