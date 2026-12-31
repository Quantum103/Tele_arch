package repository

import (
	"context"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5"
)

// curatorAssignmentScopeCaptureExecutor stops at transaction creation and
// records the context selected by AssignStudentCurator.
type curatorAssignmentScopeCaptureExecutor struct {
	DatabaseExecutor
	beginContext context.Context
}

func (e *curatorAssignmentScopeCaptureExecutor) BeginTx(ctx context.Context, _ pgx.TxOptions) (pgx.Tx, error) {
	e.beginContext = ctx
	return nil, errors.New("stop after capturing transaction context")
}

func TestAssignStudentCuratorUsesSignedServiceScopeAndPreservesActorMetadata(t *testing.T) {
	executor := &curatorAssignmentScopeCaptureExecutor{}
	repository := NewStaffManagementRepository(executor)
	actorContext := WithActorRLS(context.Background(), 7, 11, "validated-session-for-staff-7")

	err := repository.AssignStudentCurator(actorContext, 7, 21, 42)
	if err == nil {
		t.Fatal("AssignStudentCurator() error = nil, want captured BeginTx error")
	}
	if executor.beginContext == nil {
		t.Fatal("AssignStudentCurator() did not start a transaction")
	}
	if system, ok := executor.beginContext.Value(systemRLSContextKey{}).(bool); !ok || !system {
		t.Fatal("AssignStudentCurator() did not select signed User service RLS context")
	}
	actorID, revision, ok := ActorRLSIdentity(executor.beginContext)
	if !ok || actorID != 7 || revision != 11 {
		t.Fatalf("AssignStudentCurator() lost verified actor metadata: actorID=%d revision=%d ok=%t", actorID, revision, ok)
	}
}
