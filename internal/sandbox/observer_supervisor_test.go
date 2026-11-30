package sandbox

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

func TestObserverSupervisorOwnsOneReceiverHelperAndEndpoints(t *testing.T) {
	paths := supervisorPaths(t)
	launcher := &fakeObserverLauncher{}
	supervisor, err := newObserverSupervisor(context.Background(), launcher.StartObserver, paths.remote, paths.output, paths.lock)
	if err != nil {
		t.Fatal(err)
	}
	if supervisor.Observer() == nil || launcher.starts != 1 {
		t.Fatalf("supervisor = %#v, starts=%d", supervisor, launcher.starts)
	}
	if _, err := os.Lstat(paths.remote); err != nil {
		t.Fatalf("remote endpoint missing: %v", err)
	}
	if info, err := os.Lstat(paths.output); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("output endpoint missing or not owner-only: %v", err)
	}
	if err := supervisor.Close(); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{paths.remote, paths.output, paths.lock} {
		if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("supervisor did not clean %q: %v", path, err)
		}
	}
}

func TestObserverSupervisorIgnoresInheritedUmask(t *testing.T) {
	const variable = "HELOX_TEST_OBSERVER_UMASK"
	if value := os.Getenv(variable); value != "" {
		mask, err := strconv.ParseUint(value, 8, 9)
		if err != nil {
			t.Fatal(err)
		}
		syscall.Umask(int(mask))
		TestObserverSupervisorOwnsOneReceiverHelperAndEndpoints(t)
		return
	}
	for _, value := range []string{"000", "002", "022", "077"} {
		t.Run(value, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			command := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestObserverSupervisorIgnoresInheritedUmask$")
			command.Env = append(os.Environ(), variable+"="+value)
			if output, err := command.CombinedOutput(); err != nil {
				t.Fatalf("umask %s: %v\n%s", value, err, output)
			}
		})
	}
}

func TestObserverSupervisorRefusesExistingOwnerWithoutRemovingIt(t *testing.T) {
	paths := supervisorPaths(t)
	firstLauncher := &fakeObserverLauncher{}
	first, err := newObserverSupervisor(context.Background(), firstLauncher.StartObserver, paths.remote, paths.output, paths.lock)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	secondLauncher := &fakeObserverLauncher{}
	if _, err := newObserverSupervisor(context.Background(), secondLauncher.StartObserver, paths.remote, paths.output, paths.lock); err == nil {
		t.Fatal("second supervisor acquired an owned endpoint")
	}
	for _, path := range []string{paths.remote, paths.output, paths.lock} {
		if _, err := os.Lstat(path); err != nil {
			t.Fatalf("second supervisor removed owned %q: %v", path, err)
		}
	}
}

func TestObserverSupervisorHelperDeathFaultsObservation(t *testing.T) {
	paths := supervisorPaths(t)
	launcher := &fakeObserverLauncher{}
	supervisor, err := newObserverSupervisor(context.Background(), launcher.StartObserver, paths.remote, paths.output, paths.lock)
	if err != nil {
		t.Fatal(err)
	}
	defer supervisor.Close()
	launcher.process.exit(errors.New("helper died"))
	deadline := time.After(time.Second)
	for {
		_, err := supervisor.Observer().Start(context.Background(), "0123456789abcdef")
		if err != nil {
			return
		}
		select {
		case <-deadline:
			t.Fatal("helper death did not fault observer")
		case <-time.After(time.Millisecond):
		}
	}
}

func TestObserverSupervisorFailStopUsesOwnedProcessAndPoisonsAllSessions(t *testing.T) {
	paths := supervisorPaths(t)
	launcher := &fakeObserverLauncher{}
	supervisor, err := newObserverSupervisor(context.Background(), launcher.StartObserver, paths.remote, paths.output, paths.lock)
	if err != nil {
		t.Fatal(err)
	}
	defer supervisor.Close()
	first := &observerSecuritySession{containerID: "0123456789abcdef", generation: strings.Repeat("a", 64)}
	second := &observerSecuritySession{containerID: "fedcba9876543210", generation: strings.Repeat("b", 64)}
	if !activateObserverSession(first) || !activateObserverSession(second) {
		t.Fatal("activate test security sessions")
	}
	supervisor.observer.mu.Lock()
	supervisor.observer.sessions[first.containerID] = first
	supervisor.observer.sessions[second.containerID] = second
	supervisor.observer.mu.Unlock()
	if err := supervisor.failStopHelper(context.Background()); err != nil {
		t.Fatalf("failStopHelper() error = %v", err)
	}
	select {
	case <-launcher.process.Done():
	default:
		t.Fatal("fail-stop returned before exact helper termination")
	}
	if activeObserverSession(first.containerID) != nil || activeObserverSession(second.containerID) != nil {
		t.Fatal("fail-stop retained observer security session")
	}
	if _, err := supervisor.Observer().Start(context.Background(), "0011223344556677"); err == nil {
		t.Fatal("fail-stopped observer accepted a new stream")
	}
}

func TestObserverSupervisorCloseWaitsForFailStopConfirmation(t *testing.T) {
	paths := supervisorPaths(t)
	launcher := &fakeObserverLauncher{}
	entered, finish := make(chan struct{}), make(chan struct{})
	var finishOnce sync.Once
	allowExit := func() { finishOnce.Do(func() { close(finish) }) }
	supervisor, err := newObserverSupervisor(context.Background(), func(ctx context.Context, remote, output string) (ObserverProcess, error) {
		process, err := launcher.StartObserver(ctx, remote, output)
		if err != nil {
			return nil, err
		}
		return &delayedObserverStop{process, entered, finish}, nil
	}, paths.remote, paths.output, paths.lock)
	if err != nil {
		t.Fatal(err)
	}
	defer supervisor.Close()
	defer allowExit()
	session := registerTeardownTestSession(t, "0123456789abcdef")
	attachTeardownTestSession(t, supervisor.observer, session)
	lease, err := acquireDirectExecLifecycle(context.Background(), session)
	if err != nil {
		t.Fatal(err)
	}
	defer lease.release()
	stopped := make(chan error, 1)
	go func() { stopped <- supervisor.failStopHelper(context.Background()) }()
	awaitTeardownTestSignal(t, entered, "helper stop request with a held direct-exec lease")
	assertTeardownRequested(t, session)
	closed := make(chan error, 1)
	go func() { closed <- supervisor.Close() }()
	select {
	case err := <-closed:
		t.Fatalf("Close returned before the helper exited: %v", err)
	case <-time.After(25 * time.Millisecond):
	}
	if _, err := os.Lstat(paths.lock); err != nil || !registeredExactObserverSession(session.containerID, session) {
		t.Fatalf("failed to retain ownership until helper exit: %v", err)
	}
	allowExit()
	if err := <-stopped; err != nil {
		t.Fatalf("fail-stop after exact helper exit: %v", err)
	}
	lease.release()
	if err := <-closed; err != nil || registeredExactObserverSession(session.containerID, session) {
		t.Fatalf("Close did not finish the stopped session: %v", err)
	}
	if _, err := os.Lstat(paths.lock); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("lock left after confirmed shutdown: %v", err)
	}
}

type delayedObserverStop struct {
	ObserverProcess
	entered chan<- struct{}
	finish  <-chan struct{}
}

func (p *delayedObserverStop) Stop(ctx context.Context) error {
	close(p.entered)
	<-p.finish
	return p.ObserverProcess.Stop(ctx)
}

func TestObserverSupervisorStartupFailureReleasesKnownOwnership(t *testing.T) {
	paths := supervisorPaths(t)
	_, err := newObserverSupervisor(context.Background(), failingObserverLauncher{}.StartObserver, paths.remote, paths.output, paths.lock)
	if err == nil {
		t.Fatal("supervisor accepted helper startup failure")
	}
	for _, path := range []string{paths.remote, paths.output, paths.lock} {
		if _, statErr := os.Lstat(path); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("startup failure left known endpoint %q: %v", path, statErr)
		}
	}
}

func TestObserverSupervisorRetainsLockWhenEndpointCleanupIdentityChanges(t *testing.T) {
	paths := supervisorPaths(t)
	launcher := &fakeObserverLauncher{}
	supervisor, err := newObserverSupervisor(context.Background(), launcher.StartObserver, paths.remote, paths.output, paths.lock)
	if err != nil {
		t.Fatal(err)
	}

	if err := os.Remove(paths.remote); err != nil {
		t.Fatalf("remove owned endpoint: %v", err)
	}
	replacement, err := net.ListenUnixgram("unixgram", &net.UnixAddr{Name: paths.remote, Net: "unixgram"})
	if err != nil {
		t.Fatalf("replace endpoint: %v", err)
	}
	defer replacement.Close()

	if err := supervisor.Close(); err == nil {
		t.Fatal("supervisor accepted endpoint cleanup identity change")
	}
	if _, err := os.Lstat(paths.lock); err != nil {
		t.Fatalf("supervisor released lock after uncertain cleanup: %v", err)
	}
}

type supervisorTestPaths struct{ remote, output, lock string }

func supervisorPaths(t *testing.T) supervisorTestPaths {
	t.Helper()
	var candidates []string
	if xdg := os.Getenv("XDG_RUNTIME_DIR"); xdg != "" {
		candidates = append(candidates, xdg)
	}
	candidates = append(candidates, filepath.Join("/run/user", strconv.Itoa(os.Getuid())))
	if cache, err := os.UserCacheDir(); err == nil && cache != "" {
		candidates = append(candidates, cache)
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		candidates = append(candidates, home)
	}
	candidates = append(candidates, ".")

	var directory string
	for _, base := range candidates {
		if base == "" {
			continue
		}
		if err := verifyObserverRuntimeDirectory(base); err != nil {
			continue
		}
		d, err := os.MkdirTemp(base, "obs-sup-")
		if err != nil {
			continue
		}
		if err := os.Chmod(d, 0o700); err != nil {
			_ = os.RemoveAll(d)
			continue
		}
		if verifyObserverRuntimeDirectory(d) == nil {
			directory = d
			break
		}
		_ = os.RemoveAll(d)
	}
	if directory == "" {
		t.Skip("host Unix socket path limit or runtime directory permissions leave no protected short test directory")
	}
	t.Cleanup(func() { _ = os.RemoveAll(directory) })
	directory, err := filepath.Abs(directory)
	if err != nil {
		t.Fatal(err)
	}
	if len(filepath.Join(directory, "output.sock")) >= 100 {
		t.Skip("host Unix socket path limit leaves no protected short test directory")
	}
	return supervisorTestPaths{
		remote: filepath.Join(directory, "remote.sock"),
		output: filepath.Join(directory, "output.sock"),
		lock:   filepath.Join(directory, "lock"),
	}
}

type fakeObserverLauncher struct {
	starts  int
	process *fakeObserverProcess
}

func (l *fakeObserverLauncher) StartObserver(_ context.Context, remote, _ string) (ObserverProcess, error) {
	l.starts++
	listener, err := net.ListenUnixgram("unixgram", &net.UnixAddr{Name: remote, Net: "unixgram"})
	if err != nil {
		return nil, err
	}
	_ = os.Chmod(remote, 0o700)
	l.process = &fakeObserverProcess{listener: listener, done: make(chan struct{})}
	return l.process, nil
}

type failingObserverLauncher struct{}

func (failingObserverLauncher) StartObserver(context.Context, string, string) (ObserverProcess, error) {
	return nil, errors.New("helper start failed")
}

type fakeObserverProcess struct {
	listener io.Closer
	done     chan struct{}
	err      error
	once     sync.Once
}

func (p *fakeObserverProcess) Done() <-chan struct{} { return p.done }
func (p *fakeObserverProcess) ExitError() error      { return p.err }
func (p *fakeObserverProcess) Stop(context.Context) error {
	p.exit(nil)
	return nil
}
func (p *fakeObserverProcess) exit(err error) {
	p.once.Do(func() {
		p.err = err
		_ = p.listener.Close()
		close(p.done)
	})
}
