package sandbox

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	artifactpypi "github.com/rahoney/heliopause/internal/artifact/pypi"
	"github.com/rahoney/heliopause/internal/core/domain"
)

func TestPythonPhaseStartupRecordsFailedVolumeCheck(t *testing.T) {
	var diagnostics bytes.Buffer
	observer := &SharedObserver{diagnostic: &diagnostics}
	tx := &pythonTransactionExecutor{
		backend:  &PythonDynamicBackend{runner: &recordingRunner{}},
		observer: observer,
	}
	phase, err := tx.startPhase(context.Background(), phaseObservation, 2)
	if phase != nil || err == nil || err.Error() != "python transaction volume is unavailable" {
		t.Fatalf("failed setup changed outcome: %+v %v", phase, err)
	}
	tx.writePhaseSetupFailure()
	if !strings.Contains(diagnostics.String(), "phase=observation ordinal=2 stage=volume_verify reason=COMMAND_ERROR") {
		t.Fatalf("missing setup diagnostic: %q", diagnostics.String())
	}
}

func TestBoundaryReadinessKeepsAuthorityCause(t *testing.T) {
	ctx := context.Background()
	secret := "private command output"
	runner := &recordingRunner{errors: []error{errors.Join(errObserverAuthorityAmbiguous, errors.New(secret))}}
	err := awaitBoundaryHelper(ctx, runner, strings.Repeat("a", 64))
	if err == nil || err.Error() != "sandbox boundary helper is unavailable" || pythonCommandErrorReason(err) != "OBSERVER_AUTHORITY_AMBIGUOUS" ||
		errors.Is(err, errObserverAuthorityAmbiguous) {
		t.Fatalf("readiness dropped the authority cause or exposed command output: %v", err)
	}
	if len(runner.calls) != 1 {
		t.Fatalf("retried an ambiguous readiness operation: %d calls", len(runner.calls))
	}
}

func TestPythonReadinessIdentifiesSharedMountFault(t *testing.T) {
	var diagnostics bytes.Buffer
	origin := strings.Repeat("a", 64)
	starting := strings.Repeat("b", 64)
	observer := &SharedObserver{
		fault:      observerFault{reason: "STREAM_FAULT", site: "DROPPED_COUNT", stream: origin},
		diagnostic: &diagnostics,
	}
	runner := &recordingRunner{}
	stage, err := pythonPhaseReadinessFailure(context.Background(), runner, observer, starting, false, nil)
	if stage != "mount_anchors" || err == nil || len(runner.calls) != 1 {
		t.Fatalf("setup lost its first failure or continued past it: stage=%s cause=%v calls=%v", stage, err, runner.calls)
	}
	tx := &pythonTransactionExecutor{observer: observer}
	tx.retainPhaseSetupFailure(phaseObservation, 2, stage, err)
	tx.retainPhaseSetupFailure(phaseAnchor, 1, "transition_end", context.DeadlineExceeded)
	tx.writePhaseSetupFailure()
	want := "python_phase_setup_failure phase=observation ordinal=2 stage=mount_anchors reason=STREAM_FAULT fault_site=DROPPED_COUNT fault_stream=" + origin + "\n"
	if got := diagnostics.String(); got != want {
		t.Fatalf("setup diagnostic = %q, want %q", got, want)
	}
}

type terminationDiagnosticClient struct {
	lease ObservationResourceLease
	err   error
}

func (c terminationDiagnosticClient) Create(context.Context, string, string) (ObservationResourceLease, error) {
	return c.lease, c.err
}
func (c terminationDiagnosticClient) Register(context.Context, string, string, string) (ObservationResourceLease, error) {
	return c.lease, c.err
}
func (c terminationDiagnosticClient) Read(context.Context, string) (ObservationResourceLease, error) {
	return c.lease, c.err
}
func (c terminationDiagnosticClient) Terminate(context.Context, string, string) (ObservationResourceLease, error) {
	return c.lease, c.err
}
func (c terminationDiagnosticClient) Close(context.Context, string) (ObservationResourceLease, error) {
	return c.lease, c.err
}

type terminationDiagnosticTrace struct{ err error }

type timedAccountingClient struct {
	terminationDiagnosticClient
	delay        time.Duration
	readReturned chan struct{}
}

func (c timedAccountingClient) Read(context.Context, string) (ObservationResourceLease, error) {
	time.Sleep(c.delay)
	close(c.readReturned)
	return c.lease, c.err
}

func TestPythonCPUSampleDoesNotUseTransportTimingForAuthorization(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		now := time.Now()
		ledger, err := newObservationTransaction(testObservationPolicy(now), nil, now)
		if err != nil {
			t.Fatal(err)
		}
		if err := ledger.sampleCPU(100, now); err != nil {
			t.Fatal(err)
		}
		client := terminationDiagnosticClient{lease: ObservationResourceLease{UsageUsec: 101, ReadTiming: ObservationResourceReadTiming{StartedUnixNS: -1, IdentityNS: -1, ResponseNS: 1 << 62, TotalNS: 1 << 62}}}
		watch := observationCPUWatch{client: client, transaction: "transaction", ledger: ledger}
		if err := watch.sampleAccountingLocked(context.Background(), false, false); err != nil || ledger.failed || ledger.usageUsec != 101 {
			t.Fatal("diagnostic changed valid accounting", err)
		}
	})
}

func TestPythonCPUWatchLateTimingPreservesFirstFailure(t *testing.T) {
	for _, test := range []struct {
		name             string
		beforeRead, read time.Duration
	}{
		{"resource read", 500 * time.Millisecond, 700 * time.Millisecond},
		{"controller delay", 1200 * time.Millisecond, 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				now := time.Now()
				policy := testObservationPolicy(now)
				policy.pollInterval = time.Second
				ledger, err := newObservationTransaction(policy, nil, now)
				if err != nil {
					t.Fatal(err)
				}
				if err := ledger.sampleCPU(100, now); err != nil {
					t.Fatal(err)
				}
				client := timedAccountingClient{terminationDiagnosticClient: terminationDiagnosticClient{lease: ObservationResourceLease{UsageUsec: 101, ReadTiming: ObservationResourceReadTiming{StartedUnixNS: 12345, ResponseNS: 589410876, TotalNS: 589500000}}}, delay: test.read, readReturned: make(chan struct{})}
				watch := &observationCPUWatch{client: client, transaction: "transaction", ledger: ledger}
				time.Sleep(test.beforeRead)
				err = watch.sampleAccountingLocked(context.Background(), false, false)
				if err == nil || !ledger.failed || ledger.usageUsec != 100 || !ledger.lastSample.Equal(now) {
					t.Fatalf("late sample changed authority: err=%v failed=%t usage=%d", err, ledger.failed, ledger.usageUsec)
				}
				for _, operand := range []string{
					"failed_before=false", "poll_ns=1000000000",
					fmt.Sprintf("read_ns=%d", test.read.Nanoseconds()),
					"ledger_lock_ns=0",
					"transport_started_unix_ns=12345", "response_ns=589410876", "transport_total_ns=589500000",
					fmt.Sprintf("before_read_gap_ns=%d", test.beforeRead.Nanoseconds()),
				} {
					if !strings.Contains(err.Error(), operand) {
						t.Fatalf("missing trusted timing %s: %v", operand, err)
					}
				}
				if ledger.sampleCPU(101, time.Now()) == nil || ledger.finalize(101, time.Now()) == nil {
					t.Fatal("diagnostics repaired failed authorization")
				}
			})
		})
	}
}

type terminalPollingClient struct {
	terminationDiagnosticClient
	reads   atomic.Int32
	ready   chan struct{}
	release chan struct{}
	next    chan struct{}
	usage   uint64
	readErr error
}

// Keep a real periodic read pending when ordinary cleanup starts. Virtual time
// and channel barriers establish the order without scheduler-dependent sleeps.
func TestPythonCPUWatchStopPreservesPendingAccounting(t *testing.T) {
	for _, test := range []struct {
		name      string
		usage     uint64
		readErr   error
		wantFault bool
		timeout   bool
	}{
		{name: "valid pending read", usage: 101},
		{name: "missing pending read", usage: 101, readErr: errors.New("/private/resource payload credential=fixture"), wantFault: true},
		{name: "regressed pending read", usage: 99, wantFault: true},
		{name: "exhausted pending read", usage: 30_000_000, wantFault: true},
		{name: "expired pending read", usage: 101, wantFault: true, timeout: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				now := time.Now()
				policy := testObservationPolicy(now)
				policy.pollInterval = time.Second
				ledger, err := newObservationTransaction(policy, nil, now)
				if err != nil {
					t.Fatal(err)
				}
				client := &terminalPollingClient{ready: make(chan struct{}), release: make(chan struct{}), next: make(chan struct{}), usage: test.usage, readErr: test.readErr}
				ctx, cancel := context.WithCancel(context.Background())
				var aborted atomic.Int32
				watch, err := startObservationCPUWatch(ctx, client, "transaction", ledger, cancel, func(context.Context) error { aborted.Add(1); return nil })
				if err != nil {
					t.Fatal(err)
				}
				<-client.ready
				stopped := make(chan error, 1)
				go func() { stopped <- watch.stop() }()
				synctest.Wait()
				prematureCancel := ctx.Err() != nil
				if test.timeout {
					time.Sleep(2 * policy.pollInterval) // synctest virtual time only
				}
				close(client.release)
				err = <-stopped
				if prematureCancel || (err != nil) != test.wantFault || (aborted.Load() != 0) != test.wantFault {
					t.Fatalf("ordinary stop canceled pending accounting=%t err=%v aborts=%d", prematureCancel, err, aborted.Load())
				}
				if ctx.Err() == nil {
					t.Fatal("stopped watch left request active")
				}
				if test.readErr != nil && strings.Contains(err.Error(), test.readErr.Error()) {
					t.Fatal("untrusted resource text escaped diagnostics", err)
				}
				if err := watch.stop(); (err != nil) != test.wantFault {
					t.Fatal("repeated stop changed result", err)
				}
			})
		})
	}
}

func (c *terminalPollingClient) Read(ctx context.Context, _ string) (ObservationResourceLease, error) {
	switch c.reads.Add(1) {
	case 1:
		return ObservationResourceLease{UsageUsec: 100}, nil
	case 2:
		close(c.ready)
		select {
		case <-c.release:
		case <-ctx.Done():
			return ObservationResourceLease{}, ctx.Err()
		}
	case 3:
		close(c.next)
	}
	return ObservationResourceLease{UsageUsec: c.usage}, c.readErr
}

// Hold the trusted read across finishUnit, rather than relying on the ticker
// happening to race with the controller's return and deferred cleanup.
func TestPythonTerminalFailurePollingPreservesOutcomeAndAccounting(t *testing.T) {
	for _, test := range []struct {
		name       string
		usage      uint64
		readErr    error
		wantFault  bool
		priorFault bool
		late       bool
	}{
		{name: "terminal outcome", usage: 1001},
		{name: "regressed counter", usage: 999, wantFault: true},
		{name: "missing counter", usage: 1001, readErr: errors.New("unavailable"), wantFault: true},
		{name: "exhausted reserve", usage: 30_000_000, wantFault: true},
		{name: "late counter", usage: 1001, wantFault: true, late: true},
		{name: "prior accounting failure", usage: 1001, wantFault: true, priorFault: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			now := time.Now()
			policy := testObservationPolicy(now)
			policy.pollInterval = time.Second
			ledger, err := newObservationTransaction(policy, []observationUnit{{id: "a", kind: observationDirectImport, candidate: "example"}}, now)
			if err != nil {
				t.Fatal(err)
			}
			ledger.preparationOK, ledger.anchorAlive = true, true
			client := &terminalPollingClient{ready: make(chan struct{}), release: make(chan struct{}), next: make(chan struct{}), usage: test.usage, readErr: test.readErr}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			var aborted atomic.Int32
			watch, err := startObservationCPUWatch(ctx, client, "transaction", ledger, cancel, func(context.Context) error { aborted.Add(1); return nil })
			if err != nil {
				t.Fatal(err)
			}
			defer watch.stop()
			container := strings.Repeat("a", 64)
			if err := ledger.beginUnit("a", container, time.Now()); err != nil {
				t.Fatal(err)
			}
			select {
			case <-client.ready:
			case <-time.After(5 * time.Second):
				t.Fatal("trusted poll did not reach barrier")
			}
			finalUsage := uint64(1000)
			wantCause := "nonqualifying external outcome"
			if test.priorFault {
				finalUsage, wantCause = 99, "CPU accounting"
			}
			outcomeErr := ledger.finishUnit(externalUnitEvidence{unitID: "a", containerID: container, terminalOutcome: observationNonzeroExit, observerComplete: true, containerGone: true, cgroupDrained: true, closureUnchanged: true, cumulativeCPUUsec: finalUsage}, time.Now())
			if outcomeErr == nil || !strings.Contains(outcomeErr.Error(), wantCause) {
				t.Fatalf("terminal outcome: %v", outcomeErr)
			}
			if test.late {
				ledger.mu.Lock()
				ledger.lastSample = time.Now().Add(-2 * policy.pollInterval)
				ledger.mu.Unlock()
			}
			close(client.release)
			if test.wantFault {
				select {
				case <-watch.done:
				case <-time.After(5 * time.Second):
					t.Fatal("invalid accounting did not stop runtime")
				}
				if err := watch.stop(); err == nil || aborted.Load() != 1 {
					t.Fatalf("accounting fault lost: err=%v aborts=%d", err, aborted.Load())
				}
			} else {
				select {
				case <-client.next:
				case <-watch.done:
					t.Fatalf("terminal outcome became a polling fault: %v", watch.stop())
				case <-time.After(5 * time.Second):
					t.Fatal("termination accounting did not continue")
				}
				if err := watch.stop(); err != nil || aborted.Load() != 0 {
					t.Fatalf("invented accounting failure: err=%v aborts=%d", err, aborted.Load())
				}
			}
			if err := ledger.beginUnit("a", container, time.Now()); err == nil {
				t.Fatal("failed unit admitted again")
			}
			if err := ledger.finalize(1001, time.Now()); err == nil {
				t.Fatal("failed unit gained completion")
			}
		})
	}
}

func (r terminationDiagnosticTrace) Next(context.Context) (TraceRecord, error) {
	return TraceRecord{}, r.err
}

func TestPythonTerminationDiagnosticAllRootPolicies(t *testing.T) {
	for _, name := range []string{"cpu", "cu126", "cu130", "cu132"} {
		t.Run(name, func(t *testing.T) {
			root, _ := artifactpypi.PyTorchProfile(name)
			ctx, err := artifactpypi.ContextWithResourcePolicy(context.Background(), root)
			if err != nil {
				t.Fatal(err)
			}
			profile, err := pythonDynamicObserverProfile(artifactpypi.RootSourceProfileNameFromContext(ctx))
			if err != nil {
				t.Fatal(err)
			}
			policy := artifactpypi.ResourcePolicyFromContext(ctx)
			for _, test := range []struct {
				name   string
				helper error
				trace  error
				parent string
				want   string
			}{
				{"complete", nil, io.EOF, "parent", ""},
				{"helper", context.DeadlineExceeded, io.EOF, "parent", "helper=DEADLINE_EXCEEDED"},
				{"trace fault", nil, observerFault{reason: "EVENT_LIMIT"}, "parent", "reason=EVENT_LIMIT"},
				{"incomplete trace", nil, context.DeadlineExceeded, "parent", "session_complete=false"},
				{"parent", nil, io.EOF, "substitute", "parent_match=false"},
			} {
				t.Run(test.name, func(t *testing.T) {
					id := strings.Repeat("a", 64)
					executor := &pythonTransactionExecutor{profile: profile, policy: policy, transaction: "sbx_aaaaaaaaaaaaaaaaaaaaaaaaaa", started: time.Now(), requestCtx: ctx,
						lease: ObservationResourceLease{CgroupParent: "parent"}, resources: terminationDiagnosticClient{lease: ObservationResourceLease{CgroupParent: test.parent}, err: test.helper},
						runtimes: map[string]*pythonPhaseRuntime{id: {id: id, phase: phaseObservation, registered: true, trace: terminationDiagnosticTrace{err: test.trace}}}}
					err := executor.terminatePhase(id)
					if test.want == "" {
						if err != nil || len(executor.runtimes) != 0 {
							t.Fatalf("complete: %v", err)
						}
						return
					}
					if err == nil || !strings.Contains(err.Error(), test.want) || !strings.Contains(err.Error(), "profile="+profile) || len(executor.runtimes) != 1 {
						t.Fatalf("diagnostic/lifecycle lost: %v", err)
					}
				})
			}
		})
	}
}

func TestPythonCleanupPreservesPrimaryIncompleteResult(t *testing.T) {
	session, _ := domain.ParseSandboxSessionID("sbx_aaaaaaaaaaaaaaaaaaaaaaaaaa")
	for _, primary := range []string{"M5_PYPI_DYNAMIC_INSTALL_FAILED", "M5_PYPI_DYNAMIC_OBSERVATION_INCOMPLETE", ""} {
		var result domain.SandboxResult
		if primary == "" {
			result, _ = domain.NewSandboxResult(session, domain.SandboxCompleted, "", nil)
		} else {
			result, _ = pythonIncomplete(session, primary)
		}
		first := errors.New("first trusted failure")
		cleanup := errors.New("independent cleanup failure")
		actual, err := pythonCleanupFailure(session, result, first, cleanup)
		code, _ := actual.LimitationCode()
		want := primary
		if want == "" {
			want = "M5_PYPI_DYNAMIC_CLEANUP_FAILED"
		}
		if code != want || actual.Status() != domain.SandboxIncomplete || !errors.Is(err, first) || !errors.Is(err, cleanup) {
			t.Fatalf("primary=%s result=%s err=%v", primary, code, err)
		}
	}
	t.Run("unknown-descendants-and-termination-failure", func(t *testing.T) {
		withAdmissionControl(t, func(listener *net.UnixConn, request admissionRequest) {
			switch request.Op {
			case "profile":
				_, _ = listener.Write(profileACK(request))
			case "processes":
				body, _ := json.Marshal(map[string]string{"op": "ack", "ack_op": "processes", "status": "unknown", "container_id": request.ContainerID, "session_generation": request.Generation})
				_, _ = listener.Write(body)
			}
		})
		id := strings.Repeat("a", 64)
		registerAdmissionSession(t, id)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		drainErr := awaitObservedProcessDrain(ctx, id)
		if drainErr == nil {
			t.Fatal("unknown descendants accepted")
		}
		helperErr := errors.New("independent unit termination failure")
		policy := artifactpypi.ResourcePolicyFromContext(ctx)
		tx := &pythonTransactionExecutor{profile: "pypi-wheel", policy: policy, transaction: session.String(), started: time.Now(), requestCtx: ctx,
			lease: ObservationResourceLease{CgroupParent: "parent"}, resources: terminationDiagnosticClient{lease: ObservationResourceLease{CgroupParent: "parent"}, err: helperErr},
			runtimes: map[string]*pythonPhaseRuntime{id: {id: id, phase: phaseObservation, registered: true, trace: terminationDiagnosticTrace{err: io.EOF}}}}
		terminationErr := tx.terminatePhase(id)
		if terminationErr == nil || !strings.Contains(terminationErr.Error(), "helper=RESOURCE_ERROR") {
			t.Fatal("termination failure lost", terminationErr)
		}
		failed, first := pythonIncomplete(session, "M5_PYPI_DYNAMIC_OBSERVATION_INCOMPLETE")
		actual, err := pythonCleanupFailure(session, failed, errors.Join(first, tx.diagnostic("unit-descendants", drainErr)), tx.diagnostic("unit-termination", terminationErr))
		code, _ := actual.LimitationCode()
		if actual.Status() != domain.SandboxIncomplete || code != "M5_PYPI_DYNAMIC_OBSERVATION_INCOMPLETE" || !errors.Is(err, drainErr) || !errors.Is(err, terminationErr) || !strings.Contains(err.Error(), "stage=unit-descendants") || !strings.Contains(err.Error(), "stage=unit-termination") {
			t.Fatal("first descendant failure or independent cleanup failure lost", err)
		}
	})
}

func TestPythonResourceDiagnosticRedactsTransportPayload(t *testing.T) {
	if pythonResourceErrorReason(errors.New("/host/private/path credential=secret")) != "RESOURCE_ERROR" {
		t.Fatal("transport payload exposed")
	}
}

func TestPythonCommandDiagnosticOnlyFixedReasons(t *testing.T) {
	for _, c := range []struct {
		err  error
		want string
	}{
		{context.DeadlineExceeded, "DEADLINE_EXCEEDED"},
		{observerFault{reason: "LIFECYCLE_ERROR"}, "LIFECYCLE_ERROR"},
		{observerFault{reason: "HELPER_CRASHED"}, "HELPER_CRASHED"},
		{observerFault{reason: "HELPER_FAIL_STOP"}, "HELPER_FAIL_STOP"},
		{observerFault{reason: "ATTRIBUTION_FAILURE"}, "ATTRIBUTION_FAILURE"},
		{errors.New("credential secret"), "COMMAND_ERROR"},
		{errors.New("/host/private"), "COMMAND_ERROR"},
		{observerFault{reason: "SECRET"}, "COMMAND_ERROR"},
	} {
		if got := pythonCommandErrorReason(c.err); got != c.want {
			t.Fatalf("got %s want %s", got, c.want)
		}
	}
}

func TestPythonProfileRegistrationRetainsLatchedObserverFault(t *testing.T) {
	const container = "0123456789abcdef"
	first := observerFault{reason: "STREAM_FAULT", site: "DROPPED_COUNT", stream: container}
	observer := &SharedObserver{fault: first, closing: true}
	budget := &observationTraceLedger{maxEvents: uint64(defaultTraceBudget.events), maxBytes: defaultTraceBudget.bytes}
	_, wheelErr := observer.StartPythonClosureProfileWithBudget(context.Background(), container, "pypi-wheel", pythonClosureObservation, budget)
	_, pipxErr := observer.StartPipxRuntimeProfileWithBudget(context.Background(), container, pythonClosureObservation, budget)
	for _, err := range []error{wheelErr, pipxErr} {
		var fault observerFault
		if !errors.As(err, &fault) || fault.reason != first.reason || fault.site != first.site || fault.stream != first.stream {
			t.Fatalf("profile registration lost the first observer error: %#v", err)
		}
	}
}

type onceFaultTrace struct{ reads int }

func (r *onceFaultTrace) Next(context.Context) (TraceRecord, error) {
	r.reads++
	if r.reads == 1 {
		return TraceRecord{Kind: "process-exec-expected", Bytes: 17}, nil
	}
	return TraceRecord{}, observerFault{reason: "STREAM_FAULT", site: "OPEN_RESULT"}
}
func TestPythonFailedPhaseEvidenceIsConsumedOnce(t *testing.T) {
	reader := &onceFaultTrace{}
	id := strings.Repeat("a", 64)
	tx := &pythonTransactionExecutor{started: time.Now(), resources: terminationDiagnosticClient{lease: ObservationResourceLease{CgroupParent: "parent"}}, lease: ObservationResourceLease{CgroupParent: "parent"}, runtimes: map[string]*pythonPhaseRuntime{id: {id: id, phase: phaseObservation, registered: true, trace: reader}}}
	for i := 0; i < 2; i++ {
		err := tx.terminatePhase(id)
		if err == nil || !strings.Contains(err.Error(), "events=1 bytes=17") || !strings.Contains(err.Error(), "fault_site=OPEN_RESULT") {
			t.Fatalf("attempt=%d err=%v", i, err)
		}
	}
	if reader.reads != 2 || len(tx.runtimes) != 1 {
		t.Fatalf("failed stream reconsumed or marked complete: reads=%d runtimes=%d", reader.reads, len(tx.runtimes))
	}
}
func TestObserverFaultSiteEnvelopeBoundaries(t *testing.T) {
	for _, test := range []struct {
		kind, site string
		valid      bool
	}{{"stream-fault", "OPEN_RESULT", true}, {"stream-fault", "OPEN_RESULT_CLASSIFICATION_PROCESS_NAME", true}, {"stream-fault", "/private/secret", false}, {"stream-end", "OPEN_RESULT", false}, {"stream-fault", "", true}} {
		payload := []byte(`{"container_id":"` + strings.Repeat("a", 64) + `","kind":"` + test.kind + `","reason":"STREAM_FAULT","fault_site":"` + test.site + `"}`)
		_, err := decodeHelperRecord(payload)
		if (err == nil) != test.valid {
			t.Fatalf("%+v err=%v", test, err)
		}
	}
}

type accountingFaultDrainClient struct {
	terminationDiagnosticClient
	terminated int
}

func (c *accountingFaultDrainClient) Read(context.Context, string) (ObservationResourceLease, error) {
	return ObservationResourceLease{}, errors.New("accounting unavailable")
}
func (c *accountingFaultDrainClient) Terminate(context.Context, string, string) (ObservationResourceLease, error) {
	c.terminated++
	return c.lease, nil
}
func TestPythonAccountingFailureStillDrainsExactPhase(t *testing.T) {
	for _, name := range []string{"cpu", "cu126", "cu130", "cu132"} {
		t.Run(name, func(t *testing.T) {
			root, _ := artifactpypi.PyTorchProfile(name)
			policy := root.ResourcePolicy()
			obsPolicy, err := observationPolicyForPython(policy, "profile", 1, time.Now())
			if err != nil {
				t.Fatal(err)
			}
			client := &accountingFaultDrainClient{terminationDiagnosticClient: terminationDiagnosticClient{lease: ObservationResourceLease{CgroupParent: "parent"}}}
			id := strings.Repeat("a", 64)
			tx := &pythonTransactionExecutor{resources: client, lease: client.lease, runtimes: map[string]*pythonPhaseRuntime{id: {id: id, phase: phaseObservation, registered: true, trace: terminationDiagnosticTrace{err: io.EOF}}}, watch: &observationCPUWatch{client: client, ledger: &observationTransaction{policy: obsPolicy}}, started: time.Now()}
			err = tx.terminatePhase(id)
			if err == nil || !strings.Contains(err.Error(), "CPU counter is unavailable") || client.terminated != 1 || len(tx.runtimes) != 0 {
				t.Fatalf("accounting failure skipped drain or qualified: err=%v terminated=%d runtimes=%d", err, client.terminated, len(tx.runtimes))
			}
		})
	}
}

func TestPythonTerminationAccountingDoesNotRepairFailedUnit(t *testing.T) {
	for _, name := range []string{"cpu", "cu126", "cu130", "cu132"} {
		t.Run(name, func(t *testing.T) {
			root, _ := artifactpypi.PyTorchProfile(name)
			now := time.Now()
			policy, err := observationPolicyForPython(root.ResourcePolicy(), "profile", 1, now)
			if err != nil {
				t.Fatal(err)
			}
			for _, test := range []struct {
				name  string
				usage uint64
				at    time.Time
				valid bool
			}{{"nonqualifying unit", 11, now.Add(time.Millisecond), true},
				{"regressed counter", 9, now.Add(time.Millisecond), false},
				{"late counter", 11, now.Add(2 * policy.pollInterval), false},
				{"exhausted reserve", policy.cpuCeilingUsec, now.Add(time.Millisecond), false}} {
				t.Run(test.name, func(t *testing.T) {
					ledger, err := newObservationTransaction(policy, nil, now)
					if err != nil {
						t.Fatal(err)
					}
					if err := ledger.sampleCPU(10, now); err != nil {
						t.Fatal(err)
					}
					ledger.failed = true
					err = ledger.accountCPULocked(test.usage, test.at, true)
					if (err == nil) != test.valid || !ledger.failed {
						t.Fatalf("err=%v failed=%t", err, ledger.failed)
					}
					if ledger.sampleCPU(test.usage, test.at) == nil || ledger.finalize(test.usage, test.at) == nil {
						t.Fatal("termination sample restored qualification")
					}
				})
			}
			ledger, _ := newObservationTransaction(policy, nil, now)
			_ = ledger.sampleCPU(10, now)
			ledger.failed = true
			if err := ledger.accountCPUAfterTransition(11, now.Add(time.Millisecond), now.Add(2*time.Millisecond), true); err != nil || !ledger.failed {
				t.Fatalf("termination transition: %v", err)
			}
			if ledger.sampleCPUAfterTransition(12, now.Add(3*time.Millisecond), now.Add(4*time.Millisecond)) == nil {
				t.Fatal("ordinary transition repaired failed ledger")
			}
		})
	}
}

func TestObserverImageLocatorRemainsNonqualifyingDiagnostic(t *testing.T) {
	for _, test := range []struct {
		kind, site, value string
		valid             bool
	}{
		{"stream-fault", "OPEN_RESULT_CLASSIFICATION_IMAGE", "123", true},
		{"stream-fault", "OPEN_RESULT_CLASSIFICATION_IMAGE", "18446744073709551615", true},
		{"stream-fault", "OPEN_RESULT_CLASSIFICATION_IMAGE", "18446744073709551616", false},
		{"stream-fault", "OPEN_RESULT_CLASSIFICATION_IMAGE", "-1", false},
		{"stream-fault", "OPEN_RESULT_CLASSIFICATION_IMAGE", "\"secret\"", false},
		{"stream-fault", "OPEN_RESULT_CLASSIFICATION_PROC", "123", false},
		{"stream-end", "OPEN_RESULT_CLASSIFICATION_IMAGE", "123", false},
	} {
		payload := []byte(`{"container_id":"` + strings.Repeat("a", 64) + `","kind":"` + test.kind + `","reason":"STREAM_FAULT","fault_site":"` + test.site + `","fault_image_locator":` + test.value + `}`)
		_, err := decodeHelperRecord(payload)
		if (err == nil) != test.valid {
			t.Fatalf("%+v err=%v", test, err)
		}
	}
	_, limitation, diagnostic := collectTraceDiagnostic(context.Background(), terminationDiagnosticTrace{err: observerFault{reason: "STREAM_FAULT", site: "OPEN_RESULT_CLASSIFICATION_IMAGE", imageLocator: 123}})
	if limitation != "M3_DYNAMIC_OBSERVER_FAILED" || diagnostic.SessionComplete || !strings.Contains(diagnostic.String(), "image_locator_fnv1a64=000000000000007b") {
		t.Fatalf("locator gained authority or lost diagnostics: %s %+v", limitation, diagnostic)
	}
}

func TestArtifactCacheQueryDiagnosticDoesNotBecomeExpected(t *testing.T) {
	record := helperRecord{ContainerID: strings.Repeat("a", 64), Kind: "process-exec-unexpected", EventSource: "SENTRY_EXEC", ProcessClass: "OTHER", ClassificationReason: "ARTIFACT_LDCONFIG_QUERY", ParentRelation: "ARTIFACT_GROUP"}
	if !validAttribution(record) {
		t.Fatal("fixed diagnostic rejected")
	}
	record.Kind = "process-exec-expected"
	if validAttribution(record) {
		t.Fatal("diagnostic granted expected execution")
	}
	record.Kind = "trusted-control-network"
	if validAttribution(record) {
		t.Fatal("diagnostic granted CONTROL network")
	}
}
