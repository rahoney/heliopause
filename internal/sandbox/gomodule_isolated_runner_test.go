package sandbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	artifactgomodule "github.com/rahoney/heliopause/internal/artifact/gomodule"
)

type goResolverTestRunner struct {
	recordingRunner
	outputQueue      [][]byte
	outputError      error
	outputErrorAfter int
	controlError     error
}

func (r *goResolverTestRunner) RunInput(ctx context.Context, input io.Reader, binary string, arguments ...string) error {
	if err := r.recordingRunner.RunInput(ctx, input, binary, arguments...); err != nil {
		return err
	}
	if strings.HasSuffix(arguments[len(arguments)-1], "cat > "+goResolverGuestProject+"/go.sum") {
		return r.controlError
	}
	return nil
}

func (r *goResolverTestRunner) RunOutput(_ context.Context, writer io.Writer, binary string, arguments ...string) error {
	r.timeline = append(r.timeline, commandCall{binary: binary, arguments: append([]string(nil), arguments...)})
	if r.outputError != nil {
		if r.outputErrorAfter == 0 {
			return r.outputError
		}
		r.outputErrorAfter--
	}
	if len(r.outputQueue) == 0 {
		return errors.New("missing output fixture")
	}
	body := r.outputQueue[0]
	r.outputQueue = r.outputQueue[1:]
	_, err := writer.Write(body)
	return err
}

type goResolverTestEndpoints struct{}

func (goResolverTestEndpoints) Resolve(context.Context, []string) (map[string][]netip.Addr, error) {
	return map[string][]netip.Addr{"proxy.golang.org": {netip.MustParseAddr("1.1.1.1")}, "sum.golang.org": {netip.MustParseAddr("1.1.1.2")}}, nil
}
func availableGoProbe(context.Context) (GoCapability, error) {
	return GoCapability{Available: true, Runtime: PinnedGoRuntime()}, nil
}

func TestIsolatedGoResolverFailsClosedBeforeControlPublication(t *testing.T) {
	mod := []byte("module example.com/project\n\ngo 1.26\n")
	sum := []byte("example.com/existing v1.0.0 h1:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=\n")
	for _, test := range []struct {
		name               string
		traceError         error
		record             string
		outputFailurePhase string
		outputErrorAfter   int
		removeError        bool
		wantError          bool
	}{
		{"complete", nil, "filesystem-workspace-access", "", 0, false, false},
		{"observer incomplete", errors.New("unavailable"), "", "", 0, false, true},
		{"unexpected child", nil, "process-exec-unexpected", "", 0, false, true},
		{"outside filesystem", nil, "filesystem-outside-workspace", "", 0, false, true},
		{"honeytoken", nil, "honeytoken-access", "", 0, false, true},
		{"untrusted network", nil, "network-attempt", "", 0, false, true},
		{"toolchain query failure", nil, "", "TOOLCHAIN_QUERY", 0, false, true},
		{"command failure", nil, "", "COMMAND", 1, false, true},
		{"selected module failure", nil, "", "SELECTED_MOD", 2, false, true},
		{"selected checksum failure", nil, "", "SELECTED_SUM", 3, false, true},
		{"cleanup failure", nil, "", "", 0, true, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			workspace, cleanup, err := privateGoProjectWorkspace(mod, sum)
			if err != nil {
				t.Fatal(err)
			}
			defer cleanup()
			env, cleanupEnv, err := privateGoResolverEnvironment()
			if err != nil {
				t.Fatal(err)
			}
			defer cleanupEnv()
			runner := &goResolverTestRunner{recordingRunner: recordingRunner{responses: [][]byte{[]byte("0123456789abcdef"), []byte("172.30.0.0/24"), []byte("0123456789abcdef"), nil, nil}}, outputQueue: [][]byte{[]byte("go version go" + PinnedGoRuntime().GoVersion + " linux/amd64\n"), []byte("frozen output"), mod, sum}}
			if test.outputFailurePhase != "" {
				runner.outputError = errors.New("untrusted command diagnostic")
				runner.outputErrorAfter = test.outputErrorAfter
			}
			if test.removeError {
				runner.errors = []error{nil, nil, nil, nil, nil, errors.New("cleanup denied")}
			}
			trace := &traceReader{err: test.traceError}
			if test.traceError != nil {
				trace.errAfter = 0
			}
			if test.record != "" {
				trace.records = []TraceRecord{{Kind: test.record, Bytes: 1}}
			}
			service := &recordingResolverPolicyService{}
			isolated, err := newIsolatedGoModuleRunner(runner, goResolverTestEndpoints{}, &recordingObserver{reader: trace}, availableGoProbe, service)
			if err != nil {
				t.Fatal(err)
			}
			got, err := isolated.RunGo(context.Background(), workspace, env, "mod", "graph")
			if (err != nil) != test.wantError || (test.wantError && len(got) != 0) {
				t.Fatalf("output=%q error=%v", got, err)
			}
			if test.outputFailurePhase != "" && (!strings.Contains(err.Error(), "phase="+test.outputFailurePhase) ||
				!strings.Contains(err.Error(), "command_error=COMMAND_ERROR") || strings.Contains(err.Error(), "untrusted command diagnostic")) {
				t.Fatalf("safe error code missing or raw error leaked: %v", err)
			}
			if test.outputFailurePhase != "" && !errors.Is(goModuleRunnerFailure("go module graph failed", err), runner.outputError) {
				t.Errorf("native error lost at %s", test.outputFailurePhase)
			}
			if service.remove != 1 {
				t.Fatal("network cleanup omitted")
			}
			if test.wantError {
				currentMod, currentSum, err := readGoProjectControlFiles(workspace)
				if err != nil || string(currentMod) != string(mod) || string(currentSum) != string(sum) {
					t.Fatal("failed resolver published controls")
				}
			}
		})
	}
}

func TestIsolatedGoResolverRejectsAmbientCommandsAndEndpoints(t *testing.T) {
	for _, command := range [][]string{{"run", "."}, {"test", "./..."}, {"generate", "./..."}, {"install", "example.com/tool@v1.0.0"}, {"get", "-toolexec=evil"}, {"get", "example.com/private@latest"}, {"mod", "download", "-json", "all", "extra"}} {
		runner := &goResolverTestRunner{}
		isolated, _ := newIsolatedGoModuleRunner(runner, goResolverTestEndpoints{}, &recordingObserver{}, availableGoProbe, &recordingResolverPolicyService{})
		if _, err := isolated.RunGo(context.Background(), "/invalid", artifactgomodule.ResolverEnvironment(), command...); err == nil || len(runner.timeline) != 0 {
			t.Fatal("unsupported command crossed runtime boundary")
		}
	}
	for _, endpoints := range []map[string][]netip.Addr{
		{"proxy.golang.org": {netip.MustParseAddr("1.1.1.1")}},
		{"proxy.golang.org": {netip.MustParseAddr("127.0.0.1")}, "sum.golang.org": {netip.MustParseAddr("1.1.1.2")}},
		{"proxy.golang.org": {netip.MustParseAddr("1.1.1.1")}, "evil.example": {netip.MustParseAddr("1.1.1.2")}},
	} {
		if _, _, err := goResolverNetworkArguments(endpoints); err == nil {
			t.Fatal("unsafe network input accepted")
		}
	}
	w := &goResolverBoundedOutput{limit: 4}
	if _, err := w.Write([]byte("12345")); err == nil || !w.exceeded || len(w.Bytes()) != 0 {
		t.Fatal("excess output accepted")
	}
	arguments := strings.Join(goResolverCreateArguments("owned-network", nil), "\n")
	for _, unsafe := range []string{"--mount", "GOPROXY=direct", "GOVCS=*:all", "GOWORK=auto"} {
		if strings.Contains(arguments, unsafe) {
			t.Fatal("ambient runtime input inherited")
		}
	}
}

func TestIsolatedGoResolverEmptySumsRequireDependencyFreeDownload(t *testing.T) {
	for _, test := range []struct {
		name        string
		command     []string
		selectedMod string
		wantFailure bool
	}{
		{"download", []string{"mod", "download", "-json", "all"}, "module example.com/project\ngo 1.26\n", false},
		{"graph", []string{"mod", "graph"}, "module example.com/project\ngo 1.26\n", false},
		{"get", []string{"get", "example.com/module@v1.0.0"}, "module example.com/project\ngo 1.26\n", true},
		{"missing-required-sums", []string{"mod", "graph"}, "module example.com/project\ngo 1.26\nrequire example.com/module v1.0.0\n", true},
	} {
		t.Run(test.name, func(t *testing.T) {
			mod := []byte("module example.com/project\ngo 1.26\n")
			workspace, cleanup, err := privateGoProjectWorkspace(mod, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer cleanup()
			env, cleanupEnv, err := privateGoResolverEnvironment()
			if err != nil {
				t.Fatal(err)
			}
			defer cleanupEnv()
			runner := &goResolverTestRunner{recordingRunner: recordingRunner{responses: [][]byte{[]byte("0123456789abcdef"), []byte("172.30.0.0/24"), []byte("0123456789abcdef"), nil, nil}}, outputQueue: [][]byte{[]byte("go version go" + PinnedGoRuntime().GoVersion + " linux/amd64\n"), []byte("output"), []byte(test.selectedMod), nil}}
			isolated, err := newIsolatedGoModuleRunner(runner, goResolverTestEndpoints{}, &recordingObserver{reader: &traceReader{}}, availableGoProbe, &recordingResolverPolicyService{})
			if err != nil {
				t.Fatal(err)
			}
			output, err := isolated.RunGo(context.Background(), workspace, env, test.command...)
			if (err != nil) != test.wantFailure || (test.wantFailure && len(output) != 0) {
				t.Fatalf("empty sums output=%q error=%v", output, err)
			}
		})
	}
}

func TestGoObserverProfileRequiresRegisteredTopology(t *testing.T) {
	topology, ok := observerExpectedTopology(goResolverProfile)
	if !ok || !validObserverProfile(goResolverProfile) || len(topology) != 3 || !topology[0].ReadOnly || !topology[1].NoExec {
		t.Fatal("go profile topology and registration disagree")
	}
	for _, profile := range []string{"go", "go-build", "go-module-resolver-untrusted", "GO-MODULE-RESOLVER"} {
		if validObserverProfile(profile) {
			t.Fatal("artifact-selected profile admitted")
		}
	}
}

func TestGoModuleRunnerFailureRetainsOnlyTrustedDiagnostics(t *testing.T) {
	raw := errors.New("artifact-controlled stderr /private/secret")
	trusted := &isolatedGoResolverFailure{cause: raw, phase: "COMMAND", diagnostic: TraceDiagnostic{Reason: "EVENT_LIMIT", FaultSite: "EVENT_LIMIT", FaultBudget: FaultBudgetDiagnostic{Charged: 10000, Limit: 10000, Fcntl: 7379, Close: 2292, Other: 329}}}
	wrapped := goModuleRunnerFailure("private go module selection failed", trusted)
	if !strings.Contains(wrapped.Error(), "phase=COMMAND") || !strings.Contains(wrapped.Error(), "budget_charged=10000 budget_limit=10000") || strings.Contains(wrapped.Error(), "/private/secret") || !errors.Is(wrapped, raw) {
		t.Fatal("trusted first failure lost or raw diagnostic exposed")
	}
	untrusted := goModuleRunnerFailure("go module download failed", raw)
	if untrusted.Error() != "go module download failed" || errors.Is(untrusted, raw) {
		t.Fatal("Host/stub error acquired a trusted diagnostic channel")
	}
}

func TestIsolatedGoResolverRetainsControlInputFailure(t *testing.T) {
	mod := []byte("module example.com/project\n\ngo 1.26\n")
	workspace, cleanup, err := privateGoProjectWorkspace(mod, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	env, cleanupEnv, err := privateGoResolverEnvironment()
	if err != nil {
		t.Fatal(err)
	}
	defer cleanupEnv()
	const privateError = "private stdin diagnostics"
	runner := &goResolverTestRunner{
		recordingRunner: recordingRunner{responses: [][]byte{[]byte("0123456789abcdef"), []byte("172.30.0.0/24"), []byte("0123456789abcdef"), nil, nil}},
		outputQueue:     [][]byte{[]byte("go version go" + PinnedGoRuntime().GoVersion + " linux/amd64\n")},
		controlError:    errors.Join(context.DeadlineExceeded, errors.New(privateError)),
	}
	trace := &traceReader{err: observerFault{reason: "PROFILE_LOOKUP_FAILURE", site: "PROFILE_LOOKUP"}}
	policy := &recordingResolverPolicyService{}
	isolated, err := newIsolatedGoModuleRunner(runner, goResolverTestEndpoints{}, &recordingObserver{reader: trace}, availableGoProbe, policy)
	if err != nil {
		t.Fatal(err)
	}
	output, err := isolated.RunGo(context.Background(), workspace, env, "mod", "download", "-json", "all")
	controls, readErr := readGoFrozenControls(workspace)
	if readErr != nil {
		t.Fatal(readErr)
	}
	modAfter, sumAfter, readErr := goFrozenControlBodies(controls)
	if len(runner.inputCalls) != 3 || len(output) != 0 || policy.remove != 1 || readErr != nil || string(modAfter) != string(mod) || len(sumAfter) != 0 {
		t.Fatalf("failed input changed resolver output, controls, or cleanup: %v", err)
	}
	err = goModuleRunnerFailure("go module download failed", err)
	if !errors.Is(err, context.DeadlineExceeded) || strings.Contains(err.Error(), privateError) {
		t.Fatalf("original input error was lost or leaked: %v", err)
	}
	for _, field := range []string{"phase=CONTROLS", "input=go.sum", "command_error=DEADLINE_EXCEEDED", "control_elapsed_us=", "reason=PROFILE_LOOKUP_FAILURE"} {
		if !strings.Contains(err.Error(), field) {
			t.Fatalf("missing %s: %v", field, err)
		}
	}
	if strings.Contains(err.Error(), "control_remaining_us_at_start=") {
		t.Fatalf("reported a deadline for a context without one: %v", err)
	}
}

type goResolverControlClockRunner struct {
	goResolverTestRunner
	toolchainDelay  time.Duration
	failImmediately bool
}

func (r *goResolverControlClockRunner) RunOutput(ctx context.Context, out io.Writer, binary string, args ...string) error {
	if args[len(args)-1] == "version" {
		time.Sleep(r.toolchainDelay)
	}
	return r.goResolverTestRunner.RunOutput(ctx, out, binary, args...)
}

func (r *goResolverControlClockRunner) RunInput(ctx context.Context, in io.Reader, binary string, args ...string) error {
	if strings.HasSuffix(args[len(args)-1], "cat > "+goResolverGuestProject+"/go.sum") {
		if r.failImmediately {
			return errors.New("private input failure")
		}
		<-ctx.Done()
		return ctx.Err()
	}
	return r.goResolverTestRunner.RunInput(ctx, in, binary, args...)
}

const goResolverTestCleanupDelay = 350 * time.Millisecond

func (r *goResolverControlClockRunner) Output(ctx context.Context, binary string, args ...string) ([]byte, error) {
	if len(args) > 1 && args[0] == "rm" && args[1] == "--force" {
		time.Sleep(goResolverTestCleanupDelay)
	}
	return r.recordingRunner.Output(ctx, binary, args...)
}

func TestIsolatedGoResolverReportsFailedControlTimingBeforeCleanup(t *testing.T) {
	const deadline = 8 * time.Minute
	for _, tc := range []struct {
		name              string
		toolchainDelay    time.Duration
		failImmediately   bool
		wantElapsed       time.Duration
		deadlineAtVersion bool
	}{
		{name: "control consumes the deadline", wantElapsed: deadline},
		{name: "version returns success after the deadline", toolchainDelay: deadline + time.Nanosecond, deadlineAtVersion: true},
		{name: "toolchain consumes most of the deadline", toolchainDelay: deadline - time.Second, wantElapsed: time.Second},
		{name: "cleanup follows immediate control failure", failImmediately: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			workspace, cleanup, err := privateGoProjectWorkspace([]byte("module example.com/project\n\ngo 1.26\n"), nil)
			if err != nil {
				t.Fatal(err)
			}
			defer cleanup()
			env, cleanupEnv, err := privateGoResolverEnvironment()
			if err != nil {
				t.Fatal(err)
			}
			defer cleanupEnv()

			synctest.Test(t, func(t *testing.T) {
				runner := &goResolverControlClockRunner{
					goResolverTestRunner: goResolverTestRunner{
						recordingRunner: recordingRunner{responses: [][]byte{[]byte("0123456789abcdef"), []byte("172.30.0.0/24"), []byte("0123456789abcdef"), nil, nil}},
						outputQueue:     [][]byte{[]byte("go version go" + PinnedGoRuntime().GoVersion + " linux/amd64\n")},
					},
					toolchainDelay:  tc.toolchainDelay,
					failImmediately: tc.failImmediately,
				}
				trace := &traceReader{err: observerFault{reason: "PROFILE_LOOKUP_FAILURE", site: "PROFILE_LOOKUP"}}
				policy := &recordingResolverPolicyService{}
				isolated, err := newIsolatedGoModuleRunner(runner, goResolverTestEndpoints{}, &recordingObserver{reader: trace}, availableGoProbe, policy)
				if err != nil {
					t.Fatal(err)
				}
				start := time.Now()
				ctx, cancel := context.WithTimeout(context.Background(), deadline)
				defer cancel()
				out, err := isolated.RunGo(ctx, workspace, env, "mod", "download", "-json", "all")
				if err == nil || len(out) != 0 || policy.remove != 1 {
					t.Fatalf("output=%q error=%v network removals=%d", out, err, policy.remove)
				}
				wantTotal := tc.toolchainDelay + tc.wantElapsed + goResolverTestCleanupDelay
				if got := time.Since(start); got != wantTotal {
					t.Fatalf("elapsed with cleanup = %s, want %s", got, wantTotal)
				}
				report := goModuleRunnerFailure("go module download failed", err).Error()
				if tc.deadlineAtVersion {
					if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(report, "phase=TOOLCHAIN_QUERY command_context=DEADLINE_EXCEEDED") ||
						len(runner.inputCalls) != 1 || !strings.Contains(report, "reason=PROFILE_LOOKUP_FAILURE") {
						t.Fatalf("deadline at version return lost or attributed to next input: %v", err)
					}
					return
				}
				for _, field := range []string{
					"phase=CONTROLS input=go.sum",
					fmt.Sprintf("control_elapsed_us=%d ", tc.wantElapsed.Microseconds()),
					fmt.Sprintf("control_remaining_us_at_start=%d ", (deadline - tc.toolchainDelay).Microseconds()),
					"reason=PROFILE_LOOKUP_FAILURE",
				} {
					if !strings.Contains(report, field) {
						t.Errorf("missing %q in %q", field, report)
					}
				}
			})
		})
	}
}

type goResolverAdmissionTestRunner struct {
	goResolverTestRunner
	outputReturned atomic.Bool
	outputCalls    int
	downloadErr    error
}

func (*goResolverAdmissionTestRunner) RequiresDirectExecAdmission() {}

func (r *goResolverAdmissionTestRunner) RunOutput(ctx context.Context, out io.Writer, binary string, args ...string) error {
	r.outputCalls++
	err := r.goResolverTestRunner.RunOutput(ctx, out, binary, args...)
	if r.outputCalls == 2 && err == nil {
		r.outputReturned.Store(true)
		return r.downloadErr
	}
	return err
}

func TestGoResolverDistinguishesCommandAndAdmissionFailures(t *testing.T) {
	mod := []byte("module example.com/project\n\ngo 1.26\n")
	sum := []byte("example.com/existing v1.0.0 h1:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=\n")
	selectedMod := []byte("module example.com/project\n\ngo 1.27.0\n")
	const container = "0123456789abcdef"
	stream := strings.Repeat("a", 64)

	for _, test := range []struct {
		name, wantPhase, wantCommand, wantAdmission string
		failAdmission, failCommand                  bool
		wantCalls                                   int
	}{
		{"after_command", "CLEANUP", "", "", false, false, 4},
		{"during_confirmation", "COMMAND", "ADMISSION_CONFIRMATION", "", true, false, 2},
		{"command_and_finalization", "COMMAND", "EXIT_STATUS_37", "ADMISSION_FINALIZATION", true, true, 2},
	} {
		t.Run(test.name, func(t *testing.T) {
			runner := &goResolverAdmissionTestRunner{
				goResolverTestRunner: goResolverTestRunner{
					recordingRunner: recordingRunner{responses: [][]byte{[]byte(container), []byte("172.30.0.0/24"), []byte(container), nil, nil}},
					outputQueue:     [][]byte{[]byte("go version go" + PinnedGoRuntime().GoVersion + " linux/amd64\n"), []byte("controlled success"), selectedMod, sum},
				},
			}
			if test.failCommand {
				var exit *exec.ExitError
				runner.downloadErr = exec.Command("/bin/sh", "-c", "exit 37").Run()
				if !errors.As(runner.downloadErr, &exit) || exit.ExitCode() != 37 {
					t.Fatalf("missing native failure fixture: %v", runner.downloadErr)
				}
			}
			var statusFaulted, invalidations atomic.Int32
			withAdmissionControl(t, func(connection *net.UnixConn, request admissionRequest) {
				switch request.Op {
				case "profile":
					_, _ = connection.Write(profileACK(request))
				case "arm":
					_, _ = connection.Write(admissionACK(request, "armed"))
				case "status":
					status := "consumed"
					if test.failAdmission && runner.outputReturned.Load() {
						statusFaulted.Add(1)
						status = "fault"
					}
					_, _ = connection.Write(admissionACK(request, status))
				case "complete":
					_, _ = connection.Write(admissionACK(request, "completed"))
				case "invalidate":
					invalidations.Add(1)
					response, _ := json.Marshal(map[string]string{"op": "ack", "ack_op": "invalidate", "status": "invalidated", "container_id": request.ContainerID, "session_generation": request.Generation})
					_, _ = connection.Write(response)
				}
			})
			session := registerAdmissionSession(t, container)
			workspace, closeWorkspace, err := privateGoProjectWorkspace(mod, sum)
			if err != nil {
				t.Fatal(err)
			}
			defer closeWorkspace()
			env, closeEnv, err := privateGoResolverEnvironment()
			if err != nil {
				t.Fatal(err)
			}
			defer closeEnv()

			trace := &traceReader{errAfter: 1, err: observerFault{reason: "STREAM_FAULT", site: "DROPPED_COUNT", stream: stream},
				records: []TraceRecord{{Kind: "process-exec-expected", Bytes: 114}}}
			policy := &recordingResolverPolicyService{}
			resolver, err := newIsolatedGoModuleRunner(runner, goResolverTestEndpoints{}, &recordingObserver{reader: trace}, availableGoProbe, policy)
			if err != nil {
				t.Fatal(err)
			}
			output, err := resolver.RunGoProject(context.Background(), workspace, env, "mod", "download", "-json", "all")
			var failure *isolatedGoResolverFailure
			if !errors.As(err, &failure) || failure.phase != test.wantPhase || failure.diagnostic.FaultSite != "DROPPED_COUNT" || failure.diagnostic.FaultStream != stream || failure.diagnostic.SessionComplete {
				t.Fatalf("unexpected failure: %v", err)
			}
			for _, field := range []struct{ name, want string }{{" command_error=", test.wantCommand}, {" admission_error=", test.wantAdmission}} {
				_, tail, found := strings.Cut(err.Error(), field.name)
				code, _, _ := strings.Cut(tail, " ")
				if found != (field.want != "") || code != field.want {
					t.Fatalf("missing or misattributed error code %q: %v", field.name, err)
				}
			}
			if strings.Contains(err.Error(), " admission_reason=OBSERVER_AUTHORITY_AMBIGUOUS") != test.failCommand {
				t.Fatalf("independent admission cause lost or misattributed: %v", err)
			}
			if test.failCommand {
				wrapped := goModuleRunnerFailure("go module download failed", err)
				var exit *exec.ExitError
				if !errors.As(wrapped, &exit) || exit.ExitCode() != 37 || !errors.Is(wrapped, errObserverAuthorityAmbiguous) {
					t.Fatalf("native command or admission error lost: %v", wrapped)
				}
			}
			if strings.Contains(err.Error(), "controlled success") || strings.Contains(err.Error(), "exit status 37") {
				t.Fatalf("private output or command error leaked: %v", err)
			}
			currentMod, currentSum, readErr := readGoProjectControlFiles(workspace)
			if !runner.outputReturned.Load() || runner.outputCalls != test.wantCalls || len(output) != 0 || policy.remove != 1 ||
				readErr != nil || string(currentMod) != string(mod) || string(currentSum) != string(sum) {
				t.Fatalf("runner success or fail-closed controls differ: calls=%d output_bytes=%d policy_removals=%d read=%v", runner.outputCalls, len(output), policy.remove, readErr)
			}
			wantFaults := int32(0)
			if test.failAdmission {
				wantFaults = 1
			}
			if statusFaulted.Load() != wantFaults || invalidations.Load() != wantFaults || session.poisoned != test.failAdmission {
				t.Fatalf("unexpected observer state: faults=%d invalidations=%d poisoned=%t", statusFaulted.Load(), invalidations.Load(), session.poisoned)
			}
			t.Logf("docker_download_returned_success=%t admission_faults=%d invalidations=%d output_calls=%d withheld=true policy_removals=%d exposed=%q",
				!test.failCommand, statusFaulted.Load(), invalidations.Load(), runner.outputCalls, policy.remove, err)
		})
	}
}

func TestGoResolverKeepsCommandExitAfterCancellation(t *testing.T) {
	native := exec.Command("/bin/sh", "-c", "exit 37").Run()
	var exit *exec.ExitError
	if !errors.As(native, &exit) || exit.ExitCode() != 37 {
		t.Fatalf("expected exit 37, got %v", native)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"direct", native},
		{"joined", errors.Join(native, ctx.Err())},
		{"admission", directExecStreamAdmissionFailure{error: errors.Join(native, context.DeadlineExceeded), phase: "ADMISSION_FINALIZATION", commandErr: native, finishErr: context.DeadlineExceeded}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			failure := classifyGoResolverCommandFailure(ctx, tc.err, false)
			report := (&isolatedGoResolverFailure{commandFailure: failure}).Error()
			if !errors.Is(failure.cause, native) || !errors.Is(failure.cause, context.Canceled) {
				t.Fatalf("lost native exit or cancellation cause: %v", report)
			}
			if failure.reason != "EXIT_STATUS_37" || !strings.Contains(report, " command_context=CANCELED") {
				t.Fatalf("lost command result or cancellation: %s", report)
			}
		})
	}
}

type goResolverCancelRunner struct {
	goResolverTestRunner
	cancel context.CancelFunc
	at     string
}

func (r *goResolverCancelRunner) RunOutput(ctx context.Context, w io.Writer, bin string, args ...string) error {
	err := r.goResolverTestRunner.RunOutput(ctx, w, bin, args...)
	if args[len(args)-1] == r.at {
		r.cancel()
	}
	return err
}

func (r *goResolverCancelRunner) RunInput(ctx context.Context, in io.Reader, bin string, args ...string) error {
	err := r.goResolverTestRunner.RunInput(ctx, in, bin, args...)
	if strings.HasSuffix(args[len(args)-1], "/"+r.at) {
		r.cancel()
	}
	return err
}

func (r *goResolverCancelRunner) Output(ctx context.Context, bin string, args ...string) ([]byte, error) {
	out, err := r.recordingRunner.Output(ctx, bin, args...)
	if args[0] == "rm" && r.at == "cleanup" {
		r.cancel()
	}
	return out, err
}

func TestGoResolverCancellationStopsAtCompletionBoundary(t *testing.T) {
	const mod = "module example.com/project\n\ngo 1.26\n"
	const selected = "module example.com/project\n\ngo 1.27.0\n"
	for _, tc := range []struct {
		at, phase  string
		inputCalls int
	}{
		{"version", "TOOLCHAIN_QUERY", 1},
		{"go.mod", "CONTROLS input=go.mod", 2},
		{"graph", "COMMAND", 3},
		{"cleanup", "CLEANUP", 3},
	} {
		t.Run(tc.at, func(t *testing.T) {
			workspace, closeWorkspace, err := privateGoProjectWorkspace([]byte(mod), nil)
			if err != nil {
				t.Fatal(err)
			}
			defer closeWorkspace()
			env, closeEnv, err := privateGoResolverEnvironment()
			if err != nil {
				t.Fatal(err)
			}
			defer closeEnv()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			runner := &goResolverCancelRunner{
				goResolverTestRunner: goResolverTestRunner{
					recordingRunner: recordingRunner{responses: [][]byte{[]byte("0123456789abcdef"), []byte("172.30.0.0/24"), []byte("0123456789abcdef"), nil, nil}},
					outputQueue:     [][]byte{[]byte("go version go" + PinnedGoRuntime().GoVersion + " linux/amd64"), []byte("graph"), []byte(selected), nil},
				},
				cancel: cancel, at: tc.at,
			}
			policy := &recordingResolverPolicyService{}
			resolver, err := newIsolatedGoModuleRunner(runner, goResolverTestEndpoints{}, &recordingObserver{reader: &traceReader{}}, availableGoProbe, policy)
			if err != nil {
				t.Fatal(err)
			}
			out, err := resolver.RunGo(ctx, workspace, env, "mod", "graph")
			controls, readErr := readGoFrozenControls(workspace)
			if readErr != nil {
				t.Fatal(readErr)
			}
			got, sum, readErr := goFrozenControlBodies(controls)
			if !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "phase="+tc.phase) ||
				len(out) != 0 || len(runner.inputCalls) != tc.inputCalls || policy.remove != 1 ||
				readErr != nil || string(got) != mod || len(sum) != 0 {
				t.Fatalf("err=%v inputs=%d output_bytes=%d original_controls=%t removals=%d", err, len(runner.inputCalls), len(out), string(got) == mod, policy.remove)
			}
		})
	}
}

func TestSandboxBoundedStreamsUseTheirWriter(t *testing.T) {
	for _, stream := range []io.Writer{&goResolverBoundedOutput{limit: 16}, &boundedIntegrationOutput{remaining: 16}} {
		if _, ok := stream.(io.ReaderFrom); ok {
			t.Errorf("%T exposes a second stream ingestion method", stream)
		}
	}
}
