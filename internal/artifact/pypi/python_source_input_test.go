package pypi

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"
)

func TestReadPythonSourceInputSdistPreservesVerifiedRawMembers(t *testing.T) {
	const filename = "example-1.0.tar.gz"
	const root = "example-1.0/"
	raw := []byte("# coding: latin-1\nname = \"caf\xe9\"\n")
	archive := makeSdist(t, map[string][]byte{
		root + "PKG-INFO":       []byte("Name: example\nVersion: 1.0\n"),
		root + "pyproject.toml": []byte("[build-system]\nrequires = [\"wheel\"]\nbuild-backend = \"backend\"\n"),
		root + "a.py":           nil,
		root + "z.py":           raw,
		root + "data.txt":       []byte("unchanged fixture"),
	})
	subject := consoleExecutionArtifact(t, archive, "example", "1.0", "sdist", PublicPyPIProfile().Source())
	inspected, err := InspectSdist(bytes.NewReader(archive), filename, subject.Digest().String(), DefaultSdistLimits())
	if err != nil {
		t.Fatal(err)
	}
	read := func(body []byte, expected PythonSourceInventory, budget int64) ([]PythonSourceFile, error) {
		return ReadPythonSourceInput(context.Background(), bytes.NewReader(body), subject, filename, WheelTarget{}, DefaultWheelLimits(), expected, budget)
	}
	manifest := inspected.PythonSourceInventory
	files, err := read(archive, manifest, int64(len(raw)))
	if err != nil || len(files) != 2 || files[0].Path != root+"a.py" || len(files[0].Body) != 0 ||
		files[1].Path != root+"z.py" || !bytes.Equal(files[1].Body, raw) {
		t.Fatalf("raw source input = %+v, %v", files, err)
	}
	sum := sha256.Sum256(raw)
	if files[1].SHA256 != hex.EncodeToString(sum[:]) {
		t.Fatal("member digest does not bind the original bytes")
	}
	if output, err := read(archive, manifest, int64(len(raw))-1); err == nil || output != nil {
		t.Fatalf("partial result escaped the byte budget: %+v, %v", output, err)
	}
	manifest.ManifestSHA256 = strings.Repeat("a", 64)
	if output, err := read(archive, manifest, int64(len(raw))); err == nil || output != nil {
		t.Fatalf("foreign inventory accepted: %+v, %v", output, err)
	}
	if output, err := read(archive[:len(archive)-1], inspected.PythonSourceInventory, int64(len(raw))); err == nil || output != nil {
		t.Fatalf("truncated artifact returned source bytes: %+v, %v", output, err)
	}
}
