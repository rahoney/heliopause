package application

import (
	"context"
	"errors"
	"fmt"

	"github.com/rahoney/heliopause/internal/core/domain"
	"github.com/rahoney/heliopause/internal/core/ports"
)

// ProjectSetPolicy evaluates complete project coverage without constructing a
// primary-artifact graph for project download/build operations.
type ProjectSetPolicy interface {
	EvaluateProjectSet(domain.InspectedProjectSet) (domain.PolicyDecision, error)
}

// Optional source-neutral batch capability, parallel to InspectGraph. The
// adapter derives its closure from the complete verified acquired set.
type projectAwareInspection interface {
	InspectProject(context.Context, domain.ProjectDependencySnapshot, map[domain.DependencyNodeID]domain.AcquiredArtifact) (map[domain.DependencyNodeID]domain.InspectionReport, error)
}

// Some source adapters bind general dependency semantics to frozen selection
// controls. The complete acquired-set/static gate remains the same boundary.
type projectSelectionAwareInspection interface {
	InspectProjectSelection(context.Context, domain.ProjectDependencyUpdate, map[domain.DependencyNodeID]domain.AcquiredArtifact) (map[domain.DependencyNodeID]domain.InspectionReport, error)
}

// ProjectInspectService reuses the existing per-entry acquire/verify/inspect/
// Evidence/Policy/run lifecycle for each exact project snapshot dependency.
type ProjectInspectService struct {
	entry          *InstallInspectService
	policy         ProjectSetPolicy
	controlName    string
	controlCheck   domain.CheckRequirement
	inspectControl func(context.Context, domain.RunID, domain.ResolvedArtifactIdentity, domain.ProjectControlFile) (domain.InspectionReport, error)
}

// ProjectPolicyFailure preserves the completed, trusted inspection facts and
// decision for reporting. It carries no cache/promotion authorization.
type ProjectPolicyFailure struct {
	inspected domain.InspectedProjectSet
	decision  domain.PolicyDecision
}

func (e *ProjectPolicyFailure) Error() string {
	return "project Policy did not approve the complete snapshot"
}
func (e *ProjectPolicyFailure) Inspected() domain.InspectedProjectSet { return e.inspected }
func (e *ProjectPolicyFailure) Decision() domain.PolicyDecision       { return e.decision }

func NewProjectInspectService(artifact ports.Artifact, verifier ports.Verification, inspector ports.Inspection, evidence ports.Evidence, entryPolicy Policy, setPolicy ProjectSetPolicy, newOperationID func() (domain.OperationID, error), newRunID func() (domain.RunID, error)) (*ProjectInspectService, error) {
	if artifact == nil || verifier == nil || inspector == nil || evidence == nil || entryPolicy == nil || setPolicy == nil || newOperationID == nil || newRunID == nil {
		return nil, errors.New("project inspection requires all entry ports, policies and ID generators")
	}
	// Only the already-resolved per-entry operation is exposed by this service.
	// No resolver, derivation or primary-graph workflow is invoked here.
	entry := &InstallInspectService{artifact: artifact, verification: verifier, inspection: inspector, evidence: evidence, entryPolicy: entryPolicy, newOperationID: newOperationID, newRunID: newRunID}
	return &ProjectInspectService{entry: entry, policy: setPolicy}, nil
}

// WithControlInspection declares a required check on the selected control.
// Each selected project supplies the exact frozen control to this inspector.
func (s *ProjectInspectService) WithControlInspection(name string, expected domain.CheckRequirement, inspect func(context.Context, domain.RunID, domain.ResolvedArtifactIdentity, domain.ProjectControlFile) (domain.InspectionReport, error)) (*ProjectInspectService, error) {
	if s == nil || s.entry == nil || s.inspectControl != nil || name == "" || inspect == nil ||
		expected.Kind() != domain.CheckInspection || !expected.Required() || expected.ProfileDigest().String() == "" {
		return nil, errors.New("project configuration requires a declared control inspection")
	}
	configured := *s
	configured.controlName, configured.controlCheck, configured.inspectControl = name, expected, inspect
	return &configured, nil
}

func (s *ProjectInspectService) InspectProject(ctx context.Context, snapshot domain.ProjectDependencySnapshot) (domain.ProjectVerifiedSet, error) {
	return s.inspectProject(ctx, snapshot, nil)
}

func (s *ProjectInspectService) InspectSelectedProject(ctx context.Context, update domain.ProjectDependencyUpdate) (domain.ProjectVerifiedSet, error) {
	if !update.Valid() {
		return domain.ProjectVerifiedSet{}, errors.New("project inspection needs a valid frozen selection")
	}
	return s.inspectProject(ctx, update.Snapshot(), &update)
}

func (s *ProjectInspectService) inspectProject(ctx context.Context, snapshot domain.ProjectDependencySnapshot, selection *domain.ProjectDependencyUpdate) (domain.ProjectVerifiedSet, error) {
	if ctx == nil || s == nil || s.entry == nil || s.policy == nil || !snapshot.Valid() {
		return domain.ProjectVerifiedSet{}, errors.New("valid project snapshot inspection is required")
	}
	if err := ctx.Err(); err != nil {
		return domain.ProjectVerifiedSet{}, err
	}
	if s.inspectControl != nil && selection == nil {
		return domain.ProjectVerifiedSet{}, errors.New("configured project control inspection needs a frozen selection")
	}
	operation, err := s.entry.newOperationID()
	if err != nil {
		return domain.ProjectVerifiedSet{}, fmt.Errorf("generate project inspection operation: %w", err)
	}
	ctx = ports.WithStorageOperation(ctx, operation)
	nodes := make([]domain.LockedDependency, 0, len(snapshot.Dependencies()))
	for _, artifact := range snapshot.Dependencies() {
		node, err := domain.ProjectDependencyNodeID(artifact.Identity())
		if err != nil {
			return domain.ProjectVerifiedSet{}, err
		}
		dependency, err := domain.NewLockedDependency(node, domain.DependencyTransitive, artifact)
		if err != nil {
			return domain.ProjectVerifiedSet{}, err
		}
		nodes = append(nodes, dependency)
	}
	inspections := make([]domain.DependencyInspection, 0, len(nodes))
	if inspector, ok := s.entry.inspection.(projectAwareInspection); ok && len(nodes) != 0 {
		inspections, _, _, err = s.entry.inspectDependencyBatch(ctx, operation, nodes, func(artifacts map[domain.DependencyNodeID]domain.AcquiredArtifact) (map[domain.DependencyNodeID]domain.InspectionReport, error) {
			if selection != nil {
				if current, ok := s.entry.inspection.(projectSelectionAwareInspection); ok {
					return current.InspectProjectSelection(ctx, *selection, artifacts)
				}
			}
			return inspector.InspectProject(ctx, snapshot, artifacts)
		})
		if err != nil {
			return domain.ProjectVerifiedSet{}, fmt.Errorf("inspect complete project dependency context: %w", err)
		}
	} else {
		for _, dependency := range nodes {
			inspection, _, err := s.entry.inspectDependency(ctx, operation, dependency)
			if err != nil {
				return domain.ProjectVerifiedSet{}, fmt.Errorf("inspect exact project dependency: %w", err)
			}
			inspections = append(inspections, inspection)
		}
	}
	set, err := domain.NewInspectedProjectSet(snapshot, inspections)
	if err != nil {
		return domain.ProjectVerifiedSet{}, err
	}
	if s.inspectControl != nil {
		set, err = s.inspectSelectedControl(ctx, set, *selection)
		if err != nil {
			return domain.ProjectVerifiedSet{}, fmt.Errorf("inspect selected project control: %w", err)
		}
	}
	decision, err := s.policy.EvaluateProjectSet(set)
	if err != nil {
		return domain.ProjectVerifiedSet{}, fmt.Errorf("evaluate project set Policy: %w", err)
	}
	if decision.Decision() != domain.DecisionAllow {
		return domain.ProjectVerifiedSet{}, &ProjectPolicyFailure{inspected: set, decision: decision}
	}
	return domain.NewProjectVerifiedSet(set, decision)
}

func (s *ProjectInspectService) inspectSelectedControl(ctx context.Context, set domain.InspectedProjectSet, selection domain.ProjectDependencyUpdate) (domain.InspectedProjectSet, error) {
	var frozen domain.ProjectControlFile
	for _, control := range selection.SelectedControls() {
		if control.Name() == s.controlName {
			frozen = control
			break
		}
	}
	if !frozen.Present() {
		return domain.InspectedProjectSet{}, errors.New("required selected project control is missing")
	}
	identity, err := set.Snapshot().ControlSubject(frozen.Name())
	if err != nil {
		return domain.InspectedProjectSet{}, err
	}
	run, err := s.entry.newRunID()
	if err != nil {
		return domain.InspectedProjectSet{}, err
	}
	report, err := s.inspectControl(ctx, run, identity, frozen)
	if err != nil {
		return domain.InspectedProjectSet{}, err
	}
	references, err := s.entry.evidence.Record(ctx, run, report.Evidence(), report.Executions()...)
	if err != nil {
		return domain.InspectedProjectSet{}, err
	}
	return set.WithControlInspection(frozen.Name(), run, s.controlCheck, report, references)
}
