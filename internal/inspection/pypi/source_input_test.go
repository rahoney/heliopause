package pypi

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestReadPythonSourceInputWheelUsesExactPrivateIntake(t *testing.T) {
	inspector, artifact, directory := consoleIntakeFixture(t)
	ctx := context.Background()
	wheel, report, err := inspector.InspectWheel(ctx, artifact)
	if err != nil || len(report.Findings()) != 0 {
		t.Fatalf("wheel structure failed: %v", err)
	}
	expected := wheel.PythonSourceInventory()
	files, err := inspector.ReadPythonSourceInput(ctx, artifact, expected, 5)
	if err != nil || len(files) != 1 || files[0].Path != "example/__init__.py" || string(files[0].Body) != "pass\n" {
		t.Fatalf("verified wheel source = %+v, %v", files, err)
	}
	if files, err := inspector.ReadPythonSourceInput(ctx, artifact, expected, 4); err == nil || files != nil {
		t.Fatalf("partial wheel source escaped the bound: %+v, %v", files, err)
	}
	path := filepath.Join(directory, "wheel.whl")
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	original := filepath.Join(t.TempDir(), "original.whl")
	if err := os.WriteFile(original, body, 0o600); err != nil {
		t.Fatal(err)
	}
	// A substitute file at the same path and size still has a different digest.
	body[len(body)-1] ^= 1
	if err := os.WriteFile(path, body, 0o600); err != nil {
		t.Fatal(err)
	}
	if files, err := inspector.ReadPythonSourceInput(ctx, artifact, expected, 5); err == nil || files != nil {
		t.Fatalf("changed intake returned source bytes: %+v, %v", files, err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(original, path); err != nil {
		t.Fatal(err)
	}
	if files, err := inspector.ReadPythonSourceInput(ctx, artifact, expected, 5); err == nil || files != nil {
		t.Fatalf("linked intake returned source bytes: %+v, %v", files, err)
	}
}
