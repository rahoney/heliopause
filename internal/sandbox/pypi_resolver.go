package sandbox

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"

	artifactpypi "github.com/rahoney/heliopause/internal/artifact/pypi"
	"github.com/rahoney/heliopause/internal/core/domain"
)

const (
	pypiIndexEndpoint        = "pypi.org"
	pypiDistributionEndpoint = "files.pythonhosted.org"
	pypiResolverProjectDir   = "/tmp/haa-pypi-resolver"
	pypiResolverTimeout      = 2 * time.Minute
	maxPyTorchPendingEntries = 128
	maxPyTorchGraphEdges     = 128
	maxPyTorchReports        = 64
	maxPyTorchReportBytes    = 16 << 20
	maxPyTorchSingleReport   = 4 << 20
)

var pypiResolverEndpoints = []string{"pypi.org", "files.pythonhosted.org"}

// NamedEndpointResolver supplies trusted Host-resolved IPv4 addresses keyed
// by the only public endpoints an isolated PyPI resolver may contact.
type NamedEndpointResolver interface {
	Resolve(context.Context, []string) (map[string][]netip.Addr, error)
}

// PyPIResolver runs pip only in the locked Python gVisor runtime and returns
// a parser-normalized generic graph after Simple API cross-checking. Raw pip
// reports and index responses never leave this adapter boundary.
type PyPIResolver struct {
	runner    CommandRunner
	endpoints NamedEndpointResolver
	observer  TraceObserver
	probe     func(context.Context) (PythonCapability, error)
	close     func() error
	policy    ResolverPolicyService
	profile   artifactpypi.SourceProfile
}

// NewPyPIResolver constructs the narrow M5 resolver boundary. Every injected
// collaborator is required because missing network, runtime or observation
// controls must fail closed before a graph can be emitted.
func NewPyPIResolver(runner CommandRunner, endpoints NamedEndpointResolver, observer TraceObserver, probe func(context.Context) (PythonCapability, error), policy ResolverPolicyService) (*PyPIResolver, error) {
	return newPythonResolver(runner, endpoints, observer, probe, policy, artifactpypi.PublicPyPIProfile())
}

func newPythonResolver(runner CommandRunner, endpoints NamedEndpointResolver, observer TraceObserver, probe func(context.Context) (PythonCapability, error), policy ResolverPolicyService, profile artifactpypi.SourceProfile) (*PyPIResolver, error) {
	if runner == nil || endpoints == nil || observer == nil || probe == nil || policy == nil {
		return nil, errors.New("PyPI resolver requires runner, endpoint resolver, observer, runtime probe and network policy service")
	}
	return &PyPIResolver{runner: admissionAwareRunner(runner), endpoints: endpoints, observer: observer, probe: probe, policy: policy, profile: profile}, nil
}

// NewPyTorchResolver constructs a resolver for one immutable official
// PyTorch source profile. It shares the PyPI runtime but not source identity.
func NewPyTorchResolver(runner CommandRunner, endpoints NamedEndpointResolver, observer TraceObserver, probe func(context.Context) (PythonCapability, error), policy ResolverPolicyService, profile artifactpypi.SourceProfile) (*PyPIResolver, error) {
	if !artifactpypi.IsPyTorchSource(profile.Source()) {
		return nil, errors.New("PyTorch resolver requires an official source profile")
	}
	return newPythonResolver(runner, endpoints, observer, probe, policy, profile)
}

func resolverObserverProfile(profile artifactpypi.SourceProfile) string {
	switch profile.Name() {
	case "pytorch:cpu":
		return "pypi-wheel-pytorch-cpu"
	case "pytorch:cu126":
		return "pypi-wheel-pytorch-cu126"
	case "pytorch:cu130":
		return "pypi-wheel-pytorch-cu130"
	case "pytorch:cu132":
		return "pypi-wheel-pytorch-cu132"
	default:
		return "pypi-wheel"
	}
}

// NewLinuxPyPIResolverWithExecutorAndPolicy constructs the production
// resolver with the ordinary-to-privileged typed network policy port.
func NewLinuxPyPIResolverWithExecutorAndPolicy(executor TrustedExecutor, observer TraceObserver, policy ResolverPolicyService) (*PyPIResolver, error) {
	if policy == nil {
		return nil, errors.New("PyPI resolver requires network policy service")
	}
	resolver, err := newLinuxPyPIResolver(executor, observer, policy)
	if err != nil {
		return nil, err
	}
	resolver.policy = policy
	return resolver, nil
}

// NewLinuxPyTorchResolverWithExecutorAndPolicy binds one named PyTorch source
// profile to the same trusted Linux resolver infrastructure.
func NewLinuxPyTorchResolverWithExecutorAndPolicy(executor TrustedExecutor, observer TraceObserver, policy ResolverPolicyService, profile artifactpypi.SourceProfile) (*PyPIResolver, error) {
	if policy == nil || !artifactpypi.IsPyTorchSource(profile.Source()) {
		return nil, errors.New("PyTorch resolver requires network policy and official profile")
	}
	if observer == nil {
		return nil, errors.New("process-scoped observer is required")
	}
	capabilityProbe := func(ctx context.Context) (PythonCapability, error) {
		return probePyTorchResolver(ctx, runtime.GOOS, runtime.GOARCH, executor)
	}
	return newPythonResolver(executor, systemNamedEndpointResolver{}, observer, capabilityProbe, policy, profile)
}

func newLinuxPyPIResolver(executor TrustedExecutor, observer TraceObserver, policy ResolverPolicyService) (*PyPIResolver, error) {
	if observer == nil {
		return nil, errors.New("process-scoped observer is required")
	}
	capabilityProbe := func(ctx context.Context) (PythonCapability, error) {
		return probePython(ctx, runtime.GOOS, runtime.GOARCH, executor)
	}
	resolver, err := NewPyPIResolver(executor, systemNamedEndpointResolver{}, observer, capabilityProbe, policy)
	if err != nil {
		return nil, err
	}
	return resolver, nil
}

// Close releases the HAA-only observer listener created by the Linux factory.
// It is a no-op for test or externally owned observers.
func (r *PyPIResolver) Close() error {
	if r == nil || r.close == nil {
		return nil
	}
	return r.close()
}

// ResolveDependencies performs the complete default-deny resolver lifecycle.
// Any failure to create, verify, attribute, collect or clean up that lifecycle
// clears the result and returns an error.
func (r *PyPIResolver) ResolveDependencies(ctx context.Context, reference domain.ArtifactReference, _ domain.InstallContext) (domain.DependencyResolution, error) {
	return r.resolveDependencies(ctx, reference, nil)
}

func (r *PyPIResolver) resolveDependencies(ctx context.Context, reference domain.ArtifactReference, upgrade *artifactpypi.UpgradeInput) (domain.DependencyResolution, error) {
	return r.withPythonResolverSession(ctx, reference, func(ctx context.Context, containerID string, pythonRuntime PythonRuntime) (domain.DependencyResolution, error) {
		request, err := pypiRequirement(reference)
		if err != nil {
			return domain.DependencyResolution{}, errors.New("PyPI resolver reference is invalid")
		}
		resolveTimeout := pypiResolverTimeout
		if resourcePolicy := artifactpypi.ResourcePolicyFromContext(ctx); resourcePolicy.Duration() > defaultPyPIResolverDuration {
			resolveTimeout = resourcePolicy.Duration()
		}
		resolveCtx, cancel := context.WithTimeout(ctx, resolveTimeout)
		defer cancel()
		if artifactpypi.IsPyTorchSource(r.profile.Source()) {
			if upgrade != nil {
				return r.resolvePyTorchDependencyUpgrade(resolveCtx, containerID, pythonRuntime, reference, *upgrade)
			}
			candidates, reportBytes, resolveErr := r.resolvePyTorchGraph(resolveCtx, containerID, pythonRuntime, reference)
			if resolveErr != nil {
				return domain.DependencyResolution{}, resolveErr
			}
			graph, graphErr := artifactpypi.BuildLockedGraph(reference, candidates)
			if graphErr != nil {
				return domain.DependencyResolution{}, graphErr
			}
			sum := sha256.Sum256(reportBytes)
			digest, digestErr := domain.NewSHA256Digest(hex.EncodeToString(sum[:]))
			if digestErr != nil {
				return domain.DependencyResolution{}, digestErr
			}
			runtimeIdentity := "python:" + pythonRuntime.PythonVersion + ";pip:" + pythonRuntime.PipVersion + ";target:" + pythonRuntime.InterpreterTag + "/" + pythonRuntime.ABITag + "/" + pythonRuntime.PlatformTag + ";source:" + r.profile.Name()
			return domain.NewDependencyResolution(graph, runtimeIdentity, digest)
		}
		var report artifactpypi.InstallationReport
		var reportBytes []byte
		var selectedControls []domain.ProjectControlFile
		if upgrade != nil {
			selection, err := r.resolveUpgradeSelection(resolveCtx, containerID, pythonRuntime, *upgrade)
			if err != nil {
				return domain.DependencyResolution{}, err
			}
			report, reportBytes, selectedControls = selection.report, selection.body, selection.controls
		} else {
			pipArguments := pypiResolveArguments(r.profile, request)
			if _, err := r.runner.Output(resolveCtx, "docker", append(boundaryExecArguments(containerID, boundaryLaunchMode, "python", "-I", "-m", "pip"), pipArguments...)...); err != nil {
				return domain.DependencyResolution{}, errors.New("run locked pip resolution failed")
			}
			reportBytes, err = r.runner.Output(resolveCtx, "docker", boundaryExecArguments(containerID, boundaryLaunchMode, "python", "-I", "-c", boundedReadScript, pypiResolverProjectDir+"/report.json", "4194304")...)
			if err != nil {
				return domain.DependencyResolution{}, errors.New("read pip installation report failed")
			}
			report, err = artifactpypi.ParseInstallationReport(reference, reportBytes, pythonRuntime.PipVersion, pythonRuntime.PythonVersion)
			if err != nil {
				return domain.DependencyResolution{}, err
			}
		}
		// Source ownership remains that of each node. Metadata bounds belong to
		// the canonical root transaction, including an explicitly resolved input.
		// An ordinary PyPI context retains its conservative default bound.
		rootProfile := artifactpypi.PublicPyPIProfile()
		for _, canonical := range artifactpypi.AllSourceProfiles() {
			if canonical.Name() == artifactpypi.RootSourceProfileNameFromContext(ctx) {
				rootProfile = canonical
				break
			}
		}
		pages := make([]artifactpypi.SimpleProject, 0, len(report.Candidates()))
		for _, candidate := range report.Candidates() {
			fetchScript := simpleJSONFetchScript
			fetchArguments := []string{candidate.Project()}
			profile := artifactpypi.PublicPyPIProfile()
			if candidate.Source() != artifactpypi.PublicPyPIProfile().Source() {
				fetchScript = pytorchHTMLFetchScript
				fetchArguments = []string{r.profile.IndexURL(), candidate.Project()}
				profile = r.profile
			}
			body, err := r.runner.Output(resolveCtx, "docker", append(boundaryExecArguments(containerID, boundaryLaunchMode, "python", "-I", "-c", fetchScript), fetchArguments...)...)
			if err != nil {
				return domain.DependencyResolution{}, errors.New("fetch PyPI Simple metadata failed")
			}
			page, err := artifactpypi.ParseSimpleProjectForRootProfile(candidate.Project(), body, profile, rootProfile)
			if err != nil {
				return domain.DependencyResolution{}, err
			}
			pages = append(pages, page)
		}
		candidates, err := artifactpypi.CrossCheckReport(report, pages)
		if err != nil {
			return domain.DependencyResolution{}, err
		}
		graph, err := artifactpypi.BuildLockedGraph(reference, candidates)
		if err != nil {
			return domain.DependencyResolution{}, err
		}
		sum := sha256.Sum256(reportBytes)
		digest, err := domain.NewSHA256Digest(hex.EncodeToString(sum[:]))
		if err != nil {
			return domain.DependencyResolution{}, err
		}
		runtimeIdentity := "python:" + pythonRuntime.PythonVersion + ";pip:" + pythonRuntime.PipVersion + ";target:" + pythonRuntime.InterpreterTag + "/" + pythonRuntime.ABITag + "/" + pythonRuntime.PlatformTag + ";source:" + r.profile.Name()
		resolution, err := domain.NewDependencyResolution(graph, runtimeIdentity, digest)
		if err != nil || len(selectedControls) == 0 {
			return resolution, err
		}
		return resolution.WithProjectControls(selectedControls)
	})
}

// withPythonResolverSession keeps the existing PyPI/PyTorch lifecycle and
// fail-closed cleanup shared with the independent UV metadata/archive reader.
func (r *PyPIResolver) withPythonResolverSession(ctx context.Context, reference domain.ArtifactReference, operation func(context.Context, string, PythonRuntime) (domain.DependencyResolution, error)) (domain.DependencyResolution, error) {
	if operation == nil {
		return domain.DependencyResolution{}, errors.New("valid PyPI resolver request is required")
	}
	var resolution domain.DependencyResolution
	err := r.withPythonResolverSourceSession(ctx, reference.Source(), func(ctx context.Context, container string, runtime PythonRuntime) error {
		var err error
		resolution, err = operation(ctx, container, runtime)
		return err
	})
	if err != nil {
		return domain.DependencyResolution{}, err
	}
	return resolution, nil
}

// Complete-project readers enter with their actual source, without a dummy
// requested artifact. The original lifecycle and fail-closed cleanup are shared.
func (r *PyPIResolver) withPythonResolverSourceSession(ctx context.Context, source domain.SourceID, operation func(context.Context, string, PythonRuntime) error) (resultErr error) {
	if r == nil || r.runner == nil || r.endpoints == nil || r.observer == nil || r.probe == nil || ctx == nil || operation == nil || source != r.profile.Source() {
		return errors.New("valid PyPI resolver request is required")
	}
	capability, err := r.probe(ctx)
	if err != nil || !capability.Available || capability.Runtime != PinnedPythonRuntime() {
		return errors.New("PyPI resolver runtime is unavailable")
	}
	endpointNames := artifactpypiProfileEndpoints(r.profile)
	addressesByName, err := r.endpoints.Resolve(ctx, endpointNames)
	if err != nil {
		return errors.New("PyPI resolver endpoint preflight failed")
	}
	addresses, hostArguments, err := resolverNetworkArguments(r.profile, addressesByName)
	if err != nil {
		return errors.New("PyPI resolver endpoint preflight is unsafe")
	}
	policy, err := NewResolverNetworkPolicy(r.runner, r.policy)
	if err != nil {
		return err
	}
	network, err := policy.Prepare(ctx, addresses)
	if err != nil {
		return err
	}
	containerID := ""
	var trace TraceReader
	defer func() {
		var cleanupErr error
		if containerID != "" {
			cleanupCtx, cleanupCancel := resolverCleanupContext()
			_, removeErr := r.runner.Output(cleanupCtx, "docker", "rm", "--force", containerID)
			cleanupCancel()
			if removeErr != nil {
				cleanupErr = errors.New("PyPI resolver container cleanup failed")
			}
			if trace != nil {
				collectCtx, cancel := context.WithTimeout(context.Background(), cleanupTimeout)
				_, limitation, diagnostic := collectTraceDiagnostic(collectCtx, trace)
				cancel()
				if limitation != "" {
					cleanupErr = errors.Join(cleanupErr, fmt.Errorf("PyPI resolver observation is incomplete: %s", diagnostic))
				}
			}
		}
		cleanupCtx, cleanupCancel := resolverCleanupContext()
		closeErr := policy.Close(cleanupCtx)
		cleanupCancel()
		if closeErr != nil {
			cleanupErr = errors.Join(cleanupErr, closeErr)
		}
		if cleanupErr != nil {
			if resultErr != nil {
				resultErr = errors.Join(resultErr, cleanupErr)
			} else {
				resultErr = cleanupErr
			}
		}
	}()

	image := capability.resolverImage
	if image == "" {
		image = capability.Runtime.ImageReference
	}
	created, err := r.runner.Output(ctx, "docker", pypiCreateArguments(network, hostArguments, image)...)
	if err != nil || !containerIDPattern.MatchString(strings.TrimSpace(string(created))) {
		return errors.New("create PyPI resolver container failed")
	}
	containerID = strings.TrimSpace(string(created))
	trace, err = startTrace(ctx, r.observer, containerID, resolverObserverProfile(r.profile))
	if err != nil {
		return errors.New("start PyPI resolver observer failed")
	}
	if _, err := r.runner.Output(ctx, "docker", "start", containerID); err != nil {
		return errors.New("start PyPI resolver container failed")
	}
	if err := awaitMountAnchors(ctx, r.observer, containerID); err != nil {
		return errors.New("PyPI resolver observer mount anchors failed")
	}
	if err := awaitBoundaryHelper(ctx, r.runner, containerID); err != nil {
		return err
	}
	if err := verifyPyPIResolverRuntime(ctx, r.runner, containerID, capability.Runtime); err != nil {
		return err
	}
	if err := preparePyPIResolverProject(ctx, r.runner, containerID); err != nil {
		return err
	}
	return operation(ctx, containerID, capability.Runtime)
}

func preparePyPIResolverProject(ctx context.Context, runner CommandRunner, containerID string) error {
	if _, err := runner.Output(ctx, "docker", boundaryExecArguments(containerID, boundaryLaunchMode, "python", "-I", "-c", "import os; os.makedirs('"+pypiResolverProjectDir+"', mode=0o700, exist_ok=True)")...); err != nil {
		return errors.New("prepare PyPI resolver private workspace failed")
	}
	return nil
}

const defaultPyPIResolverDuration = 5 * time.Minute

func (r *PyPIResolver) resolvePyTorchGraph(ctx context.Context, containerID string, runtime PythonRuntime, reference domain.ArtifactReference) ([]artifactpypi.Candidate, []byte, error) {
	return r.resolvePyTorchGraphWithUpgrade(ctx, containerID, runtime, reference, nil)
}

func (r *PyPIResolver) resolvePyTorchGraphWithUpgrade(ctx context.Context, containerID string, runtime PythonRuntime, reference domain.ArtifactReference, upgrade *pyTorchUpgradeTraversal) ([]artifactpypi.Candidate, []byte, error) {
	request, err := pypiRequirement(reference)
	if err != nil {
		return nil, nil, errors.New("PyTorch resolver reference is invalid")
	}
	if upgrade != nil && !upgrade.final {
		request = upgrade.input.Requirement().Requirement()
	}
	type pending struct {
		request string
		profile artifactpypi.SourceProfile
		primary bool
		parent  string
	}
	queue := []pending{{request: request, profile: r.profile, primary: true}}
	candidates := make(map[string]artifactpypi.Candidate)
	requests := make(map[string][]artifactpypi.BoundedRequirement)
	sources := make(map[string]domain.SourceID)
	seenRequests := make(map[string]bool)
	upgradeRequirements := make(map[string]bool)
	type selection struct {
		request    string
		reportFrom int
		reportTo   int
	}
	selections := make(map[string]selection)
	reports := make([]byte, 0)
	maxProjects := artifactpypi.ResourcePolicyFromContext(ctx).MaxGraphArtifacts()
	if maxProjects <= 0 || maxProjects > maxPyTorchReports {
		return nil, nil, errors.New("PyTorch resolver traversal policy is invalid")
	}
	edges := 0
	reportCount := 0
	for len(queue) > 0 {
		current := queue[0]
		queue = queue[1:]
		project, err := artifactpypi.DependencyProject(current.request)
		if err != nil {
			return nil, nil, errors.New("PyTorch dependency requirement is invalid")
		}
		requestKey := current.parent + "\x00" + project + "\x00" + current.profile.Source().String() + "\x00" + current.request
		if seenRequests[requestKey] {
			continue
		}
		seenRequests[requestKey] = true
		if source, seen := sources[project]; seen && source != current.profile.Source() {
			return nil, nil, errors.New("PyTorch dependency sources conflict")
		}
		if _, seen := sources[project]; !seen && len(sources) >= maxProjects {
			return nil, nil, errors.New("PyTorch resolver project traversal exceeds bound")
		}
		sources[project] = current.profile.Source()
		if !current.primary {
			bounded, err := artifactpypi.ParseBoundedRequirement(current.request)
			if err != nil || bounded.Project() != project {
				return nil, nil, errors.New("PyTorch dependency requirement is unsupported")
			}
			add := true
			if upgrade != nil {
				single, err := artifactpypi.AggregateBoundedRequirements(project, []artifactpypi.BoundedRequirement{bounded})
				if err != nil {
					return nil, nil, err
				}
				key := project + "\x00" + single.Request()
				add = !upgradeRequirements[key]
				upgradeRequirements[key] = true
			}
			if add {
				requests[project] = append(requests[project], bounded)
			}
		}
		candidateReference, err := artifactpypi.ParseReferenceForSource(project, current.profile.Source())
		if err != nil {
			return nil, nil, err
		}
		selectedRequest := current.request
		requestedExtras := []string(nil)
		if !current.primary {
			aggregated, aggregateErr := artifactpypi.AggregateBoundedRequirements(project, requests[project])
			selectedRequest, err = aggregated.Request(), aggregateErr
			if err != nil {
				return nil, nil, errors.New("PyTorch dependency aggregate is invalid")
			}
			requestedExtras = aggregated.Extras()
		}
		if upgrade != nil && !current.primary {
			selectedRequest, requestedExtras, err = upgrade.withRetainedExtras(project, requests[project], candidates)
			if err != nil {
				return nil, nil, err
			}
			// Only identical same-phase intent reuses its already fresh candidate.
			// Every incoming edge still contributes its requirement; a changed
			// constraint or extra context must go through selection again.
			if candidate, exists := candidates[project]; exists && selections[project].request == selectedRequest {
				if candidate.Source() != current.profile.Source() || !candidate.SatisfiesBoundedRequirements(requests[project]) {
					return nil, nil, errors.New("repeated named upgrade request does not satisfy incoming requirements")
				}
				continue
			}
		}
		if reportCount >= maxPyTorchReports || len(reports) > maxPyTorchReportBytes-maxPyTorchSingleReport {
			return nil, nil, errors.New("PyTorch resolver report traversal exceeds bound")
		}
		remainingReportBytes := maxPyTorchReportBytes - len(reports)
		if remainingReportBytes > maxPyTorchSingleReport {
			remainingReportBytes = maxPyTorchSingleReport
		}
		var candidate artifactpypi.Candidate
		var report []byte
		if upgrade == nil {
			previous, selected := selections[project]
			if selected && !current.primary && previous.request == selectedRequest {
				if err := ctx.Err(); err != nil {
					return nil, nil, err
				}
				// This resolver session already checked the exact same-source
				// request. Keep the report and edge accounting for this visit.
				candidate = candidates[project]
				report = reports[previous.reportFrom:previous.reportTo]
			} else {
				candidate, report, err = r.resolvePyTorchCandidate(ctx, containerID, runtime, candidateReference, current.profile, selectedRequest, requestedExtras, remainingReportBytes)
			}
		} else {
			candidate, report, err = r.resolvePyTorchUpgradeCandidate(ctx, containerID, runtime, current.profile, selectedRequest, requestedExtras, current.primary, remainingReportBytes, upgrade)
		}
		if err != nil {
			return nil, nil, err
		}
		reportCount++
		if len(report) > maxPyTorchReportBytes-len(reports) {
			return nil, nil, errors.New("PyTorch resolver report traversal exceeds bound")
		}
		if candidate.Source() != current.profile.Source() || (!current.primary && !candidate.SatisfiesBoundedRequirements(requests[project])) {
			return nil, nil, errors.New("PyTorch dependency candidate does not satisfy all requirements")
		}
		candidates[project] = candidate.WithPrimary(current.primary)
		from := len(reports)
		reports = append(reports, report...)
		selections[project] = selection{request: selectedRequest, reportFrom: from, reportTo: len(reports)}
		for _, requirement := range candidate.DependencyRequirements() {
			dependency, err := artifactpypi.DependencyProject(requirement)
			if err != nil {
				return nil, nil, err
			}
			profile := artifactpypi.PublicPyPIProfile()
			if artifactpypi.IsPyTorchOwnedProject(dependency) {
				profile = r.profile
			}
			if edges >= maxPyTorchGraphEdges || len(queue) >= maxPyTorchPendingEntries {
				return nil, nil, errors.New("PyTorch resolver dependency traversal exceeds bound")
			}
			edges++
			queue = append(queue, pending{request: requirement, profile: profile, parent: candidate.Project()})
		}
	}
	result := make([]artifactpypi.Candidate, 0, len(candidates))
	for _, candidate := range candidates {
		result = append(result, candidate)
	}
	return result, reports, nil
}

func (r *PyPIResolver) resolvePyTorchCandidate(ctx context.Context, containerID string, runtime PythonRuntime, reference domain.ArtifactReference, profile artifactpypi.SourceProfile, requirement string, requestedExtras []string, reportLimit int) (artifactpypi.Candidate, []byte, error) {
	return r.resolvePyTorchCandidateWithUpgrade(ctx, containerID, runtime, reference, profile, requirement, requestedExtras, reportLimit, false, "")
}

func (r *PyPIResolver) resolvePyTorchCandidateWithUpgrade(ctx context.Context, containerID string, runtime PythonRuntime, reference domain.ArtifactReference, profile artifactpypi.SourceProfile, requirement string, requestedExtras []string, reportLimit int, ignoreInstalled bool, constraints string) (artifactpypi.Candidate, []byte, error) {
	if reportLimit <= 0 || reportLimit > maxPyTorchSingleReport {
		return artifactpypi.Candidate{}, nil, errors.New("PyTorch resolver report bound is invalid")
	}
	arguments := []string{"install", "--dry-run", "--report", pypiResolverProjectDir + "/report.json", "--disable-pip-version-check", "--no-input", "--no-cache-dir", "--isolated", "--no-deps", "--index-url", profile.IndexURL()}
	if ignoreInstalled {
		arguments = append(arguments, "--ignore-installed")
	}
	if constraints != "" {
		if constraints != pypiResolverProjectDir+"/upgrade-constraints.txt" {
			return artifactpypi.Candidate{}, nil, errors.New("source-pinned upgrade constraint path is invalid")
		}
		arguments = append(arguments, "--constraint", constraints)
	}
	arguments = append(arguments, requirement)
	var reportBytes []byte
	var err error
	if ignoreInstalled {
		launch := boundaryExecArguments(containerID, boundaryLaunchMode, "python", "-I", "-c", pyTorchUpgradeFreshScript, "", pypiResolverProjectDir+"/report.json", strconv.Itoa(reportLimit))
		reportBytes, err = r.runner.Output(ctx, "docker", append(launch, arguments...)...)
	} else {
		if _, err = r.runner.Output(ctx, "docker", append(boundaryExecArguments(containerID, boundaryLaunchMode, "python", "-I", "-m", "pip"), arguments...)...); err != nil {
			return artifactpypi.Candidate{}, nil, errors.New("run source-pinned pip resolution failed")
		}
		reportBytes, err = r.runner.Output(ctx, "docker", boundaryExecArguments(containerID, boundaryLaunchMode, "python", "-I", "-c", boundedReadScript, pypiResolverProjectDir+"/report.json", strconv.Itoa(reportLimit))...)
	}
	if err != nil {
		return artifactpypi.Candidate{}, nil, errors.New("read source-pinned pip report failed")
	}
	if len(reportBytes) == 0 || len(reportBytes) > reportLimit {
		return artifactpypi.Candidate{}, nil, errors.New("PyTorch resolver report exceeds traversal bound")
	}
	report, err := artifactpypi.ParseInstallationReportForProfileWithExtras(reference, reportBytes, runtime.PipVersion, runtime.PythonVersion, profile, requestedExtras)
	if err != nil {
		return artifactpypi.Candidate{}, nil, fmt.Errorf("source-pinned pip report for %s is invalid: %w", requirement, err)
	}
	if len(report.Candidates()) != 1 {
		return artifactpypi.Candidate{}, nil, fmt.Errorf("source-pinned pip report candidate count for %s is invalid: %d", requirement, len(report.Candidates()))
	}
	candidate := report.Candidates()[0]
	fetchScript, fetchArguments := simpleJSONFetchScript, []string{candidate.Project()}
	if artifactpypi.IsPyTorchSource(profile.Source()) {
		fetchScript, fetchArguments = pytorchHTMLFetchScript, []string{profile.IndexURL(), candidate.Project()}
	}
	body, err := r.runner.Output(ctx, "docker", append(boundaryExecArguments(containerID, boundaryLaunchMode, "python", "-I", "-c", fetchScript), fetchArguments...)...)
	if err != nil {
		return artifactpypi.Candidate{}, nil, errors.New("fetch source-pinned Simple metadata failed")
	}
	page, err := artifactpypi.ParseSimpleProjectForRootProfile(candidate.Project(), body, profile, r.profile)
	if err != nil {
		return artifactpypi.Candidate{}, nil, err
	}
	if artifactpypi.IsPyTorchSource(profile.Source()) {
		coreMetadataURL, metadataErr := artifactpypi.PyTorchCoreMetadataURL(candidate, page)
		if metadataErr != nil {
			return artifactpypi.Candidate{}, nil, metadataErr
		}
		coreMetadata := []byte(nil)
		if coreMetadataURL != "" {
			coreMetadata, metadataErr = r.runner.Output(ctx, "docker", append(boundaryExecArguments(containerID, boundaryLaunchMode, "python", "-I", "-c", pytorchCoreMetadataFetchScript), coreMetadataURL)...)
			if metadataErr != nil {
				return artifactpypi.Candidate{}, nil, errors.New("fetch PyTorch Core Metadata failed")
			}
		}
		if metadataErr := artifactpypi.VerifyPyTorchCoreMetadata(candidate, page, coreMetadata); metadataErr != nil {
			return artifactpypi.Candidate{}, nil, metadataErr
		}
	}
	if _, err := artifactpypi.CrossCheckReport(report, []artifactpypi.SimpleProject{page}); err != nil {
		return artifactpypi.Candidate{}, nil, err
	}
	return candidate, reportBytes, nil
}

// pypiResolveArguments binds a PyTorch-owned root to exactly one official
// profile. Dependencies are deliberately not delegated to pip's multi-index
// selector: the resolver adds them through the canonical ownership table.
func pypiResolveArguments(profile artifactpypi.SourceProfile, request string) []string {
	arguments := []string{"install", "--dry-run", "--report", pypiResolverProjectDir + "/report.json", "--disable-pip-version-check", "--no-input", "--no-cache-dir", "--isolated", "--index-url", profile.IndexURL()}
	if artifactpypi.IsPyTorchSource(profile.Source()) {
		arguments = append(arguments, "--no-deps")
	}
	return append(arguments, request)
}

func pypiCreateArguments(network string, hostArguments []string, image string) []string {
	return pythonResolverCreateArguments(network, hostArguments, []string{"--tmpfs", boundaryHelperMount},
		[]string{"--tmpfs", pythonSitePath + ":rw,exec,nosuid,nodev,size=128m,uid=1000,gid=1000,mode=0700"}, image)
}

func pythonResolverCreateArguments(network string, hostArguments, helperMount, siteMount []string, image string) []string {
	arguments := []string{
		"create", "--pull", "never", "--runtime", gVisorRuntimeName,
		"--network", network,
		"--read-only",
		"--cap-drop", "ALL",
		"--cap-add", "SETUID", "--cap-add", "SETGID", "--cap-add", "SETPCAP",
		"--security-opt", "no-new-privileges",
		"--pids-limit", "64",
		"--memory", "512m",
		"--cpus", "1",
		"--ulimit", "cpu=60:60",
		"--tmpfs", "/tmp:rw,noexec,nosuid,nodev,size=128m,uid=1000,gid=1000,mode=0700",
	}
	arguments = append(arguments, siteMount...)
	arguments = append(arguments, helperMount...)
	arguments = append(arguments, isolatedContainerEnvironmentArguments()...)
	arguments = append(arguments, hostArguments...)
	arguments = append(arguments, image, "/bin/sh", "-ceu", boundaryContainerCommand())
	return arguments
}

func verifyPyPIResolverRuntime(ctx context.Context, runner CommandRunner, containerID string, runtime PythonRuntime) error {
	python, err := runner.Output(ctx, "docker", boundaryExecArguments(containerID, boundaryLaunchMode, "python", "-I", "-c", "import sys; print('.'.join(map(str, sys.version_info[:3])))")...)
	if err != nil {
		return fmt.Errorf("PyPI resolver Python runtime query failed: %s", pythonCommandErrorReason(err))
	}
	if strings.TrimSpace(string(python)) != runtime.PythonVersion {
		return errors.New("PyPI resolver Python runtime version mismatch")
	}
	pip, err := runner.Output(ctx, "docker", boundaryExecArguments(containerID, boundaryLaunchMode, "python", "-I", "-m", "pip", "--version")...)
	if err != nil || !strings.HasPrefix(strings.TrimSpace(string(pip)), "pip "+runtime.PipVersion+" ") {
		return errors.New("PyPI resolver pip runtime version mismatch")
	}
	tags, err := runner.Output(ctx, "docker", boundaryExecArguments(containerID, boundaryLaunchMode, "python", "-I", "-m", "pip", "debug", "--verbose")...)
	if err != nil || !containsExactLine(string(tags), runtime.InterpreterTag+"-"+runtime.ABITag+"-"+runtime.PlatformTag) {
		return errors.New("PyPI resolver target tags are unavailable")
	}
	return nil
}

func containsExactLine(output, expected string) bool {
	for _, line := range strings.Split(output, "\n") {
		if strings.TrimSpace(line) == expected {
			return true
		}
	}
	return false
}

func pypiRequirement(reference domain.ArtifactReference) (string, error) {
	project, err := artifactpypi.RequestedProject(reference)
	if err != nil {
		return "", err
	}
	version, present, err := artifactpypi.RequestedVersion(reference)
	if err != nil {
		return "", err
	}
	if present {
		return project + "==" + version, nil
	}
	return project, nil
}

func pypiNetworkArguments(addressesByName map[string][]netip.Addr) ([]netip.Addr, []string, error) {
	return resolverNetworkArguments(artifactpypi.PublicPyPIProfile(), addressesByName)
}

func artifactpypiProfileEndpoints(profile artifactpypi.SourceProfile) []string {
	if profile.Source() == (artifactpypi.SourceProfile{}).Source() {
		return nil
	}
	if profile.Source() == artifactpypi.PublicPyPIProfile().Source() {
		return append([]string(nil), pypiResolverEndpoints...)
	}
	// The profile owns the endpoint set; PyTorch additionally reaches the
	// canonical PyPI endpoints for ordinary transitive dependencies.
	names := []string{profile.IndexHost()}
	names = append(names, profile.DistributionHosts()...)
	if artifactpypi.IsPyTorchSource(profile.Source()) {
		names = append(names, artifactpypi.PublicPyPIProfile().IndexHost())
		names = append(names, artifactpypi.PublicPyPIProfile().DistributionHosts()...)
	}
	sort.Strings(names)
	unique := names[:0]
	for _, name := range names {
		if len(unique) == 0 || unique[len(unique)-1] != name {
			unique = append(unique, name)
		}
	}
	return unique
}

func resolverNetworkArguments(profile artifactpypi.SourceProfile, addressesByName map[string][]netip.Addr) ([]netip.Addr, []string, error) {
	endpoints := artifactpypiProfileEndpoints(profile)
	if len(addressesByName) != len(endpoints) {
		return nil, nil, errors.New("unexpected endpoint set")
	}
	all := make([]netip.Addr, 0)
	seen := make(map[netip.Addr]bool)
	arguments := make([]string, 0)
	for _, name := range endpoints {
		addresses := append([]netip.Addr(nil), addressesByName[name]...)
		if len(addresses) == 0 {
			return nil, nil, errors.New("endpoint address is missing")
		}
		sort.Slice(addresses, func(i, j int) bool { return addresses[i].Less(addresses[j]) })
		seenForName := make(map[netip.Addr]bool, len(addresses))
		for _, address := range addresses {
			if !address.IsValid() || !address.Is4() || address.IsPrivate() || address.IsLoopback() || address.IsMulticast() || address.IsUnspecified() {
				return nil, nil, errors.New("endpoint address is unsafe")
			}
			if seenForName[address] {
				return nil, nil, errors.New("endpoint address is ambiguous")
			}
			seenForName[address] = true
			arguments = append(arguments, "--add-host", name+":"+address.String())
			if !seen[address] {
				seen[address] = true
				all = append(all, address)
			}
		}
	}
	if err := validateResolverEndpoints(all); err != nil {
		return nil, nil, err
	}
	return all, arguments, nil
}

type systemNamedEndpointResolver struct{}

func (systemNamedEndpointResolver) Resolve(ctx context.Context, names []string) (map[string][]netip.Addr, error) {
	if ctx == nil || len(names) == 0 {
		return nil, errors.New("endpoint names are required")
	}
	resolved := make(map[string][]netip.Addr, len(names))
	for _, name := range names {
		trusted := false
		for _, profile := range artifactpypi.AllSourceProfiles() {
			if profile.IndexHost() == name {
				trusted = true
			}
			for _, host := range profile.DistributionHosts() {
				if host == name {
					trusted = true
				}
			}
		}
		if !trusted {
			return nil, errors.New("endpoint is not trusted")
		}
		addresses, err := net.DefaultResolver.LookupNetIP(ctx, "ip4", name)
		if err != nil {
			return nil, errors.New("endpoint lookup failed")
		}
		resolved[name] = append([]netip.Addr(nil), addresses...)
	}
	return resolved, nil
}

const heloxUserAgent = "helox/0"

const boundedReadScript = "import os,sys\np=sys.argv[1]\nlimit=int(sys.argv[2])\nsize=os.stat(p).st_size\nif size < 1 or size > limit: raise SystemExit(1)\nwith open(p, 'rb') as f: data=f.read(limit+1)\nif len(data) != size or len(data) > limit: raise SystemExit(1)\nsys.stdout.buffer.write(data)\n"

const simpleJSONFetchScript = "import sys,urllib.error,urllib.request\nclass NoRedirect(urllib.request.HTTPRedirectHandler):\n def redirect_request(self, req, fp, code, msg, headers, newurl): return None\nproject=sys.argv[1]\nurl='https://pypi.org/simple/'+project+'/'\nrequest=urllib.request.Request(url, headers={'Accept':'application/vnd.pypi.simple.v1+json'})\nresponse=urllib.request.build_opener(NoRedirect).open(request, timeout=15)\nif response.status != 200 or response.geturl() != url: raise SystemExit(1)\nif response.headers.get_content_type().lower() != 'application/vnd.pypi.simple.v1+json': raise SystemExit(1)\nlength=response.headers.get('Content-Length')\nif length is not None and (not length.isdigit() or int(length) < 1 or int(length) > 4194304): raise SystemExit(1)\nbody=response.read(4194305)\nif len(body) < 1 or len(body) > 4194304: raise SystemExit(1)\nsys.stdout.buffer.write(body)\n"

const pytorchHTMLFetchScript = "import sys,urllib.request\nclass NoRedirect(urllib.request.HTTPRedirectHandler):\n def redirect_request(self, req, fp, code, msg, headers, newurl): return None\nbase=sys.argv[1]\nproject=sys.argv[2]\nurl=base+project+'/'\nrequest=urllib.request.Request(url, headers={'Accept':'text/html', 'User-Agent':'" + heloxUserAgent + "'})\nresponse=urllib.request.build_opener(NoRedirect).open(request, timeout=15)\nif response.status != 200 or response.geturl() != url: raise SystemExit(1)\nif response.headers.get_content_type().lower() != 'text/html': raise SystemExit(1)\nlength=response.headers.get('Content-Length')\nif length is not None and (not length.isdigit() or int(length) < 1 or int(length) > 4194304): raise SystemExit(1)\nbody=response.read(4194305)\nif len(body) < 1 or len(body) > 4194304: raise SystemExit(1)\nsys.stdout.buffer.write(body)\n"

const pytorchCoreMetadataFetchScript = "import sys,urllib.request\nclass NoRedirect(urllib.request.HTTPRedirectHandler):\n def redirect_request(self, req, fp, code, msg, headers, newurl): return None\nurl=sys.argv[1]\nrequest=urllib.request.Request(url, headers={'Accept':'text/plain, application/octet-stream', 'User-Agent':'" + heloxUserAgent + "'})\nresponse=urllib.request.build_opener(NoRedirect).open(request, timeout=15)\nif response.status != 200 or response.geturl() != url: raise SystemExit(1)\nlength=response.headers.get('Content-Length')\nif length is not None and (not length.isdigit() or int(length) < 1 or int(length) > 2097152): raise SystemExit(1)\nbody=response.read(2097153)\nif len(body) < 1 or len(body) > 2097152: raise SystemExit(1)\nsys.stdout.buffer.write(body)\n"
