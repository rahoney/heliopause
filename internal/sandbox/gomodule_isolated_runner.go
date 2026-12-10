package sandbox

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	artifactgomodule "github.com/rahoney/heliopause/internal/artifact/gomodule"
)

const (
	goResolverProfile      = "go-module-resolver"
	goResolverGuestProject = "/tmp/haa-go-project"
	goResolverGuestCache   = "/tmp/haa-go-modules"
	goResolverBinary       = "/usr/local/go/bin/go"
	goResolverOutputLimit  = 4 << 20
)

// IsolatedGoModuleRunner executes only resolver grammar, never project source,
// in a disposable pinned gVisor runtime. It cannot be used as a build runner.
type IsolatedGoModuleRunner struct {
	runner    CommandRunner
	endpoints NamedEndpointResolver
	observer  TraceObserver
	probe     func(context.Context) (GoCapability, error)
	policy    ResolverPolicyService
}

// Only this registered runner can produce this failure type. Upstream resolver
// wrappers may retain its bounded diagnostics without trusting arbitrary
// errors from a Host/stub runner or exposing command stderr.
type isolatedGoResolverFailure struct {
	cause                   error
	phase                   string
	controlFile             string
	controlElapsed          time.Duration
	controlRemainingAtStart *time.Duration
	operationContext        error
	commandFailure          goResolverCommandFailure
	diagnostic              TraceDiagnostic
}

type goResolverCommandFailure struct {
	cause           error
	reason          string
	contextReason   string
	admission       string
	admissionReason string
}

func (e *isolatedGoResolverFailure) Error() string {
	message := "isolated go resolver failed: phase=" + e.phase
	if e.controlFile != "" {
		message += " input=" + e.controlFile
	}
	if e.commandFailure.reason != "" {
		message += " command_error=" + e.commandFailure.reason
	}
	if e.commandFailure.contextReason != "" {
		message += " command_context=" + e.commandFailure.contextReason
	}
	if e.operationContext != nil && e.commandFailure.contextReason == "" {
		message += " operation_context=" + pythonCommandErrorReason(e.operationContext)
	}
	if e.commandFailure.admission != "" {
		message += " admission_error=" + e.commandFailure.admission
	}
	if e.commandFailure.admissionReason != "" {
		message += " admission_reason=" + e.commandFailure.admissionReason
	}
	if e.controlFile != "" {
		message += fmt.Sprintf(" control_elapsed_us=%d", e.controlElapsed.Microseconds())
		if e.controlRemainingAtStart != nil {
			message += fmt.Sprintf(" control_remaining_us_at_start=%d", e.controlRemainingAtStart.Microseconds())
		}
	}
	if e.diagnostic.Reason != "" {
		message += " " + e.diagnostic.String()
	}
	return message
}
func (e *isolatedGoResolverFailure) Unwrap() error { return e.cause }

func NewLinuxGoModuleRunner(executor TrustedExecutor, observer TraceObserver, policy ResolverPolicyService) (*IsolatedGoModuleRunner, error) {
	if executor == nil {
		return nil, errors.New("go resolver requires trusted executor")
	}
	return newIsolatedGoModuleRunner(executor, goNamedEndpointResolver{}, observer, func(ctx context.Context) (GoCapability, error) { return ProbeGo(ctx, executor) }, policy)
}

func newIsolatedGoModuleRunner(runner CommandRunner, endpoints NamedEndpointResolver, observer TraceObserver, probe func(context.Context) (GoCapability, error), policy ResolverPolicyService) (*IsolatedGoModuleRunner, error) {
	if runner == nil || endpoints == nil || observer == nil || probe == nil || policy == nil {
		return nil, errors.New("go resolver requires runtime, network and observation boundaries")
	}
	if _, ok := runner.(inputCommandRunner); !ok {
		return nil, errors.New("go resolver requires bounded control input")
	}
	if _, ok := runner.(interface {
		RunOutput(context.Context, io.Writer, string, ...string) error
	}); !ok {
		return nil, errors.New("go resolver requires bounded output")
	}
	return &IsolatedGoModuleRunner{admissionAwareRunner(runner), endpoints, observer, probe, policy}, nil
}

func (r *IsolatedGoModuleRunner) RunGo(ctx context.Context, workspace string, environment []string, arguments ...string) ([]byte, error) {
	if strings.Join(arguments, "\x00") == "mod\x00tidy" {
		return nil, errors.New("go tidy requires explicit frozen source")
	}
	return r.runGo(ctx, workspace, environment, nil, arguments...)
}

func (r *IsolatedGoModuleRunner) RunGoProject(ctx context.Context, workspace string, environment []string, arguments ...string) (output []byte, resultErr error) {
	key := strings.Join(arguments, "\x00")
	if key != "mod\x00tidy" && key != "mod\x00download\x00-json\x00all" && key != "mod\x00graph" {
		return nil, errors.New("go source resolver command is unsupported")
	}
	source, err := CaptureGoProjectSource(ctx, workspace)
	if err != nil {
		return nil, err
	}
	defer func() {
		resultErr = errors.Join(resultErr, source.Close())
		if resultErr != nil {
			output = nil
		}
	}()
	return r.runGo(ctx, workspace, environment, source, arguments...)
}

func (r *IsolatedGoModuleRunner) runGo(ctx context.Context, workspace string, environment []string, source *GoProjectSource, arguments ...string) (output []byte, resultErr error) {
	if r == nil || r.runner == nil || ctx == nil || !validGoResolverCommand(arguments) {
		return nil, errors.New("go resolver command is unsupported")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(environment) == 0 {
		return nil, errors.New("go resolver environment is missing")
	}
	cache := strings.TrimPrefix(environment[len(environment)-1], "GOMODCACHE=")
	if artifactgomodule.ValidateResolverEnvironmentForCache(environment, cache) != nil {
		return nil, errors.New("go resolver environment is not canonical")
	}
	if !filepath.IsAbs(workspace) || filepath.Clean(workspace) != workspace || workspace == "/" {
		return nil, errors.New("go resolver workspace is invalid")
	}
	beforeControls, err := readGoFrozenControls(workspace)
	if err != nil {
		return nil, err
	}
	beforeMod, beforeSum, err := goFrozenControlBodies(beforeControls)
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(workspace)
	if err != nil || source == nil && len(entries) != 2 {
		return nil, errors.New("go resolver accepts private controls only")
	}
	capability, err := r.probe(ctx)
	if err != nil || !capability.Available || capability.Runtime != PinnedGoRuntime() {
		return nil, errors.New("go resolver pinned runtime unavailable")
	}
	addresses, err := r.endpoints.Resolve(ctx, []string{"proxy.golang.org", "sum.golang.org"})
	if err != nil {
		return nil, errors.New("go resolver endpoint lookup failed")
	}
	allowed, hosts, err := goResolverNetworkArguments(addresses)
	if err != nil {
		return nil, err
	}
	policy, err := NewResolverNetworkPolicy(r.runner, r.policy)
	if err != nil {
		return nil, err
	}
	network, err := policy.Prepare(ctx, allowed)
	if err != nil {
		return nil, err
	}
	containerID := ""
	var trace TraceReader
	var selectedMod, selectedSum []byte
	var firstDiagnostic TraceDiagnostic
	var commandFailure goResolverCommandFailure
	var failedControlFile string
	var controlElapsed time.Duration
	var controlRemainingAtStart *time.Duration
	phase := "CREATE"
	defer func() {
		primaryFailed := resultErr != nil
		var cleanupErr error
		if containerID != "" {
			cleanupCtx, cancel := resolverCleanupContext()
			_, removeErr := r.runner.Output(cleanupCtx, "docker", "rm", "--force", containerID)
			cancel()
			if removeErr != nil {
				cleanupErr = errors.New("go resolver container cleanup failed")
			}
			if trace != nil {
				collectCtx, cancel := resolverCleanupContext()
				_, limitation, diagnostic := collectTraceDiagnostic(collectCtx, trace)
				firstDiagnostic = diagnostic
				cancel()
				if limitation != "" {
					cleanupErr = errors.Join(cleanupErr, fmt.Errorf("go resolver observation failed: %s", diagnostic))
				}
				for _, kind := range []string{"process-exec-unexpected", "filesystem-outside-workspace", "honeytoken-access", "network-attempt"} {
					if diagnostic.KindCounts[kind] != 0 {
						cleanupErr = errors.Join(cleanupErr, errors.New("go resolver crossed its controlled boundary"))
					}
				}
			}
		}
		cleanupCtx, cancel := resolverCleanupContext()
		cleanupErr = errors.Join(cleanupErr, policy.Close(cleanupCtx), ctx.Err())
		cancel()
		resultErr = errors.Join(resultErr, cleanupErr)
		if !primaryFailed && cleanupErr != nil {
			phase = "CLEANUP"
		}
		if resultErr == nil && source != nil {
			phase = "VERIFY_SOURCE"
			resultErr = errors.Join(source.Verify(ctx), ctx.Err())
		}
		if resultErr == nil {
			phase = "PUBLISH_CONTROLS"
			// Cancellation can arrive while the independent cleanup or source check runs.
			if resultErr = ctx.Err(); resultErr == nil {
				resultErr = storeGoResolverControls(workspace, beforeMod, beforeSum, selectedMod, selectedSum)
			}
		}
		if resultErr != nil {
			output = nil
			resultErr = &isolatedGoResolverFailure{
				cause:                   resultErr,
				phase:                   phase,
				controlFile:             failedControlFile,
				controlElapsed:          controlElapsed,
				controlRemainingAtStart: controlRemainingAtStart,
				operationContext:        ctx.Err(),
				commandFailure:          commandFailure,
				diagnostic:              firstDiagnostic,
			}
		}
	}()
	created, err := r.runner.Output(ctx, "docker", goResolverCreateArguments(network, hosts)...)
	if err != nil || !containerIDPattern.MatchString(strings.TrimSpace(string(created))) {
		return nil, errors.New("create go resolver container failed")
	}
	containerID = strings.TrimSpace(string(created))
	phase = "REGISTER"
	trace, err = startTrace(ctx, r.observer, containerID, goResolverProfile)
	if err != nil {
		return nil, fmt.Errorf("register go resolver observer failed: %s", pythonCommandErrorReason(err))
	}
	phase = "START"
	if _, err := r.runner.Output(ctx, "docker", "start", containerID); err != nil {
		return nil, errors.New("start go resolver container failed")
	}
	phase = "HELPER"
	if err := awaitBoundaryHelper(ctx, r.runner, containerID); err != nil {
		return nil, err
	}
	phase = "TOPOLOGY"
	if err := awaitMountAnchors(ctx, r.observer, containerID); err != nil {
		return nil, errors.New("go resolver topology unavailable")
	}
	// The locked Go tool's default local telemetry starts a sidecar even for
	// version. Disable it in the disposable, HAA-owned configuration before
	// any Go command; telemetry is outside the resolver command grammar.
	writeInput := func(body io.Reader, script string) goResolverCommandFailure {
		err := r.runner.(inputCommandRunner).RunInput(ctx, body, "docker", boundaryInputExecArguments(containerID, boundaryLaunchMode, "/bin/sh", "-ceu", script)...)
		return classifyGoResolverCommandFailure(ctx, err, false)
	}
	phase = "CONFIG"
	if commandFailure = writeInput(strings.NewReader("off\n"), "umask 077; mkdir -p /tmp/.config/go/telemetry; cat > /tmp/.config/go/telemetry/mode"); commandFailure.cause != nil {
		return nil, commandFailure.cause
	}
	phase = "TOOLCHAIN_QUERY"
	version, commandFailure := r.boundedOutput(ctx, containerID, goResolverBinary, "version")
	if commandFailure.cause != nil {
		return nil, commandFailure.cause
	}
	phase = "TOOLCHAIN_IDENTITY"
	if strings.TrimSpace(string(version)) != "go version go"+capability.Runtime.GoVersion+" linux/amd64" {
		return nil, errors.New("go resolver toolchain identity mismatch")
	}

	phase = "CONTROLS"
	for _, control := range []struct {
		name string
		body []byte
	}{{"go.mod", beforeMod}, {"go.sum", beforeSum}} {
		command := "umask 077; mkdir -p " + goResolverGuestProject + "; cat > " + goResolverGuestProject + "/" + control.name
		started := time.Now()
		if commandFailure = writeInput(bytes.NewReader(control.body), command); commandFailure.cause != nil {
			failedControlFile = control.name
			controlElapsed = time.Since(started)
			if deadline, ok := ctx.Deadline(); ok {
				remaining := deadline.Sub(started)
				controlRemainingAtStart = &remaining
			}
			return nil, commandFailure.cause
		}
	}
	if source != nil {
		phase = "SOURCE"
		archive, err := source.Archive()
		if err != nil {
			return nil, err
		}
		if commandFailure = writeInput(bytes.NewReader(archive), "tar -xf - -C "+goResolverGuestProject); commandFailure.cause != nil {
			return nil, commandFailure.cause
		}
	}

	operationCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	phase = "COMMAND"
	output, commandFailure = r.boundedOutput(operationCtx, containerID, append([]string{goResolverBinary, "-C", goResolverGuestProject}, arguments...)...)
	if commandFailure.cause != nil {
		return nil, commandFailure.cause
	}
	phase = "SELECTED_MOD"
	selectedMod, commandFailure = r.boundedOutput(ctx, containerID, "/bin/cat", goResolverGuestProject+"/go.mod")
	if commandFailure.cause != nil {
		return nil, commandFailure.cause
	}
	if artifactgomodule.ValidateProjectMod(selectedMod) != nil {
		return nil, errors.New("go resolver selected module control invalid")
	}
	phase = "SELECTED_SUM"
	selectedSum, commandFailure = r.boundedOutput(ctx, containerID, "/bin/cat", goResolverGuestProject+"/go.sum")
	if commandFailure.cause != nil {
		return nil, commandFailure.cause
	}
	if (arguments[0] == "get" && len(selectedSum) == 0) || validateGoSelectedControls(selectedMod, selectedSum) != nil {
		return nil, errors.New("go resolver selected checksum control invalid")
	}
	return output, nil
}

func validGoResolverCommand(arguments []string) bool {
	if len(arguments) == 3 && arguments[0] == "get" && arguments[1] == "-u" {
		for _, selector := range arguments[2:] {
			return artifactgomodule.ValidateUpgradeSelector(selector) == nil
		}
	}
	if len(arguments) == 2 && arguments[0] == "get" {
		_, err := artifactgomodule.ParseReference(arguments[1])
		return err == nil
	}
	return strings.Join(arguments, "\x00") == "mod\x00download\x00-json\x00all" || strings.Join(arguments, "\x00") == "mod\x00graph" || strings.Join(arguments, "\x00") == "mod\x00tidy"
}

// Keep output private on failure. The caller renders only fixed codes and
// retains the underlying error for cancellation and exit-status checks.
func (r *IsolatedGoModuleRunner) boundedOutput(ctx context.Context, containerID string, command ...string) ([]byte, goResolverCommandFailure) {
	writer := &goResolverBoundedOutput{limit: goResolverOutputLimit}
	runner := r.runner.(interface {
		RunOutput(context.Context, io.Writer, string, ...string) error
	})
	err := runner.RunOutput(ctx, writer, "docker", boundaryExecArguments(containerID, boundaryLaunchMode, command...)...)
	failure := classifyGoResolverCommandFailure(ctx, err, writer.exceeded)
	if failure.cause != nil {
		return nil, failure
	}
	return append([]byte(nil), writer.Bytes()...), failure
}

func classifyGoResolverCommandFailure(ctx context.Context, err error, outputExceeded bool) goResolverCommandFailure {
	failure := goResolverCommandFailure{cause: err}
	if cause := ctx.Err(); cause != nil {
		failure.contextReason = pythonCommandErrorReason(cause)
		failure.cause = errors.Join(err, cause)
	}
	if outputExceeded {
		failure.cause = errors.Join(failure.cause, errGoResolverOutputLimit)
	}
	var admission directExecStreamAdmissionFailure
	if errors.As(err, &admission) {
		if admission.commandErr == nil && !outputExceeded {
			failure.reason = admission.phase
			return failure
		}
		failure.admission = admission.phase
		if admission.finishErr != nil {
			failure.admissionReason = pythonCommandErrorReason(admission.finishErr)
		}
		err = admission.commandErr
	}
	var exit *exec.ExitError
	switch {
	case outputExceeded:
		failure.reason = "OUTPUT_LIMIT"
	case errors.As(err, &exit):
		failure.reason = pythonCommandErrorReason(exit)
	case err != nil:
		failure.reason = pythonCommandErrorReason(err)
	}
	return failure
}

var errGoResolverOutputLimit = errors.New("go resolver output exceeds bound")

type goResolverBoundedOutput struct {
	buffer   bytes.Buffer
	limit    int
	exceeded bool
}

func (w *goResolverBoundedOutput) Bytes() []byte { return w.buffer.Bytes() }

func (w *goResolverBoundedOutput) Write(body []byte) (int, error) {
	if len(body) > w.limit-w.buffer.Len() {
		w.exceeded = true
		return 0, errGoResolverOutputLimit
	}
	return w.buffer.Write(body)
}

func goResolverCreateArguments(network string, hosts []string) []string {
	arguments := []string{"create", "--pull", "never", "--runtime", gVisorRuntimeName, "--network", network,
		"--read-only", "--cap-drop", "ALL", "--cap-add", "SETUID", "--cap-add", "SETGID", "--cap-add", "SETPCAP", "--security-opt", "no-new-privileges", "--pids-limit", "64", "--memory", "512m", "--cpus", "1",
		"--tmpfs", "/tmp:rw,noexec,nosuid,nodev,size=512m,uid=1000,gid=1000,mode=0700", "--tmpfs", boundaryHelperMount, "--workdir", "/tmp"}
	arguments = append(arguments, isolatedContainerEnvironmentArguments()...)
	environment, _ := artifactgomodule.ResolverEnvironmentForCache(goResolverGuestCache)
	environment = append(environment, "HOME=/tmp", "XDG_CONFIG_HOME=/tmp/.config", "GOPATH=/tmp/haa-go-path", "GOCACHE=/tmp/haa-go-build", "TMPDIR=/tmp", "GOROOT=/usr/local/go", "GODEBUG=netdns=go")
	for _, value := range environment {
		arguments = append(arguments, "--env", value)
	}
	arguments = append(arguments, hosts...)
	return append(arguments, PinnedGoRuntime().ImageReference, "/bin/sh", "-ceu", boundaryContainerCommand())
}

func storeGoResolverControls(workspace string, beforeMod, beforeSum, selectedMod, selectedSum []byte) error {
	if err := validateGoSelectedControls(selectedMod, selectedSum); err != nil {
		return err
	}
	currentControls, err := readGoFrozenControls(workspace)
	if err != nil {
		return errors.New("go resolver private controls changed")
	}
	currentMod, currentSum, err := goFrozenControlBodies(currentControls)
	if err != nil || !bytes.Equal(currentMod, beforeMod) || !bytes.Equal(currentSum, beforeSum) {
		return errors.New("go resolver private controls changed")
	}
	root, err := os.OpenRoot(workspace)
	if err != nil {
		return errors.New("go resolver private control root unavailable")
	}
	defer root.Close()
	for _, control := range []struct {
		name string
		body []byte
	}{{"go.mod", selectedMod}, {"go.sum", selectedSum}} {
		if len(control.body) > artifactgomodule.MaxProjectControlBytes {
			return errors.New("go resolver selected controls exceed bound")
		}
		info, err := root.Lstat(control.name)
		if err != nil || !info.Mode().IsRegular() {
			return errors.New("go resolver control identity changed")
		}
		file, err := root.OpenFile(control.name, os.O_WRONLY|syscall.O_NONBLOCK, 0)
		if err != nil {
			return errors.New("open go resolver private control")
		}
		opened, statErr := file.Stat()
		if statErr != nil || !opened.Mode().IsRegular() || !os.SameFile(info, opened) {
			_ = file.Close()
			return errors.New("go resolver control identity changed")
		}
		if err := file.Truncate(0); err != nil {
			_ = file.Close()
			return errors.New("truncate go resolver private control")
		}
		_, writeErr := file.Write(control.body)
		syncErr := file.Sync()
		closeErr := file.Close()
		if errors.Join(writeErr, syncErr, closeErr) != nil {
			return errors.New("write go resolver private control")
		}
	}
	return nil
}

func validateGoSelectedControls(mod, sum []byte) error {
	if artifactgomodule.ValidateProjectMod(mod) != nil || len(sum) > artifactgomodule.MaxProjectControlBytes {
		return errors.New("go resolver selected controls exceed bounds or are invalid")
	}
	if len(sum) == 0 {
		free, err := artifactgomodule.ProjectDependencyFree(mod)
		if err != nil || !free {
			return errors.New("nonempty Go project requires selected checksum controls")
		}
	}
	return nil
}

func goResolverNetworkArguments(byName map[string][]netip.Addr) ([]netip.Addr, []string, error) {
	if len(byName) != 2 {
		return nil, nil, errors.New("go resolver endpoint set invalid")
	}
	var addresses []netip.Addr
	var arguments []string
	seen := map[netip.Addr]bool{}
	for _, name := range []string{"proxy.golang.org", "sum.golang.org"} {
		values := append([]netip.Addr(nil), byName[name]...)
		if len(values) == 0 {
			return nil, nil, errors.New("go resolver endpoint missing")
		}
		sort.Slice(values, func(i, j int) bool { return values[i].Less(values[j]) })
		for i, address := range values {
			if !address.IsValid() || !address.Is4() || address.IsPrivate() || address.IsLoopback() || address.IsMulticast() || address.IsUnspecified() || (i > 0 && values[i-1] == address) {
				return nil, nil, errors.New("go resolver endpoint unsafe")
			}
			arguments = append(arguments, "--add-host", name+":"+address.String())
			if !seen[address] {
				addresses = append(addresses, address)
				seen[address] = true
			}
		}
	}
	if err := validateResolverEndpoints(addresses); err != nil {
		return nil, nil, err
	}
	return addresses, arguments, nil
}

type goNamedEndpointResolver struct{}

func (goNamedEndpointResolver) Resolve(ctx context.Context, names []string) (map[string][]netip.Addr, error) {
	if ctx == nil || len(names) != 2 || names[0] != "proxy.golang.org" || names[1] != "sum.golang.org" {
		return nil, errors.New("go resolver endpoint names invalid")
	}
	result := make(map[string][]netip.Addr, 2)
	for _, name := range names {
		addresses, err := net.DefaultResolver.LookupNetIP(ctx, "ip4", name)
		if err != nil {
			return nil, errors.New("go resolver endpoint lookup failed")
		}
		result[name] = addresses
	}
	return result, nil
}
