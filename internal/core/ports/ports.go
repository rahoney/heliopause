// Package ports defines outbound contracts consumed by Heliopause application workflows.
package ports

import (
	"context"

	"github.com/rahoney/heliopause/internal/core/domain"
)

// ScannerImageError is returned before creating any scanner session.
// It says nothing about the result or lifetime of an attempted execution.
type ScannerImageError struct{ Cause error }

func (e *ScannerImageError) Error() string { return e.Cause.Error() }
func (e *ScannerImageError) Unwrap() error { return e.Cause }

// Artifact resolves an Artifact Reference and acquires its exact content subject.
type Artifact interface {
	Resolve(context.Context, domain.ArtifactReference) (domain.ResolvedArtifact, error)
	Acquire(context.Context, domain.RunID, domain.ResolvedArtifact) (domain.AcquiredArtifact, error)
}

// Verification verifies identity and integrity properties of acquired content.
type Verification interface {
	Verify(context.Context, domain.AcquiredArtifact) (domain.VerificationReport, error)
}

// Inspection inspects acquired content and normalizes Evidence and Findings.
type Inspection interface {
	Inspect(context.Context, domain.AcquiredArtifact) (domain.InspectionReport, error)
}

// CheckPlanner declares independently configured check identities before the
// corresponding provider executes. Actual reports never define this list.
type CheckPlanner interface {
	ExpectedChecks(context.Context, domain.AcquiredArtifact, domain.CheckKind) ([]domain.CheckRequirement, error)
}

// NPMEnvironmentTraceEventLimit bounds the single normalized authorization for
// two fresh writers and their readonly keepers. Physical stream limits remain
// independent; opening another stream never replenishes this aggregate.
const NPMEnvironmentTraceEventLimit = 40_000

// Sandbox executes exact controlled content in one ephemeral Session and returns raw observations.
type Sandbox interface {
	Execute(context.Context, domain.SandboxRequest) (domain.SandboxResult, error)
}

// Evidence records a bounded batch and returns trusted references.
type Evidence interface {
	Record(context.Context, domain.RunID, []domain.Evidence, ...domain.CheckExecution) ([]domain.EvidenceReference, error)
}

// DependencyResolver resolves one requested Artifact into a bounded exact graph.
// Implementations own package-manager lockfile/runtime details and must return
// only parser-normalized Domain values.
type DependencyResolver interface {
	ResolveDependencies(context.Context, domain.ArtifactReference, domain.InstallContext) (domain.DependencyResolution, error)
}

// ProjectDependencyResolver resolves a complete project state without an
// arbitrary primary artifact.
type ProjectDependencyResolver interface {
	ResolveProjectDependencies(context.Context, domain.InstallContext) (domain.ProjectDependencySnapshot, error)
}

// ProjectDependencyUpdateResolver selects once using frozen controls captured
// under the caller's project guard. The result is not promotion authorization.
type ProjectDependencyUpdateResolver interface {
	ResolveProjectDependencyUpdate(context.Context, domain.ArtifactReference, domain.InstallContext, []domain.ProjectControlFile) (domain.ProjectDependencyUpdate, error)
}

// ProjectLockUpdateResolver selects a complete lock graph without a requested
// primary. Selector grammar and native tool semantics belong to the adapter.
type ProjectLockUpdateResolver interface {
	ResolveProjectLockUpdate(context.Context, domain.InstallContext, []domain.ProjectControlFile, string) (domain.ProjectDependencyUpdate, error)
}

// ProjectDependencyUpgradeResolver freezes native named selection under the
// original guard, including its actual requested primary and complete project.
type ProjectDependencyUpgradeResolver interface {
	ResolveProjectDependencyUpgrade(context.Context, domain.InstallContext, []domain.ProjectControlFile, string) (domain.ProjectDependencyUpdate, error)
}

// ProjectMutationGuard holds the original target through selection, approval
// and commit. Commit accepts only the frozen update and its approved cache.
type ProjectMutationGuard interface {
	Controls() []domain.ProjectControlFile
	VerifyUnchanged(context.Context) error
	Commit(context.Context, domain.ProjectDependencyUpdate, domain.StagedProjectSet) error
	CommitSnapshot(context.Context, domain.ProjectDependencySnapshot, domain.StagedProjectSet) error
	Close() error
}

type ProjectMutation interface {
	Begin(context.Context, domain.InstallContext) (ProjectMutationGuard, error)
}

type ProjectCacheStaging interface {
	StageProject(context.Context, domain.ProjectVerifiedSet) (domain.StagedProjectSet, error)
}

// ProjectDependencyPromoter applies an already-resolved exact dependency to a
// project through an ecosystem-specific transactional boundary.
type ProjectDependencyPromoter interface {
	PromoteProjectDependency(context.Context, domain.ArtifactReference, domain.InstallContext) error
}

// Derivation produces controller-owned derived Artifacts from an already
// inspected set. The Application re-runs verification, inspection, Evidence
// recording and entry Policy on each returned Artifact.
type Derivation interface {
	Derive(context.Context, []domain.DependencyInspection) ([]domain.DerivedDependency, error)
}

// Staging persists one immutable Manifest/SBOM-bound Verified Set after
// rechecking every intake artifact at the Quarantine-to-Staging boundary.
type Staging interface {
	Stage(context.Context, domain.VerifiedBundle) (domain.StagedSet, error)
}

// Manifest creates deterministic records from one complete ALLOW set.
type Manifest interface {
	Build(context.Context, domain.OperationID, domain.InstallContext, domain.DependencyResolution, domain.VerifiedSet) (domain.VerifiedBundle, error)
}

// Promotion installs only an already-staged exact bundle into a new target.
type Promotion interface {
	Promote(context.Context, domain.StagedSet, domain.VerifiedBundle, domain.InstallContext) (domain.PromotedInstall, error)
}

// ProjectBuildInspection normalizes build facts using the existing report types.
type ProjectBuildInspection interface {
	InspectBuild(context.Context, domain.ProjectBuildInputs) (domain.ProjectBuildReport, error)
}

// ProjectBuildGuard retains the original source/cache approval and target.
// Frozen input handles contain no infrastructure paths or runtime commands.
type ProjectBuildGuard interface {
	FreezeBuildInputs(context.Context, domain.RunID, string) (domain.ProjectBuildInputs, error)
	VerifyBuildSource(context.Context) error
	PublishBuild(context.Context, domain.ApprovedProjectBuild) (domain.PublishedProjectBuild, error)
	Close() error
}

type ProjectBuildMutation interface {
	BeginBuild(context.Context, domain.InstallContext) (ProjectBuildGuard, error)
}
