package tasksession

import (
	"strings"
	"testing"

	"github.com/globulario/sensei/golang/architecture/admission"
	"github.com/globulario/sensei/golang/architecture/closureprotocol"
)

// globulario/sensei#394: prepare-change accepts a create operation, binds it to
// closure as a declared creation, and governs it as a create change.
func createPrepareOptions(files ...FileOperation) PrepareOptions {
	return PrepareOptions{
		RepositoryDomain: "github.com/example/project", Description: "add a test module",
		Mode: admission.ModeModify, TaskClass: "feature", RiskClass: "medium",
		DirectionRequirement: "preserve", GraphNT: "graph.nt", Files: files,
	}
}

func TestPrepareAcceptsCreateOperation(t *testing.T) {
	opts := createPrepareOptions(FileOperation{Operation: admission.OperationCreate, Path: "tests/test_new.py"})
	if err := validatePrepareOptions(opts); err != nil {
		t.Fatalf("a create-only modify task must validate: %v", err)
	}
}

func TestPrepareRejectsCreateOfAwarenessSource(t *testing.T) {
	opts := createPrepareOptions(FileOperation{Operation: admission.OperationCreate, Path: "docs/awareness/new_failure_modes.yaml"})
	if err := validatePrepareOptions(opts); err == nil || !strings.Contains(err.Error(), "sensei propose") {
		t.Fatalf("creating a canonical awareness source must be rejected, got %v", err)
	}
}

func TestCreateIsBoundToClosureAndGovernedAsCreate(t *testing.T) {
	req := TaskRequest{Mode: admission.ModeModify, Scope: TaskScope{Files: []FileOperation{
		{Operation: admission.OperationModify, Path: "a.go"},
		{Operation: admission.OperationCreate, Path: "a_new_test.go"},
	}}}
	cr := closureRequestFromTask(req, nil)
	if strings.Join(cr.Scope.Files, ",") != "a.go,a_new_test.go" || strings.Join(cr.Scope.CreateFiles, ",") != "a_new_test.go" {
		t.Fatalf("closure scope must bind the creation: %+v", cr.Scope)
	}
	plan := changePlanFromScope(req)
	if len(plan.Operations) != 2 || plan.Operations[1].Kind != closureprotocol.OperationCreate || plan.Operations[1].Target != "a_new_test.go" {
		t.Fatalf("change plan must govern the creation as create: %+v", plan.Operations)
	}
}
