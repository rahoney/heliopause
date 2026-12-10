package bootstrap_test

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/rahoney/heliopause/internal/bootstrap"
	"github.com/rahoney/heliopause/internal/core/domain"
	"github.com/rahoney/heliopause/internal/evidence/local"
	"github.com/rahoney/heliopause/internal/hosttool"
	"github.com/rahoney/heliopause/internal/promotion"
	"github.com/rahoney/heliopause/internal/sandbox"
)

func TestLinuxGoDependencyFreeRetainedBuildObservationIntegration(t *testing.T) {
	goRetainedBuildObservationIntegration(t, "", "package main\nfunc main() {}\n")
}

func TestLinuxGoPublicRetainedBuildObservationIntegration(t *testing.T) {
	goRetainedBuildObservationIntegration(t, "github.com/spf13/pflag@v1.0.9", "package main\nimport \"github.com/spf13/pflag\"\nfunc main() { pflag.Parse() }\n")
}

func TestLinuxGoTransitiveRetainedBuildObservationIntegration(t *testing.T) {
	goRetainedBuildObservationIntegration(t, "google.golang.org/grpc@v1.76.0", "package main\nimport \"google.golang.org/grpc\"\nfunc main() { _ = grpc.NewServer() }\n")
}

func TestLinuxGoExplicitInvalidTestdataBuildIntegration(t *testing.T) {
	goRetainedBuildSelectionIntegration(t, "", "package main\nfunc main() {}\n", "./testdata", true, false)
}

func TestLinuxGoDependencyFreeRetainedOutputIntegration(t *testing.T) {
	goRetainedBuildSelectionIntegration(t, "", "package main\nfunc main() {}\n", "./...", false, true)
}

// This gate starts with actual CLI acquisition/verification/inspection/Policy
// and retained cache approval, then passes the guard's source/cache snapshots
// to the observed builder. It does not qualify output publication or build CLI.
func goRetainedBuildObservationIntegration(t *testing.T, reference, main string) {
	t.Helper()
	goRetainedBuildSelectionIntegration(t, reference, main, "./...", false, false)
}

func goRetainedBuildSelectionIntegration(t *testing.T, reference, main, selector string, invalid, capture bool) {
	t.Helper()
	if os.Getenv("HELOX_GO_RETAINED_BUILD_INTEGRATION") != "1" {
		t.Skip("requires pinned Linux gVisor and authenticated helper")
	}
	if runtime.GOOS != "linux" || runtime.GOARCH != "amd64" {
		t.Fatal("Go qualification requires Linux amd64")
	}
	ctx, root, project := prepareGoBuildIntegrationProject(t, reference, main)
	state := filepath.Join(root, "cache", "heliopause")
	evidence, err := local.NewStore(filepath.Join(state, "evidence"))
	if err != nil {
		t.Fatal(err)
	}
	cache, err := promotion.NewGoVerifiedCache(filepath.Join(state, "intake"), filepath.Join(state, "evidence"), filepath.Join(state, "go-verified-cache"), evidence)
	if err != nil {
		t.Fatal(err)
	}
	promoter, err := promotion.NewGoProjectPromotion(cache, filepath.Join(state, "go-projects"))
	if err != nil {
		t.Fatal(err)
	}
	target, _ := domain.NewInstallTarget(project)
	install, _ := domain.NewInstallContext(target)
	guard, err := promoter.Begin(ctx, install)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := guard.Close(); err != nil {
			t.Error(err)
		}
	}()
	snapshot, _, err := guard.OpenBuildInputs(ctx)
	if err != nil {
		t.Fatal(err)
	}
	source, err := guard.SnapshotBuildSource(ctx)
	if err != nil {
		t.Fatal(err)
	}
	inputCache, err := guard.SnapshotBuildCache(ctx)
	if err != nil {
		t.Fatal(err)
	}
	executor, err := hosttool.NewSystem(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := executor.Close(); err != nil {
			t.Error(err)
		}
	}()
	launcher, err := hosttool.NewSystemObserverLauncher()
	if err != nil {
		t.Fatal(err)
	}
	ctx, observer, err := bootstrap.PrepareProtectedObserverIntegration(ctx, executor, launcher)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := observer.Close(); err != nil {
			t.Error(err)
		}
	}()
	builder, err := sandbox.NewLinuxObservedGoBuilder(filepath.Join(state, "intake"), executor, observer.Observer())
	if err != nil {
		t.Fatal(err)
	}
	var result domain.SandboxResult
	if capture {
		run, err := domain.NewRunID()
		if err != nil {
			t.Fatal(err)
		}
		inputs, err := domain.NewProjectBuildInputs(snapshot, source, inputCache, run, selector)
		if err != nil {
			t.Fatal(err)
		}
		var observed domain.ProjectBuildObservation
		observed, err = builder.Build(ctx, inputs)
		result = observed.SandboxResult()
		if err != nil {
			cause := err
			for range 16 {
				if joined, ok := cause.(interface{ Unwrap() []error }); ok && len(joined.Unwrap()) != 0 {
					cause = joined.Unwrap()[0]
				} else if next := errors.Unwrap(cause); next != nil {
					cause = next
				} else {
					break
				}
			}
			t.Fatalf("actual retained output build: %v original_cause=%v", err, cause)
		}
		if observed.Output().Identity().Variant() != "go-output" || observed.Binding().SourceDigest() != source.Digest() {
			t.Fatal("actual retained output/source binding missing")
		}
	} else {
		result, err = builder.ObserveBuild(ctx, snapshot, source, inputCache, selector)
	}
	if invalid {
		if err == nil || result.Status() != domain.SandboxIncomplete || !strings.Contains(err.Error(), "command_status=EXIT_STATUS_1") {
			t.Fatalf("explicit invalid source did not preserve compiler failure: %v status=%s", err, result.Status())
		}
	} else if err != nil || result.Status() != domain.SandboxCompleted || len(result.EnvironmentStates()) != 0 {
		t.Fatalf("actual retained-cache observed build: %v status=%s", err, result.Status())
	}
	for _, observed := range result.Observations() {
		if observed.Category() == domain.ObservationNetwork || observed.Category() == domain.ObservationHoneytoken || observed.Subject() == "filesystem-outside-workspace" || observed.Subject() == "process-exec-unexpected" {
			t.Fatal("normal retained-cache build crossed controlled boundary")
		}
	}
	if err := guard.VerifyUnchanged(ctx); err != nil {
		t.Fatal(err)
	}
	if err := guard.VerifyBuildSource(ctx); err != nil {
		t.Fatal(err)
	}
	t.Logf("actual retained-cache build reference=%s graph=%s source=%s cache=%s observations=%d", reference, snapshot.GraphDigest(), source.Digest(), inputCache.Digest(), len(result.Observations()))
}

// A fresh project and controlled CLI approval are common inputs for observation
// and whole build gates; their distinct completion assertions remain separate.
func prepareGoBuildIntegrationProject(t *testing.T, reference, main string) (context.Context, string, string) {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	project := filepath.Join(root, "project")
	if err := os.Mkdir(project, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, file := range []struct{ name, body string }{{"go.mod", "module example.com/haa-retained-build\ngo 1.26\n"}, {"main.go", main}} {
		if err := os.WriteFile(filepath.Join(project, file.name), []byte(file.body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(filepath.Join(project, "testdata"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(project, "testdata", "bad.go"), []byte("this is deliberately invalid Go source\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_CACHE_HOME", filepath.Join(root, "cache"))
	t.Chdir(project)
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	t.Cleanup(cancel)
	var stdout, stderr bytes.Buffer
	args := []string{"go", "mod", "download"}
	if reference != "" {
		args = []string{"go", "get", reference}
	}
	started := time.Now()
	if err := bootstrap.Run(ctx, args, &stdout, &stderr); err != nil {
		finished := time.Now()
		deadline, _ := ctx.Deadline()
		t.Cleanup(func() { logGoResolverEvents(t, started, finished, deadline) })
		t.Fatalf("actual retained approval: %v stdout=%s stderr=%s", err, stdout.String(), stderr.String())
	}
	return ctx, root, project
}

// The resolver removes the container before returning an error. Query the
// retained Engine events before the next test starts, including the original
// deadline so exits during cleanup can be distinguished from earlier exits.
func logGoResolverEvents(t *testing.T, started, finished, deadline time.Time) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Docker includes the entire command in the action for exec_create/start.
	// Quote attribute values to keep each event on one line.
	const format = `{{$op := index (split (printf "%s" .Action) ":") 0 -}}
{{.TimeNano}} {{$op}} {{.Actor.ID}}
{{- if or (eq $op "exec_create") (eq $op "exec_start") (eq $op "exec_die")}} exec={{printf "%.65q" (index .Actor.Attributes "execID")}}{{end}}
{{- if or (eq $op "exec_die") (eq $op "die")}} exit={{printf "%.4q" (index .Actor.Attributes "exitCode")}}{{end}}`
	executor, err := hosttool.NewSystem(ctx)
	if err != nil {
		t.Logf("Docker event history unavailable: %v", err)
		return
	}
	defer func() {
		if err := executor.Close(); err != nil {
			t.Logf("Docker diagnostic cleanup: %v", err)
		}
	}()
	rows, err := executor.Output(ctx, "docker", "events",
		"--since", started.UTC().Format(time.RFC3339Nano), "--until", finished.UTC().Format(time.RFC3339Nano),
		"--filter", "type=container", "--filter", "image="+sandbox.PinnedGoRuntime().ImageReference,
		"--filter", "event=create", "--filter", "event=exec_create", "--filter", "event=exec_start", "--filter", "event=exec_die",
		"--filter", "event=kill", "--filter", "event=oom", "--filter", "event=die", "--filter", "event=destroy", "--format", format)
	if err != nil {
		t.Logf("Docker event history unavailable: %v", err)
		return
	}
	t.Logf("Retained Docker events for the Go image (start_ns=%d deadline_ns=%d returned_ns=%d rows=%d)",
		started.UnixNano(), deadline.UnixNano(), finished.UnixNano(), bytes.Count(rows, []byte("\n")))
	// Container labels also occupy Docker's attributes map. Only log the
	// expected ID and status shapes. This history is diagnostic only.
	row := regexp.MustCompile(`^[0-9]{1,19} (?:create|kill|oom|die|destroy|exec_create|exec_start|exec_die) [a-f0-9]{64}(?: exec="[a-f0-9]{64}")?(?: exit="[0-9]{1,3}")?$`)
	for line := range strings.Lines(string(rows)) {
		line = strings.TrimSuffix(line, "\n")
		if row.MatchString(line) {
			t.Log(line)
		} else {
			t.Log("Docker event with unexpected fields omitted")
		}
	}
}
