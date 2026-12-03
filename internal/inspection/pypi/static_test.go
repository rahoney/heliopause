package pypi

import (
	"context"
	"crypto/sha256"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	artifactpypi "github.com/rahoney/heliopause/internal/artifact/pypi"
	"github.com/rahoney/heliopause/internal/core/domain"
)

func TestInspectWheelPreservesBlockingFindingAndCompositeSkipsDynamic(t *testing.T) {
	root := t.TempDir()
	runID, err := domain.ParseRunID("run_aaaaaaaaaaaaaaaaaaaaaaaaaa")
	if err != nil {
		t.Fatal(err)
	}
	directory := filepath.Join(root, runID.String())
	if err := os.MkdirAll(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	filename := "example-1.0-cp314-cp314-manylinux_2_36_x86_64.whl"
	body := []byte("not a compatible wheel")
	digest := sha256.Sum256(body)
	if err := os.WriteFile(filepath.Join(directory, "filename"), []byte(filename), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, "wheel.whl"), body, 0o600); err != nil {
		t.Fatal(err)
	}
	source, _ := domain.NewSourceID("pypi")
	identity, _ := domain.NewResolvedArtifactIdentity(source, "example", "1.0", "wheel")
	contentDigest, _ := domain.NewSHA256Digest(strings.Repeat("a", 64))
	artifact, err := domain.NewAcquiredArtifactWithDeclaredIntegrity(identity, contentDigest, "intake:"+runID.String()+":wheel", uint64(len(body)), "sha256:"+hexDigest(digest[:]))
	if err != nil {
		t.Fatal(err)
	}
	static, err := NewStaticInspector(root, artifactpypi.WheelTarget{Python: "cp314", ABI: "cp314", Platform: "manylinux_2_36_x86_64"})
	if err != nil {
		t.Fatal(err)
	}
	wheel, report, err := static.InspectWheel(context.Background(), artifact)
	if err != nil || len(report.Findings()) != 1 || report.Findings()[0].Code() != "M5_WHEEL_STATIC_INVALID" || wheel.Project != "" {
		t.Fatalf("InspectWheel() = wheel=%#v report=%#v err=%v", wheel, report, err)
	}
	if diagnostics := report.Diagnostics(); len(diagnostics) != 1 || diagnostics[0].Cause() != domain.InspectionDiagnosticInvalidWheel || diagnostics[0].Stage() != domain.InspectionDiagnosticStageZIP {
		t.Fatalf("InspectWheel() diagnostics = %#v", diagnostics)
	}
	dynamic, err := NewDynamicInspector(panicWheelRunner{})
	if err != nil {
		t.Fatal(err)
	}
	composite, err := NewCompositeInspector(static, dynamic)
	if err != nil {
		t.Fatal(err)
	}
	combined, err := composite.Inspect(context.Background(), artifact)
	if err != nil || len(combined.Findings()) != 1 || combined.Findings()[0].Code() != "M5_WHEEL_STATIC_INVALID" {
		t.Fatalf("Composite Inspect() = %#v, %v", combined, err)
	}
}

type panicWheelRunner struct{}

func (panicWheelRunner) InspectWheel(context.Context, domain.AcquiredArtifact, []string) (domain.SandboxResult, error) {
	panic("dynamic inspection must not run after a blocking static finding")
}

func hexDigest(value []byte) string {
	const hex = "0123456789abcdef"
	result := make([]byte, len(value)*2)
	for index, item := range value {
		result[index*2] = hex[item>>4]
		result[index*2+1] = hex[item&0xf]
	}
	return string(result)
}

func TestDerivedWheelStaticResultRemainsAvailableToDynamicPhase(t *testing.T) {
	inspector, original, directory := consoleIntakeFixture(t)
	for _, pair := range [][2]string{{"wheel.whl", "derived.whl"}, {"filename", "derived-filename"}} {
		if err := os.Rename(filepath.Join(directory, pair[0]), filepath.Join(directory, pair[1])); err != nil {
			t.Fatal(err)
		}
	}
	identity, err := domain.NewResolvedArtifactIdentity(original.Identity().Source(), original.Identity().Name(), original.Identity().Version(), "derived-wheel")
	if err != nil {
		t.Fatal(err)
	}
	declared, _ := original.DeclaredIntegrity()
	artifact, err := domain.NewAcquiredArtifactWithDeclaredIntegrity(identity, original.Digest(), strings.TrimSuffix(original.ContentHandle(), ":wheel")+":derived-wheel", original.SizeBytes(), declared)
	if err != nil {
		t.Fatal(err)
	}
	wheel, report, err := inspector.InspectWheel(context.Background(), artifact)
	if err != nil || len(report.Findings()) != 0 || wheel.Project != identity.Name() || len(wheel.ImportNames) == 0 {
		t.Fatalf("derived wheel static result lost: %q %v", wheel.Project, err)
	}
	evidence := report.Evidence()
	if len(evidence) != 1 || evidence[0].Identity() != artifact.Identity() || evidence[0].Digest() != artifact.Digest() ||
		!strings.Contains(evidence[0].Summary(), "Python .py members=1; source manifest SHA256="+wheel.PythonSourceInventory().ManifestSHA256) {
		t.Fatalf("source inventory was not bound to the derived wheel: %+v", evidence)
	}
	files, err := inspector.ReadPythonSourceInput(context.Background(), artifact, wheel.PythonSourceInventory(), 5)
	if err != nil || len(files) != 1 || files[0].Path != "example/__init__.py" || string(files[0].Body) != "pass\n" {
		t.Fatalf("derived wheel source = %+v, %v", files, err)
	}
}

func TestCompositeRetainsStaticReportAfterDynamicFailure(t *testing.T) {
	static, artifact, _ := consoleIntakeFixture(t)
	cause := errors.New("dynamic runner unavailable")
	dynamic, err := NewDynamicInspector(&commandRunner{err: cause})
	if err != nil {
		t.Fatal(err)
	}
	inspector, err := NewCompositeInspector(static, dynamic)
	if err != nil {
		t.Fatal(err)
	}
	report, err := inspector.Inspect(context.Background(), artifact)
	if !errors.Is(err, cause) || len(report.Executions()) != 1 || len(report.Evidence()) == 0 || report.Execution().ID().String() != "pypi-static-archive" {
		t.Fatalf("static facts/original cause lost: %v %#v", err, report.Executions())
	}
}

func TestGraphRetainsStaticReportsAfterDynamicFailure(t *testing.T) {
	static, artifact, _ := consoleIntakeFixture(t)
	cause := errors.New("dynamic runner unavailable")
	dynamic, _ := NewDynamicInspector(&commandRunner{err: cause})
	inspector, _ := NewCompositeInspector(static, dynamic)
	declared, _ := artifact.DeclaredIntegrity()
	resolved, err := domain.NewResolvedArtifact(artifact.Identity(), "https://example.test/wheel", declared)
	if err != nil {
		t.Fatal(err)
	}
	id, _ := domain.NewDependencyNodeID("primary")
	node, err := domain.NewLockedDependency(id, domain.DependencyPrimary, resolved)
	if err != nil {
		t.Fatal(err)
	}
	graph, err := domain.NewLockedDependencyGraph([]domain.LockedDependency{node}, nil)
	if err != nil {
		t.Fatal(err)
	}
	reports, err := inspector.InspectGraph(context.Background(), graph, map[domain.DependencyNodeID]domain.AcquiredArtifact{id: artifact})
	if !errors.Is(err, cause) || len(reports) != 1 || len(reports[id].Evidence()) == 0 {
		t.Fatalf("static graph facts/original cause lost: %v %d", err, len(reports))
	}
}
