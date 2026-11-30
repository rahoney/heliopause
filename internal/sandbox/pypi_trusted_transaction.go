package sandbox

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os/exec"
	"sort"
	"strings"
	"sync"
	"time"

	artifactpypi "github.com/rahoney/heliopause/internal/artifact/pypi"
	"github.com/rahoney/heliopause/internal/core/domain"
	"github.com/rahoney/heliopause/internal/runtimeidentity"
)

func pythonLiteral(value string) string {
	encoded, _ := json.Marshal(value)
	return string(encoded)
}

func pythonClosureFailure(sessionID domain.SandboxSessionID, phase string, cause error) (domain.SandboxResult, error) {
	result, err := pythonIncomplete(sessionID, "M5_PYPI_DYNAMIC_CLOSURE_INVALID")
	return result, errors.Join(err, fmt.Errorf("python closure %s: %w", phase, cause))
}

// A hook experiment executes only its selected statement. The separate
// startup scenario executes every statement in canonical installed order.
// Both run with -I -S, so ambient site startup cannot run implicitly.
func pythonPTHProgram(lines []artifactpypi.SiteHookLine, selected *artifactpypi.PlannedObservationUnit) string {
	var program strings.Builder
	program.WriteString("import os, sys\nroot = '/haa-site'\nsys.path.insert(0, root)\n")
	program.WriteString("def add_path(value):\n    candidate = os.path.realpath(os.path.join(root, value))\n    if os.path.commonpath((root, candidate)) != root or not os.path.isdir(candidate):\n        raise RuntimeError('active site path is invalid')\n    if candidate not in sys.path:\n        sys.path.append(candidate)\n")
	for _, line := range lines {
		if selected != nil && (line.File > selected.HookFile || line.File == selected.HookFile && line.Line > selected.HookLine) {
			break
		}
		if line.Path != "" {
			program.WriteString("add_path(" + pythonLiteral(line.Path) + ")\n")
		} else if selected == nil || line.File == selected.HookFile && line.Line == selected.HookLine {
			program.WriteString("exec(" + pythonLiteral(line.Statement) + ")\n")
		}
	}
	return program.String()
}

func freezePythonObservationUnits(plan artifactpypi.ObservationPlan, closureID string) ([]observationUnit, error) {
	if closureID == "" {
		return nil, errors.New("python observation closure identity is absent")
	}
	units := make([]observationUnit, 0, len(plan.Units))
	for index, declared := range plan.Units {
		unit := observationUnit{kind: observationUnitKind(declared.Kind), candidate: declared.Candidate, coverage: declared.Coverage}
		switch declared.Kind {
		case artifactpypi.DirectImportUnit:
			unit.program = pythonDirectObservation
		case artifactpypi.ActivePTHHookUnit:
			unit.candidate = fmt.Sprintf("%s:%d", declared.HookFile, declared.HookLine)
			unit.program = pythonPTHProgram(plan.SiteHookLines, &declared)
		case artifactpypi.InstalledStartupUnit:
			unit.candidate = "installed-site-startup"
			unit.program = pythonPTHProgram(plan.SiteHookLines, nil)
		default:
			return nil, errors.New("python observation unit kind is unsupported")
		}
		unit.id = observationUnitIdentity(closureID, index, unit)
		units = append(units, unit)
	}
	return units, nil
}

func observationUnitIdentity(closureID string, index int, unit observationUnit) string {
	identity := sha256.Sum256([]byte(fmt.Sprintf("%s\x00%d\x00%s\x00%s\x00%s", closureID, index, unit.kind, unit.candidate, unit.program)))
	if unit.coverage != artifactpypi.RequiredObservation {
		identity = sha256.Sum256(append(identity[:], []byte(unit.coverage)...))
	}
	return string(unit.kind) + ":" + hex.EncodeToString(identity[:])
}

// A declarative .pth addition may refer to a directory installed by another
// authenticated wheel. Validate it against the final closure, rather than the
// wheel that owns the hook. Runtime realpath checks still reject path escape.
func validatePTHPathsInClosure(plan artifactpypi.ObservationPlan, manifest closureManifest) error {
	for _, line := range plan.SiteHookLines {
		if line.Path == "" {
			continue
		}
		prefix := line.Path + "/"
		found := false
		for destination, file := range manifest.files {
			if file.scheme == artifactpypi.SchemeSite && strings.HasPrefix(destination, prefix) {
				found = true
				break
			}
		}
		if !found {
			return errors.New("active site path is absent from authenticated closure")
		}
	}
	return nil
}

// pythonDirectObservation contains no completion token. A zero exit is only
// the externally observed terminal outcome of this one controller-owned unit.
// Isolated mode suppresses ambient user/site configuration; -S suppresses
// automatic site startup, which is separately observed when applicable.
const pythonDirectObservation = `import importlib, importlib.machinery, os, sys
root = '/haa-site'
name = sys.argv[1]
parts = name.split('.')
if not parts or any(not part.isidentifier() for part in parts):
    raise RuntimeError('invalid target import identity')
if parts[0] in sys.modules:
    raise RuntimeError('target already present in interpreter startup')
search = [root]
for depth in range(len(parts)):
    # Resolve each component against its authenticated parent search path.
    # A fully qualified namespace lookup requires an imported parent in
    # sys.modules; executing that parent here would precede target admission.
    spec = importlib.machinery.PathFinder.find_spec(parts[depth], search)
    if spec is None:
        raise RuntimeError('target not found in authenticated site')
    if spec.origin not in (None, 'namespace') and os.path.commonpath((root, os.path.realpath(spec.origin))) != root:
        raise RuntimeError('target origin outside authenticated site')
    locations = spec.submodule_search_locations
    if locations is not None and (not locations or any(os.path.commonpath((root, os.path.realpath(p))) != root for p in locations)):
        raise RuntimeError('target namespace outside authenticated site')
    if depth + 1 < len(parts):
        if locations is None:
            raise RuntimeError('target parent is not a package')
        search = locations
sys.path.insert(0, root)
importlib.import_module(name)
`

type observationPhaseObserver interface {
	AwaitMountAnchors(context.Context, string) error
	observationUsage(*observationTraceLedger) (uint64, uint64, error)
}

type pythonClosureObserver interface {
	observationPhaseObserver
	StartPythonClosureProfileWithBudget(context.Context, string, string, pythonClosurePhase, *observationTraceLedger, ...*responderSupply) (TraceReader, error)
}

type pipxRuntimeObserver interface {
	observationPhaseObserver
	StartPipxRuntimeProfileWithBudget(context.Context, string, pythonClosurePhase, *observationTraceLedger) (TraceReader, error)
}

type pythonObservationSpec struct {
	artifact      domain.AcquiredArtifact
	policy        artifactpypi.ResourcePolicy
	profile       string
	resourceClass string
	units         []observationUnit
	manifest      closureManifest
	closure       []domain.AcquiredArtifact
	pipx          *pipxObservationInput
}

type pythonPhaseTrace struct {
	observations []domain.SandboxObservation
	limitation   string
	diagnostic   TraceDiagnostic
}

type pythonPhaseRuntime struct {
	id          string
	responder   *inspectionResponder
	phase       pythonObservationPhase
	trace       TraceReader
	registered  bool
	collected   bool
	traceOnce   sync.Once
	traceResult pythonPhaseTrace
}

// Both existing Python transactions and environment experiments use the same
// once-only drain and independently authenticated resource termination.
func (runtime *pythonPhaseRuntime) stopAndCollect(resources ObservationResourceClient, transaction string) (ObservationResourceLease, pythonPhaseTrace, error) {
	cleanupCtx, cancel := context.WithTimeout(context.Background(), 7*time.Second)
	defer cancel()
	var stopErr error
	if runtime.responder != nil {
		stopErr = runtime.responder.stop(cleanupCtx)
	}
	traceDone := make(chan pythonPhaseTrace, 1)
	go func() { traceDone <- runtime.collect() }()
	lease, err := resources.Terminate(cleanupCtx, transaction, runtime.id)
	trace := <-traceDone
	if runtime.responder != nil {
		stopErr = errors.Join(stopErr, runtime.responder.waitAfterTermination(cleanupCtx, err == nil))
	}
	return lease, trace, errors.Join(stopErr, err)
}

func (runtime *pythonPhaseRuntime) collect() pythonPhaseTrace {
	runtime.traceOnce.Do(func() {
		traceCtx, cancel := context.WithTimeout(context.Background(), 7*time.Second)
		defer cancel()
		observations, limitation, diagnostic := collectTraceDiagnostic(traceCtx, runtime.trace)
		runtime.traceResult = pythonPhaseTrace{observations, limitation, diagnostic}
	})
	return runtime.traceResult
}

type pythonTransactionExecutor struct {
	backend            *PythonDynamicBackend
	observer           observationPhaseObserver
	resources          ObservationResourceClient
	volume             closureVolume
	pipxVolume         *pipxDataVolume
	execution          bool // selected user-run only; default M5/Pipx remains false
	manifest           closureManifest
	installed          closureInstallation
	transaction        string
	profile            string
	policy             artifactpypi.ResourcePolicy
	ledger             *observationTransaction
	traceLedger        *observationTraceLedger
	lease              ObservationResourceLease
	mu                 sync.Mutex
	runtimes           map[string]*pythonPhaseRuntime
	anchor             string
	created            bool
	volumeMade         bool
	allObserved        []domain.SandboxObservation
	watch              *observationCPUWatch
	finalCPU           uint64
	responder          *responderSupply
	artifact           domain.AcquiredArtifact
	started            time.Time
	activeUnit         string
	activeInputDigest  string
	commandReason      string
	phaseSetupFailure  string
	requestCtx         context.Context
	environments       []pythonEnvironmentWorkspace
	activeEnvironment  *pythonEnvironmentWorkspace
	activeUnitOriginal string
	environmentStates  []domain.SandboxEnvironmentState
}

func observationPolicyForPython(policy artifactpypi.ResourcePolicy, profile string, unitCount int, now time.Time) (observationResourcePolicy, error) {
	if policy.RuntimeCPUSecs() <= 0 || unitCount < 0 || unitCount > policy.MaxObservationImportsPerArtifact() ||
		policy.Duration() <= 0 || uint64(policy.RuntimeCPUSecs()) > math.MaxUint64/1_000_000 {
		return observationResourcePolicy{}, errors.New("python transaction policy is invalid")
	}
	budget := traceBudgetForProfile(profile)
	return observationResourcePolicy{
		cpuCeilingUsec: uint64(policy.RuntimeCPUSecs()) * 1_000_000,
		pollInterval:   time.Second, stopBound: 7 * time.Second,
		// The artifact runtime is pinned to one CPU. The trusted keeper can
		// briefly run on another CPU, so the stopping reserve covers both.
		uncertaintyUsec: 1_000_000, parallelism: 2,
		maxEvents: uint64(budget.events), maxBytes: budget.bytes,
		maxUnits:     policy.MaxObservationImportsPerArtifact(),
		maxLaunches:  2*policy.MaxObservationImportsPerArtifact() + 4,
		wallDeadline: now.Add(policy.Duration()),
	}, nil
}

func (b *PythonDynamicBackend) executeTrustedTransaction(ctx context.Context, sessionID domain.SandboxSessionID,
	artifact domain.AcquiredArtifact, plan artifactpypi.ObservationPlan, closure []domain.AcquiredArtifact, commands *[]PythonCommandObservation, prerequisites ...domain.AcquiredArtifact) (result domain.SandboxResult, resultErr error) {
	if b == nil || b.resources == nil {
		return pythonIncomplete(sessionID, "M5_PYPI_DYNAMIC_TRUSTED_TRANSACTION_UNAVAILABLE")
	}
	_, ok := b.observer.(pythonClosureObserver)
	if !ok {
		return pythonIncomplete(sessionID, "M5_PYPI_DYNAMIC_OBSERVER_FAILED")
	}
	if !plan.Admissible() {
		return pythonIncomplete(sessionID, "M5_PYPI_DYNAMIC_SURFACE_UNSUPPORTED")
	}
	capability, err := b.probe(ctx)
	if err != nil || !capability.Available || capability.Runtime != PinnedPythonRuntime() {
		return pythonIncomplete(sessionID, "M5_PYPI_DYNAMIC_RUNTIME_UNAVAILABLE")
	}
	profile, err := pythonDynamicObserverProfile(artifactpypi.RootSourceProfileNameFromContext(ctx))
	if err != nil {
		return pythonIncomplete(sessionID, "M5_PYPI_DYNAMIC_SETUP_FAILED")
	}
	policy := artifactpypi.ResourcePolicyFromContext(ctx)
	if len(prerequisites) > 1 {
		return pythonIncomplete(sessionID, "M5_PYPI_INSPECTION_PREREQUISITE_UNSUPPORTED")
	}
	for _, prerequisite := range prerequisites {
		declared, declaredOK := prerequisite.DeclaredIntegrity()
		if prerequisite.Identity().Source() != artifactpypi.PublicPyPIProfile().Source() || prerequisite.Identity().Variant() != "wheel" || !declaredOK || declared != "sha256:"+prerequisite.Digest().String() {
			return pythonIncomplete(sessionID, "M5_PYPI_INSPECTION_PREREQUISITE_UNAPPROVED")
		}
		for _, original := range closure {
			if prerequisite.Identity().Name() == original.Identity().Name() {
				return pythonIncomplete(sessionID, "M5_PYPI_INSPECTION_PREREQUISITE_CONFLICT")
			}
		}
	}
	closure = append(append([]domain.AcquiredArtifact(nil), closure...), prerequisites...)
	manifest, err := b.introducer.buildClosureManifest(ctx, closure, policy)
	if err != nil {
		return pythonClosureFailure(sessionID, "build authenticated manifest", err)
	}
	owner := artifact.Identity().Source().String() + ":" + artifact.Identity().Name() + ":" + artifact.Identity().Version() + ":" + artifact.Digest().String()
	fromBytes, ok := manifest.inspections[owner]
	if !ok {
		return pythonIncomplete(sessionID, "M5_PYPI_DYNAMIC_CLOSURE_INVALID")
	}
	exactPlan, err := artifactpypi.BuildObservationPlan(fromBytes, policy)
	expectedPlan, encodeExpectedErr := json.Marshal(exactPlan)
	providedPlan, encodeProvidedErr := json.Marshal(plan)
	if err != nil || encodeExpectedErr != nil || encodeProvidedErr != nil || !bytes.Equal(expectedPlan, providedPlan) {
		return pythonIncomplete(sessionID, "M5_PYPI_DYNAMIC_PLAN_MISMATCH")
	}
	if err := validatePTHPathsInClosure(plan, manifest); err != nil {
		return pythonClosureFailure(sessionID, "validate startup paths", err)
	}
	units, err := freezePythonObservationUnits(plan, manifest.identity)
	if err != nil {
		return pythonIncomplete(sessionID, "M5_PYPI_DYNAMIC_RESOURCE_POLICY_INVALID")
	}
	for index := range units {
		units[index].ownerDigest = artifact.Digest().String()
	}
	// Prerequisite code is independently observed first. Its units retain a
	// separate owner identity but share preparation, the frozen RO volume,
	// observer credit, cgroup accounting and the target's unchanged ceiling.
	for _, prerequisite := range prerequisites {
		id := prerequisite.Identity()
		key := id.Source().String() + ":" + id.Name() + ":" + id.Version() + ":" + prerequisite.Digest().String()
		inspection, present := manifest.inspections[key]
		if !present {
			return pythonIncomplete(sessionID, "M5_PYPI_INSPECTION_PREREQUISITE_UNSUPPORTED")
		}
		originals := make([]artifactpypi.WheelInspection, 0, len(manifest.inspections)-1)
		for owner, original := range manifest.inspections {
			if owner != key {
				originals = append(originals, original)
			}
		}
		prerequisitePlan, planErr := artifactpypi.ValidateInspectionPrerequisite(inspection, originals, policy)
		if planErr != nil {
			return pythonIncomplete(sessionID, "M5_PYPI_INSPECTION_PREREQUISITE_UNQUALIFIED")
		}
		additional, freezeErr := freezePythonObservationUnits(prerequisitePlan, manifest.identity+":"+key)
		if freezeErr != nil {
			return pythonIncomplete(sessionID, "M5_PYPI_INSPECTION_PREREQUISITE_UNQUALIFIED")
		}
		for index := range additional {
			additional[index].ownerDigest = prerequisite.Digest().String()
		}
		units = append(additional, units...)
	}
	return b.executeObservationTransaction(ctx, sessionID, pythonObservationSpec{artifact: artifact, policy: policy, profile: profile, resourceClass: artifactpypi.RootSourceProfileNameFromContext(ctx), units: units, manifest: manifest, closure: closure}, commands)
}

func (b *PythonDynamicBackend) executeObservationTransaction(ctx context.Context, sessionID domain.SandboxSessionID, spec pythonObservationSpec, commands *[]PythonCommandObservation) (result domain.SandboxResult, resultErr error) {
	artifact, policy, profile, units, manifest, closure := spec.artifact, spec.policy, spec.profile, spec.units, spec.manifest, spec.closure
	observer, ok := b.observer.(observationPhaseObserver)
	if !ok {
		return pythonIncomplete(sessionID, "M5_PYPI_DYNAMIC_OBSERVER_FAILED")
	}
	now := time.Now()
	resourcePolicy, err := observationPolicyForPython(policy, profile, len(units), now)
	if err != nil {
		return pythonIncomplete(sessionID, "M5_PYPI_DYNAMIC_RESOURCE_POLICY_INVALID")
	}
	originalUnits := units
	withEnvironments := spec.pipx == nil
	if withEnvironments {
		if resourcePolicy.maxUnits > math.MaxInt/2 {
			return pythonIncomplete(sessionID, "M5_PYPI_DYNAMIC_RESOURCE_POLICY_INVALID")
		}
		// Count the two experiments for each admitted import separately without
		// changing the existing physical launch or CPU/wall/trace ceiling.
		resourcePolicy.maxUnits *= 2
		units = pythonEnvironmentUnits(originalUnits)
	}
	ledger, err := newObservationTransaction(resourcePolicy, units, now)
	if err != nil {
		return pythonIncomplete(sessionID, "M5_PYPI_DYNAMIC_RESOURCE_POLICY_INVALID")
	}
	traceLedger, err := newObservationTraceLedger(profile)
	if err != nil {
		return pythonIncomplete(sessionID, "M5_PYPI_DYNAMIC_OBSERVER_FAILED")
	}
	runCtx, cancel := context.WithDeadline(ctx, resourcePolicy.wallDeadline)
	defer cancel()
	transaction := &pythonTransactionExecutor{
		backend: b, observer: observer, resources: b.resources, manifest: manifest,
		transaction: sessionID.String(), profile: profile, policy: policy,
		artifact: artifact, started: now, requestCtx: runCtx,
		ledger: ledger, traceLedger: traceLedger, runtimes: make(map[string]*pythonPhaseRuntime),
	}
	defer transaction.writePhaseSetupFailure()
	// Cleanup is part of the security decision. A successful experiment is
	// downgraded if any runtime, observer stream, cgroup or volume remains.
	defer func() {
		if len(transaction.environments) > 0 && result.SessionID().String() != "" {
			code, _ := result.LimitationCode()
			retained, retainErr := domain.NewSandboxResult(sessionID, result.Status(), code, transaction.allObserved, transaction.environmentStates...)
			if retainErr == nil {
				result = retained
			} else {
				resultErr = errors.Join(resultErr, retainErr)
			}
		}
		cleanupErr := transaction.cleanup()
		if cleanupErr != nil {
			result, resultErr = pythonCleanupFailure(sessionID, result, resultErr, transaction.diagnostic("cleanup", cleanupErr))
			return
		}
		if resultErr != nil {
			return
		}
		if result.Status() == domain.SandboxCompleted {
			if transaction.ledger.finalize(transaction.finalCPU, time.Now()) != nil {
				result, resultErr = pythonIncomplete(sessionID, "M5_PYPI_DYNAMIC_TRUSTED_TRANSACTION_INCOMPLETE")
				return
			}
			completed, err := domain.NewSandboxObservation(domain.ObservationProcess, "python-observation-experiment-completed")
			if err != nil {
				result, resultErr = pythonIncomplete(sessionID, "M5_PYPI_DYNAMIC_TRUSTED_TRANSACTION_INCOMPLETE")
				return
			}
			transaction.allObserved = append(transaction.allObserved, completed)
			result, resultErr = domain.NewSandboxResult(sessionID, domain.SandboxCompleted, "", transaction.allObserved, transaction.environmentStates...)
			if resultErr == nil && commands != nil {
				*commands = ledger.commandObservations()
			}
		}
	}()
	lease, err := b.resources.Create(runCtx, transaction.transaction, spec.resourceClass)
	if err != nil || lease.CgroupParent == "" {
		return pythonIncomplete(sessionID, "M5_PYPI_DYNAMIC_ACCOUNTING_UNAVAILABLE")
	}
	transaction.created, transaction.lease = true, lease
	if withEnvironments {
		prepare := b.prepareResponder
		if prepare == nil {
			prepare = prepareResponderSupply
		}
		transaction.responder, err = prepare(runCtx, b.runner, runtimeidentity.NativeInstallRoot)
		if err != nil || transaction.responder == nil {
			return pythonClosureFailure(sessionID, "prepare fixed responder", errors.Join(errResponderSupply, err))
		}
	}
	watch, watchErr := startObservationCPUWatch(runCtx, b.resources, transaction.transaction, ledger, cancel, func(stopCtx context.Context) error {
		return transaction.abortAll(stopCtx)
	})
	if watchErr != nil {
		return pythonIncomplete(sessionID, "M5_PYPI_DYNAMIC_ACCOUNTING_UNAVAILABLE")
	}
	transaction.watch = watch
	if spec.pipx != nil {
		volume, err := createPipxDataVolume(runCtx, b.runner, transaction.transaction)
		if volume != nil {
			transaction.pipxVolume = volume
			transaction.volume = volume.volume
			transaction.volumeMade = true
		}
		if err != nil {
			return pythonClosureFailure(sessionID, "create pipx DATA volume", err)
		}
	} else {
		volume, err := createClosureVolume(runCtx, b.runner, transaction.transaction, manifest.identity, policy.RuntimeTmpfs())
		if err != nil {
			return pythonIncomplete(sessionID, "M5_PYPI_DYNAMIC_CLOSURE_UNAVAILABLE")
		}
		transaction.volume, transaction.volumeMade = volume, true
	}
	if withEnvironments {
		if err := transaction.createEnvironmentWorkspaces(runCtx); err != nil {
			return pythonClosureFailure(sessionID, "create environment workspaces", err)
		}
	}
	preparation, err := transaction.startPhase(runCtx, phasePreparation, 0)
	if err != nil {
		return pythonIncomplete(sessionID, "M5_PYPI_DYNAMIC_PREPARATION_FAILED")
	}

	if spec.pipx != nil {
		if err := transaction.pipxVolume.seed(runCtx, b.runner, spec.pipx.tool, preparation.id); err != nil {
			return pythonClosureFailure(sessionID, "seed acquired pipx DATA", err)
		}
	} else {
		if failure := transaction.prepareWheelClosure(runCtx, preparation.id, artifact, closure); failure != nil {
			return failure.inspectionResult(sessionID)
		}
	}
	if withEnvironments {
		if err := transaction.seedEnvironmentWorkspaces(runCtx, preparation.id, originalUnits); err != nil {
			return pythonClosureFailure(sessionID, "seed environment workspaces", err)
		}
	}
	if failure := transaction.sealPreparedClosure(runCtx, preparation.id); failure != nil {
		return failure.inspectionResult(sessionID)
	}
	if withEnvironments {
		if err := transaction.captureEnvironmentBaselines(runCtx, originalUnits); err != nil {
			return pythonClosureFailure(sessionID, "capture environment baselines", err)
		}
	}
	for index, unit := range units {
		if withEnvironments {
			transaction.activeEnvironment = nil
			for index := range transaction.environments {
				if transaction.environments[index].profile.kind == unit.environment {
					transaction.activeEnvironment = &transaction.environments[index]
					break
				}
			}
			if transaction.activeEnvironment == nil {
				return pythonIncomplete(sessionID, "M5_PYPI_DYNAMIC_TRUSTED_TRANSACTION_INCOMPLETE")
			}
		}
		transaction.activeUnitOriginal = unit.originalID
		transaction.activeUnit = unit.id
		transaction.activeInputDigest = unit.ownerDigest
		if err := transaction.verifyAnchorAndVolume(runCtx, nil); err != nil {
			return pythonIncomplete(sessionID, "M5_PYPI_DYNAMIC_CLOSURE_CHANGED")
		}
		probe, err := transaction.startPhase(runCtx, phaseObservation, index+2)
		if err != nil {
			return pythonIncomplete(sessionID, "M5_PYPI_DYNAMIC_SETUP_FAILED")
		}
		if err := transaction.verifyAnchorAndVolume(runCtx, map[string]bool{probe.id: true}); err != nil {
			return pythonIncomplete(sessionID, "M5_PYPI_DYNAMIC_CLOSURE_CHANGED")
		}
		if err := ledger.beginUnit(unit.id, probe.id, time.Now()); err != nil {
			return pythonIncomplete(sessionID, "M5_PYPI_DYNAMIC_RESOURCE_POLICY_INVALID")
		}
		beforeEvents, beforeBytes, err := observer.observationUsage(traceLedger)
		if err != nil {
			return pythonIncomplete(sessionID, "M5_PYPI_DYNAMIC_OBSERVER_FAILED")
		}
		arguments := boundaryExecArguments(probe.id, boundaryPythonHandoffMode, "python", "-I", "-S", "-B", "-c", unit.program)
		if unit.kind == observationDirectImport {
			arguments = append(arguments, unit.candidate)
		}
		commandErr := discardCommand(runCtx, b.runner, "docker", arguments...)
		var drainErr error
		if commandErr == nil && observedDrainRequired(b.runner, probe.id) {
			drainErr = awaitObservedProcessDrain(runCtx, probe.id)
		}
		transaction.commandReason = pythonCommandErrorReason(commandErr)
		outcome := observationZeroExit
		if commandErr != nil {
			outcome = observationSignaled
			var observed *observedDirectExecExit
			if errors.As(commandErr, &observed) && runCtx.Err() == nil {
				outcome = observationNonzeroExit
			}
		}
		if err := transaction.terminatePhase(probe.id); err != nil {
			failed, failureErr := pythonIncomplete(sessionID, "M5_PYPI_DYNAMIC_OBSERVATION_INCOMPLETE")
			if drainErr != nil {
				failureErr = errors.Join(failureErr, transaction.diagnostic("unit-descendants", drainErr))
			}
			return pythonCleanupFailure(sessionID, failed, failureErr, transaction.diagnostic("unit-termination", err))
		}
		if drainErr != nil {
			failed, failureErr := pythonIncomplete(sessionID, "M5_PYPI_DYNAMIC_OBSERVATION_INCOMPLETE")
			return failed, errors.Join(failureErr, transaction.diagnostic("unit-descendants", drainErr))
		}
		if err := transaction.verifyAnchorAndVolume(runCtx, nil); err != nil {
			return pythonIncomplete(sessionID, "M5_PYPI_DYNAMIC_CLOSURE_CHANGED")
		}
		if transaction.activeEnvironment != nil {
			environment := transaction.activeEnvironment
			if err := verifyObservationRuntimeAlive(runCtx, b.runner, environment.anchor); err != nil {
				return pythonClosureFailure(sessionID, "environment keeper", err)
			}
			if err := environment.volume.verifyAttachments(runCtx, b.runner, map[string]bool{environment.anchor: true}); err != nil {
				return pythonClosureFailure(sessionID, "environment attachments", err)
			}
		}
		afterEvents, afterBytes, err := observer.observationUsage(traceLedger)
		if err != nil || afterEvents < beforeEvents || afterBytes < beforeBytes {
			return pythonIncomplete(sessionID, "M5_PYPI_DYNAMIC_OBSERVER_FAILED")
		}
		sampled, outcomeErr := transaction.watch.finishUnit(runCtx, externalUnitEvidence{
			unitID: unit.id, containerID: probe.id, terminalOutcome: outcome,
			observerComplete: true, containerGone: true, cgroupDrained: true,
			closureUnchanged: true, events: afterEvents - beforeEvents, bytes: afterBytes - beforeBytes,
		})
		if outcomeErr != nil {
			if !sampled {
				return pythonIncomplete(sessionID, "M5_PYPI_DYNAMIC_ACCOUNTING_UNAVAILABLE")
			}
			failed, failureErr := pythonIncomplete(sessionID, "M5_PYPI_DYNAMIC_OBSERVATION_INCOMPLETE")
			return failed, errors.Join(failureErr, transaction.diagnostic("unit-outcome", outcomeErr))
		}
	}
	transaction.activeEnvironment = nil
	if withEnvironments {
		if err := transaction.finishEnvironmentWorkspaces(runCtx); err != nil {
			return pythonClosureFailure(sessionID, "capture final environment states", err)
		}
	}
	return domain.NewSandboxResult(sessionID, domain.SandboxCompleted, "", nil)
}

// Preserve the first incomplete result even when cleanup independently fails.
// Diagnostics are operational evidence, never completion or policy authority.
func pythonCleanupFailure(sessionID domain.SandboxSessionID, prior domain.SandboxResult, priorErr, cleanupErr error) (domain.SandboxResult, error) {
	code, incomplete := prior.LimitationCode()
	if !incomplete {
		code = "M5_PYPI_DYNAMIC_CLEANUP_FAILED"
	}
	result, err := pythonIncomplete(sessionID, code)
	return result, errors.Join(priorErr, err, fmt.Errorf("primary_code=%s python transaction cleanup: %w", code, cleanupErr))
}

// Only a short fixed-format error reason can enter public operational errors.
// Raw command output, argv, paths, environment and transport payloads cannot.
func pythonCommandErrorReason(err error) string {
	var readiness boundaryReadinessFailure
	if errors.As(err, &readiness) {
		err = readiness.cause
	}
	if err == nil {
		return "OK"
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "DEADLINE_EXCEEDED"
	}
	if errors.Is(err, context.Canceled) {
		return "CANCELED"
	}
	if errors.Is(err, errObserverAuthorityAmbiguous) {
		return "OBSERVER_AUTHORITY_AMBIGUOUS"
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return fmt.Sprintf("EXIT_STATUS_%d", exit.ExitCode())
	}
	var fault observerFault
	if errors.As(err, &fault) {
		switch fault.reason {
		case "LIFECYCLE_ERROR", "HELPER_UNAVAILABLE", "HELPER_CRASHED", "HELPER_FAIL_STOP", "ATTRIBUTION_FAILURE",
			"EVENT_LIMIT", "BYTE_LIMIT", "CHANNEL_OVERFLOW", "TOPOLOGY_INVALID", "TOPOLOGY_NOT_READY", "STREAM_FAULT":
			return fault.reason
		}
	}
	return "COMMAND_ERROR"
}

func pythonResourceErrorReason(err error) string {
	if err == nil {
		return "OK"
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "DEADLINE_EXCEEDED"
	}
	if errors.Is(err, context.Canceled) {
		return "CANCELED"
	}
	// Typed helper errors are fixed messages. Do not expose arbitrary transport
	// paths, process output or credentials from an underlying error.
	switch err.Error() {
	case "observation runtime drainage is unproven",
		"observation transaction cgroup membership changed",
		"observation CPU accounting after termination is unavailable",
		"observation runtime is not registered",
		"observation runtime identity changed during termination":
		return strings.ReplaceAll(strings.ToUpper(err.Error()), " ", "_")
	default:
		return "RESOURCE_ERROR"
	}
}

func (t *pythonTransactionExecutor) diagnostic(stage string, cause error) error {
	identity := t.artifact.Identity()
	budget := traceBudgetForProfile(t.profile)
	requestState := "ACTIVE"
	if t.requestCtx != nil && t.requestCtx.Err() != nil {
		requestState = pythonResourceErrorReason(t.requestCtx.Err())
	}
	return fmt.Errorf("python transaction stage=%s profile=%s artifact=%s@%s digest=%s transaction=%s unit=%s unit_artifact_digest=%s elapsed_ms=%d request=%s command=%s cpu_limit_s=%d memory_limit=%d tmpfs_limit=%d wall_limit_ms=%d trace_event_limit=%d trace_byte_limit=%d: %w",
		stage, t.profile, identity.Name(), identity.Version(), t.artifact.Digest().String(), t.transaction, t.activeUnit, t.activeInputDigest, time.Since(t.started).Milliseconds(), requestState, t.commandReason,
		t.policy.RuntimeCPUSecs(), t.policy.RuntimeMemory(), t.policy.RuntimeTmpfs(), t.policy.Duration().Milliseconds(), budget.events, budget.bytes, cause)
}

func (t *pythonTransactionExecutor) startPhase(ctx context.Context, phase pythonObservationPhase, ordinal int) (started *pythonPhaseRuntime, resultErr error) {
	if t == nil || ctx == nil {
		return nil, errors.New("python transaction volume is unavailable")
	}
	stage := "transition_begin"
	var cause error
	defer func() {
		if resultErr == nil {
			return
		}
		if cause == nil {
			cause = resultErr
		}
		t.retainPhaseSetupFailure(phase, ordinal, stage, cause)
	}()
	if t.watch != nil {
		if err := t.watch.beginTransition(ctx); err != nil {
			return nil, err
		}
		defer func() {
			if err := t.watch.endTransition(context.Background()); err != nil {
				if resultErr == nil {
					stage = "transition_end"
				} else if cause == nil {
					cause = resultErr
				}
				resultErr = errors.Join(resultErr, err)
			}
		}()
	}
	stage = "volume_verify"
	if cause = t.volume.verify(ctx, t.backend.runner); cause != nil {
		return nil, errors.New("python transaction volume is unavailable")
	}
	stage = "runtime_arguments"
	var args []string
	var err error
	if t.pipxVolume != nil {
		args, err = pipxObservationCreateArguments(t.transaction, ordinal, phase, t.volume, t.lease, t.policy)
	} else {
		args, err = pythonObservationCreateArguments(t.transaction, ordinal, phase, t.volume, t.lease, t.policy)
	}
	if err != nil {
		return nil, err
	}
	if t.execution && phase == phaseObservation {
		args, err = pythonExecutionWorkingDirectory(args)
		if err != nil {
			return nil, err
		}
	}
	args, err = t.environmentRuntimeArguments(args, phase)
	if err != nil {
		return nil, err
	}
	activeResponder := phase == phaseObservation && t.activeEnvironment != nil && t.activeEnvironment.profile.kind == developmentEnvironment
	var supplies []*responderSupply
	if activeResponder {
		args, err = t.responder.containerArguments(args, pythonImageReference)
		if err != nil {
			return nil, err
		}
		supplies = []*responderSupply{t.responder}
	}
	stage = "runtime_create"
	created, err := t.backend.runner.Output(ctx, "docker", args...)
	id := strings.TrimSpace(string(created))
	if err != nil || !exactObservationContainerID(id) {
		cause = err
		if err == nil {
			stage = "runtime_identity"
		}
		return nil, errors.New("python observation runtime creation failed")
	}
	runtime := &pythonPhaseRuntime{id: id, phase: phase}
	t.mu.Lock()
	t.runtimes[id] = runtime
	t.mu.Unlock()
	stage = "runtime_mounts"
	if err := t.verifyCreatedRuntimeMounts(ctx, id, phase, activeResponder); err != nil {
		return nil, err
	}
	observerPhase := pythonClosureObservation
	if phase == phasePreparation {
		observerPhase = pythonClosurePreparation
	} else if phase == phaseAnchor {
		observerPhase = pythonClosureAnchor
	}
	if len(t.environments) > 0 {
		if phase == phasePreparation {
			observerPhase = pythonClosureEnvironmentPreparation
		} else if t.activeEnvironment != nil {
			if phase == phaseAnchor {
				observerPhase = pythonClosureEnvironmentAnchor
			} else {
				observerPhase = pythonClosureEnvironmentObservation
			}
		}
	}
	stage = "observer_registration"
	var trace TraceReader
	if t.execution && phase == phaseObservation {
		observer, ok := t.backend.observer.(pythonExecutionObserver)
		if !ok || t.pipxVolume != nil {
			return nil, errPythonExecution
		}
		trace, err = observer.StartPythonExecutionProfileWithBudget(ctx, id, t.traceLedger)
	} else if t.pipxVolume != nil {
		observer, ok := t.backend.observer.(pipxRuntimeObserver)
		if !ok {
			return nil, errors.New("pipx transaction observer unavailable")
		}
		trace, err = observer.StartPipxRuntimeProfileWithBudget(ctx, id, observerPhase, t.traceLedger)
	} else {
		observer, ok := t.backend.observer.(pythonClosureObserver)
		if !ok {
			return nil, errors.New("python transaction observer unavailable")
		}
		trace, err = observer.StartPythonClosureProfileWithBudget(ctx, id, t.profile, observerPhase, t.traceLedger, supplies...)
	}
	if err != nil {
		return nil, err
	}
	runtime.trace = trace
	stage = "runtime_start"
	var startErr error
	if activeResponder {
		runtime.responder, startErr = startResponderInit(ctx, t.backend.runner, id)
	} else {
		startErr = discardCommand(ctx, t.backend.runner, "docker", "start", id)
	}
	if startErr != nil &&
		verifyObservationRuntimeAlive(ctx, t.backend.runner, id) != nil {
		cause = startErr
		return nil, errors.Join(errors.New("python observation runtime startup is incomplete"), startErr)
	}
	stage = "cgroup_register"
	lease, err := t.resources.Register(ctx, t.transaction, id, string(phase))
	if err != nil || lease.CgroupParent != t.lease.CgroupParent || lease.CPU != t.lease.CPU {
		cause = err
		if startErr != nil {
			stage, cause = "runtime_start", startErr
		} else if err == nil {
			stage = "cgroup_identity"
		}
		return nil, errors.New("python observation runtime cgroup admission failed")
	}
	runtime.registered = true
	stage, cause = pythonPhaseReadinessFailure(ctx, t.backend.runner, t.observer, id, activeResponder, startErr)
	if cause != nil {
		return nil, errors.New("python observation runtime startup is incomplete")
	}
	if t.activeEnvironment != nil {
		stage = "resolver_verify"
		if err := verifyEnvironmentResolver(ctx, t.backend.runner, id); err != nil {
			return nil, err
		}
	}
	return runtime, nil
}

func pythonPhaseReadinessFailure(ctx context.Context, runner CommandRunner, observer observationPhaseObserver, id string, responder bool, startErr error) (string, error) {
	if startErr != nil {
		return "runtime_start", startErr
	}
	if err := awaitBoundaryHelper(ctx, runner, id, responder); err != nil {
		return "boundary_ready", err
	}
	if err := observer.AwaitMountAnchors(ctx, id); err != nil {
		return "mount_anchors", err
	}
	if err := verifyObservationRuntimeAlive(ctx, runner, id); err != nil {
		return "runtime_liveness", err
	}
	return "", nil
}

func (t *pythonTransactionExecutor) retainPhaseSetupFailure(phase pythonObservationPhase, ordinal int, stage string, cause error) {
	if t.execution || t.phaseSetupFailure != "" {
		return
	}
	line := fmt.Sprintf("python_phase_setup_failure phase=%s ordinal=%d stage=%s reason=%s", phase, ordinal, stage, pythonCommandErrorReason(cause))
	var fault observerFault
	if errors.As(cause, &fault) {
		if fault.site != "" {
			line += " fault_site=" + fault.site
		}
		if fault.stream != "" {
			line += " fault_stream=" + fault.stream
		}
	}
	t.phaseSetupFailure = line
}

func (t *pythonTransactionExecutor) writePhaseSetupFailure() {
	observer, ok := t.observer.(*SharedObserver)
	if !ok || observer == nil || t.phaseSetupFailure == "" {
		return
	}
	observer.mu.Lock()
	defer observer.mu.Unlock()
	if observer.diagnostic != nil {
		_, _ = fmt.Fprintln(observer.diagnostic, t.phaseSetupFailure)
	}
}

func (t *pythonTransactionExecutor) terminatePhase(id string) (resultErr error) {
	if t == nil || !exactObservationContainerID(id) {
		return errors.New("python observation runtime cleanup identity is invalid")
	}
	if t.watch != nil {
		if err := t.watch.beginTermination(context.Background()); err != nil {
			// Missing accounting rejects qualification, but cannot suppress
			// independently authenticated termination and final keeper cleanup.
			resultErr = err
		} else {
			defer func() {
				if err := t.watch.endTermination(context.Background()); err != nil {
					resultErr = errors.Join(resultErr, err)
				}
			}()
		}
	}

	t.mu.Lock()
	runtime := t.runtimes[id]
	t.mu.Unlock()
	if runtime == nil || runtime.collected || runtime.trace == nil || !runtime.registered {
		return errors.New("python observation runtime cleanup evidence is unavailable")
	}
	lease, trace, err := runtime.stopAndCollect(t.resources, t.transaction)
	if err != nil || trace.limitation != "" || !trace.diagnostic.SessionComplete || lease.CgroupParent != t.lease.CgroupParent {
		return errors.Join(resultErr, t.diagnostic("phase-termination", fmt.Errorf("phase=%s container=%s helper=%s parent_match=%t cumulative_cpu_us=%d limitation=%s trace={%s}",
			runtime.phase, id, pythonResourceErrorReason(err), lease.CgroupParent == t.lease.CgroupParent, lease.UsageUsec, trace.limitation, trace.diagnostic.String())))
	}
	if t.execution && runtime.phase == phaseObservation && len(retainedSuspiciousTraceFacts(trace.diagnostic.KindCounts)) != 0 {
		resultErr = errors.Join(resultErr, errPythonExecution, fmt.Errorf("python program observation contains a forbidden runtime action: trace={%s}", trace.diagnostic.String()))
	}
	t.mu.Lock()
	runtime.collected = true
	delete(t.runtimes, id)
	t.allObserved = append(t.allObserved, trace.observations...)
	t.mu.Unlock()
	return resultErr
}

func (t *pythonTransactionExecutor) abortAll(ctx context.Context) error {
	if t == nil || ctx == nil {
		return errors.New("python observation abort is unavailable")
	}
	t.mu.Lock()
	ids := make([]string, 0, len(t.runtimes))
	for id := range t.runtimes {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool {
		left, right := t.runtimes[ids[i]].phase, t.runtimes[ids[j]].phase
		if left == right {
			return ids[i] < ids[j]
		}
		if left == phaseAnchor {
			return false
		}
		if right == phaseAnchor {
			return true
		}
		return left == phaseObservation
	})
	t.mu.Unlock()
	var joined error
	for _, id := range ids {
		// A missing resource helper cannot be allowed to delay the controller's
		// exact-ID Docker kill. Both trusted paths run under the same stop bound;
		// missing helper accounting still makes the transaction nonqualifying.
		type terminationResult struct{ err error }
		helperDone := make(chan terminationResult, 1)
		go func(container string) {
			_, err := t.resources.Terminate(ctx, t.transaction, container)
			helperDone <- terminationResult{err: err}
		}(id)
		removeErr := discardCommand(ctx, t.backend.runner, "docker", "rm", "--force", id)
		remaining, inspectErr := t.backend.runner.Output(ctx, "docker", "ps", "--all", "--no-trunc", "--filter", "id="+id, "--format", "{{.ID}}")
		helper := <-helperDone
		if helper.err != nil || (removeErr != nil && (inspectErr != nil || strings.TrimSpace(string(remaining)) != "")) ||
			inspectErr != nil || len(remaining) > 1024 || strings.TrimSpace(string(remaining)) != "" {
			joined = errors.Join(joined, errors.New("python observation abort could not prove exact runtime drainage"))
		}
	}
	return joined
}

func (t *pythonTransactionExecutor) verifyAnchorAndVolume(ctx context.Context, additional map[string]bool) error {
	if t != nil && t.pipxVolume != nil {
		reader := t.anchor
		if len(additional) > 1 {
			return errors.New("pipx observation has extra readers")
		}
		for id, readOnly := range additional {
			if !readOnly {
				return errors.New("pipx observation reader is writable")
			}
			reader = id
		}
		return t.pipxVolume.verifyReader(ctx, t.backend.runner, reader)
	}
	if t == nil || t.anchor == "" || verifyObservationRuntimeAlive(ctx, t.backend.runner, t.anchor) != nil {
		return errors.New("python observation anchor is unavailable")
	}
	attachments := map[string]bool{t.anchor: true}
	for id, readOnly := range additional {
		if id == t.anchor && !readOnly {
			return errors.New("python observation anchor must be read-only")
		}
		attachments[id] = readOnly
	}
	return t.volume.verifyAttachments(ctx, t.backend.runner, attachments)
}

func (t *pythonTransactionExecutor) cleanup() error {
	if t == nil {
		return errors.New("python observation cleanup unavailable")
	}
	// Use a fresh bounded context. The request deadline may have expired while
	// artifact code ran; that must not suppress trusted cleanup.
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var failed error
	if t.watch != nil {
		// Wait for any emergency abort to finish before ordinary teardown.
		// Otherwise both paths can race to remove the same exact container.
		if err := t.watch.stop(); err != nil {
			failed = errors.Join(failed, err)
		}
	}
	t.mu.Lock()
	ids := make([]string, 0, len(t.runtimes))
	for id := range t.runtimes {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool {
		left, right := t.runtimes[ids[i]].phase, t.runtimes[ids[j]].phase
		if left == right {
			return ids[i] < ids[j]
		}
		if left == phaseAnchor {
			return false
		}
		if right == phaseAnchor {
			return true
		}
		return left == phaseObservation
	})
	t.mu.Unlock()
	for _, id := range ids {
		if err := t.terminatePhase(id); err != nil {
			failed = errors.Join(failed, err)
			// Even an unregistered/uncertain runtime must be removed, but this
			// cannot turn its failed observer/cgroup evidence into completion.
			if removeErr := discardCommand(ctx, t.backend.runner, "docker", "rm", "--force", id); removeErr != nil {
				failed = errors.Join(failed, removeErr)
			}
			remaining, inspectErr := t.backend.runner.Output(ctx, "docker", "ps", "--all", "--no-trunc", "--filter", "id="+id, "--format", "{{.ID}}")
			if inspectErr != nil || len(remaining) > 1024 || strings.TrimSpace(string(remaining)) != "" {
				failed = errors.Join(failed, errors.New("python observation runtime absence is unproven"))
			}
		}
	}
	if t.created {
		lease, err := t.resources.Close(ctx, t.transaction)
		if err != nil {
			failed = errors.Join(failed, err)
		} else {
			t.finalCPU = lease.UsageUsec
		}
	}
	for index := range t.environments {
		volume := &t.environments[index].volume
		if err := volume.verify(ctx, t.backend.runner); err != nil {
			failed = errors.Join(failed, err)
			continue
		}
		if err := discardCommand(ctx, t.backend.runner, "docker", "volume", "rm", volume.name); err != nil {
			failed = errors.Join(failed, err)
		}
	}
	// After Close, the privileged helper has proven there are no artifact
	// runtimes in the transaction subtree and has returned its final counter.
	// Volume disposal may be slow for a large CUDA closure, but it cannot grant
	// artifact CPU time; qualification still waits for exact volume removal.
	if t.volumeMade && t.pipxVolume != nil {
		if err := t.pipxVolume.close(ctx, t.backend.runner); err != nil {
			failed = errors.Join(failed, err)
		}
	} else if t.volumeMade {
		if err := t.volume.verify(ctx, t.backend.runner); err != nil {
			failed = errors.Join(failed, err)
		}
		if err := discardCommand(ctx, t.backend.runner, "docker", "volume", "rm", t.volume.name); err != nil {
			failed = errors.Join(failed, err)
		}
	}
	if t.responder != nil {
		failed = errors.Join(failed, t.responder.close(ctx, t.backend.runner))
	}
	if failed == nil {
		t.ledger.mu.Lock()
		t.ledger.anchorAlive = false
		t.ledger.cleanupOK = true
		t.ledger.mu.Unlock()
	}
	return failed
}
