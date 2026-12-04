package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rahoney/heliopause/internal/releaseinstall"
	"github.com/rahoney/heliopause/internal/runtimeidentity"
	"github.com/rahoney/heliopause/internal/testutil/releasefixture"
)

func TestBuildReleaseProducesBoundManifestAndSBOM(t *testing.T) {
	root := t.TempDir()
	binary := filepath.Join(root, "helox-linux-amd64")
	buildNativeHeloxTest(t, binary)
	assets := releaseAssets(t, root, binary)
	runtimeLock := filepath.Join(root, "runtimes.lock.json")
	if err := os.WriteFile(runtimeLock, syntheticReleaseLock(t, assets), 0o600); err != nil {
		t.Fatal(err)
	}
	sbomPath := filepath.Join(root, "helox-release-sbom.cdx.json")
	runtimeImagesPath := filepath.Join(root, "helox-runtime-images.json")
	if err := os.WriteFile(runtimeImagesPath, []byte(`{"schema":"helox.runtime-image-manifest/v1"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	manifestPath := filepath.Join(root, "helox-release-manifest.json")
	workflowRun := "https://github.com/rahoney/heliopause/actions/runs/123"
	if err := buildRelease("v1.2.3", strings.Repeat("b", 40), workflowRun, runtimeLock, sbomPath, runtimeImagesPath, manifestPath, assets); err != nil {
		t.Fatal(err)
	}
	var manifest releaseManifest
	body, err := os.ReadFile(manifestPath)
	if err != nil || json.Unmarshal(body, &manifest) != nil {
		t.Fatalf("read manifest: %v", err)
	}
	if manifest.Schema != manifestSchema || manifest.Version != "v1.2.3" || manifest.SourceCommit != strings.Repeat("b", 40) || manifest.WorkflowRun != workflowRun || len(manifest.Assets) != 16 {
		t.Fatalf("manifest = %#v", manifest)
	}
	if manifest.RuntimeLock.GVisorCommit != strings.Repeat("a", 40) || manifest.SBOM.Name != filepath.Base(sbomPath) || manifest.SBOM.SHA256 == "" {
		t.Fatalf("manifest bindings = %#v", manifest)
	}
	if manifest.RuntimeImages.Name != filepath.Base(runtimeImagesPath) || manifest.RuntimeImages.SHA256 == "" {
		t.Fatalf("runtime image binding = %#v", manifest.RuntimeImages)
	}
	var sbom cyclonedxSBOM
	sbomBody, err := os.ReadFile(sbomPath)
	if err != nil || json.Unmarshal(sbomBody, &sbom) != nil {
		t.Fatalf("read sbom: %v", err)
	}
	if sbom.BOMFormat != "CycloneDX" || sbom.SpecVersion != sbomSchema || sbom.Metadata.Component.Name != "helox" || len(sbom.Components) == 0 {
		t.Fatalf("sbom = %#v", sbom)
	}
}

func TestBuildReleaseRejectsIncompleteOrPreexistingOutput(t *testing.T) {
	root := t.TempDir()
	binary := filepath.Join(root, "helox-linux-amd64")
	buildNativeHeloxTest(t, binary)
	assets := releaseAssets(t, root, binary)
	runtimeLock := filepath.Join(root, "runtimes.lock.json")
	if err := os.WriteFile(runtimeLock, syntheticReleaseLock(t, assets), 0o600); err != nil {
		t.Fatal(err)
	}
	workflowRun := "https://github.com/rahoney/heliopause/actions/runs/123"
	runtimeImagesPath := filepath.Join(root, "runtime-images.json")
	if err := os.WriteFile(runtimeImagesPath, []byte("runtime-images"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := buildRelease("v1.2.3", strings.Repeat("b", 40), workflowRun, runtimeLock, filepath.Join(root, "sbom.json"), runtimeImagesPath, filepath.Join(root, "manifest.json"), assets[:5]); err == nil {
		t.Fatal("incomplete asset set was accepted")
	}
	if err := os.WriteFile(filepath.Join(root, "existing.json"), []byte("existing"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := buildRelease("v1.2.3", strings.Repeat("b", 40), workflowRun, runtimeLock, filepath.Join(root, "sbom.json"), runtimeImagesPath, filepath.Join(root, "existing.json"), assets); err == nil {
		t.Fatal("preexisting manifest output was accepted")
	}
	if err := buildRelease("v1.2.3", strings.Repeat("b", 40), "https://attacker.invalid/run/123", runtimeLock, filepath.Join(root, "other-sbom.json"), runtimeImagesPath, filepath.Join(root, "other-manifest.json"), assets); err == nil {
		t.Fatal("unexpected workflow run URL was accepted")
	}
}

func TestResponderReleaseRefusesForeignOrOversizedProgram(t *testing.T) {
	root := t.TempDir()
	binary := filepath.Join(root, "helox-linux-amd64")
	buildNativeHeloxTest(t, binary)
	assets := releaseAssets(t, root, binary)
	if _, _, err := collectAssets(assets, false); err != nil {
		t.Fatal("actual fixed responder refused", err)
	}
	for _, body := range [][]byte{[]byte("foreign program"), make([]byte, runtimeidentity.SandboxResponderMaxBytes+1)} {
		if err := os.WriteFile(filepath.Join(root, runtimeidentity.SandboxResponderAssetName), body, 0700); err != nil {
			t.Fatal(err)
		}
		if _, _, err := collectAssets(assets, false); err == nil {
			t.Fatal("invalid responder accepted by release producer")
		}
	}
}

func buildNativeHeloxTest(t *testing.T, output string) {
	t.Helper()
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	command := exec.Command("go", "build", "-trimpath", "-buildvcs=true", "-o", output, "./cmd/helox")
	command.Dir = root
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("build native helox: %v\n%s", err, output)
	}
}

func releaseAssets(t *testing.T, root, binary string) []string {
	t.Helper()
	names := []string{
		"helox-linux-amd64",
		"helox-linux-arm64",
		"helox-darwin-amd64",
		"helox-darwin-arm64",
		"haa_gvisor_observer-linux-amd64",
		"haa-network-policy-helper-linux-amd64",
		runtimeidentity.SandboxResponderAssetName,
		"haa-release-installer-linux-amd64",
		"pnpm-linux-amd64",
		"pnpm-NOTICE.txt",
		"bun-linux-amd64",
		"bun-NOTICE.txt",
		"pipx-runtime-linux-amd64.zip",
		"pipx-NOTICE.txt",
		"helox-linux-amd64.deb",
		"helox-linux-amd64.rpm",
	}
	paths := make([]string, 0, len(names))
	for _, name := range names {
		path := filepath.Join(root, name)
		if name == "helox-linux-amd64" {
			paths = append(paths, binary)
			continue
		}
		if name == runtimeidentity.SandboxResponderAssetName {
			command := exec.Command("go", "build", "-trimpath", "-ldflags=-s -w", "-o", path, "../../cmd/haa-sandbox-responder")
			command.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS=linux", "GOARCH=amd64")
			if output, err := command.CombinedOutput(); err != nil {
				t.Fatalf("build fixed responder: %v\n%s", err, output)
			}
			paths = append(paths, path)
			continue
		}
		body := []byte("fixture-" + name)
		if err := os.WriteFile(path, body, 0o700); err != nil {
			t.Fatal(err)
		}
		paths = append(paths, path)
	}
	return paths
}

// Synthetic owner bytes for producer mechanics; no upstream or runtime approval.
func syntheticReleaseLock(t *testing.T, paths []string) []byte {
	t.Helper()
	var lock runtimeLock
	lock.SchemaVersion = 5
	lock.GVisor.Release = "release-20260810.0"
	lock.GVisor.Commit = strings.Repeat("a", 40)
	lock.PNPMTool.Version = "1.2.3"
	lock.BunTool.Version = "1.2.3"
	lock.PipxTool.Version = "1.2.3"
	lock.PipxTool.Architecture = "amd64"
	lock.PipxTool.RuntimeImage = "python_image"
	// Reuse the canonical source inventory as metadata; the produced bytes below
	// remain synthetic and do not assert upstream/runtime authenticity.
	actual, err := os.ReadFile(filepath.Join("..", "runtimes.lock.json"))
	if err != nil {
		t.Fatal(err)
	}
	var source runtimeLock
	if err := json.Unmarshal(actual, &source); err != nil {
		t.Fatal(err)
	}
	lock.PipxTool.Inputs = source.PipxTool.Inputs
	for index, input := range lock.PipxTool.Inputs {
		lock.PipxTool.Inputs[index].Path = strings.Replace(input.Path, "pipx/pipx-"+source.PipxTool.Version+"-", "pipx/pipx-1.2.3-", 1)
	}
	for _, path := range paths {
		switch filepath.Base(path) {
		case "pnpm-linux-amd64":
			record, err := fileRecord(path)
			if err != nil {
				t.Fatal(err)
			}
			lock.PNPMTool.Tool.SHA256 = record.SHA256
			lock.PNPMTool.Tool.Size = record.Size
		case "pnpm-NOTICE.txt":
			record, err := fileRecord(path)
			if err != nil {
				t.Fatal(err)
			}
			lock.PNPMTool.Notices.SHA256 = record.SHA256
			lock.PNPMTool.Notices.Size = record.Size
		case "bun-linux-amd64":
			record, err := fileRecord(path)
			if err != nil {
				t.Fatal(err)
			}
			lock.BunTool.Tool.SHA256 = record.SHA256
			lock.BunTool.Tool.Size = record.Size
		case "bun-NOTICE.txt":
			record, err := fileRecord(path)
			if err != nil {
				t.Fatal(err)
			}
			lock.BunTool.Notices.SHA256 = record.SHA256
			lock.BunTool.Notices.Size = record.Size
		case "pipx-runtime-linux-amd64.zip":
			record, err := fileRecord(path)
			if err != nil {
				t.Fatal(err)
			}
			lock.PipxTool.Tool.SHA256 = record.SHA256
			lock.PipxTool.Tool.Size = record.Size
		case "pipx-NOTICE.txt":
			record, err := fileRecord(path)
			if err != nil {
				t.Fatal(err)
			}
			lock.PipxTool.Notices.SHA256 = record.SHA256
			lock.PipxTool.Notices.Size = record.Size

		}
	}
	body, err := json.Marshal(lock)
	if err != nil {
		t.Fatal(err)
	}
	return body
}

func TestPNPMReleaseAssetsMustMatchSelectedOwnerBeforeMetadataWrites(t *testing.T) {
	for _, name := range []string{"pnpm-linux-amd64", "pnpm-NOTICE.txt"} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			binary := filepath.Join(root, "helox-linux-amd64")
			if err := os.WriteFile(binary, []byte("not a Go binary; binding rejection must precede buildinfo"), 0600); err != nil {
				t.Fatal(err)
			}
			assets := releaseAssets(t, root, binary)
			lock := filepath.Join(root, "runtimes.lock.json")
			if err := os.WriteFile(lock, syntheticReleaseLock(t, assets), 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(root, name), []byte("substituted after materialization"), 0600); err != nil {
				t.Fatal(err)
			}
			sbom, manifest := filepath.Join(root, "sbom.json"), filepath.Join(root, "manifest.json")
			err := buildRelease("v1.2.3", strings.Repeat("b", 40), "https://github.com/rahoney/heliopause/actions/runs/123", lock, sbom, filepath.Join(root, "images.json"), manifest, assets)
			if err == nil || !strings.Contains(err.Error(), "pnpm release asset differs") {
				t.Fatalf("missing source-owner rejection: %v", err)
			}
			for _, path := range []string{sbom, manifest} {
				if _, err := os.Lstat(path); !os.IsNotExist(err) {
					t.Fatal("substituted pnpm produced metadata")
				}
			}
		})
	}
}

func TestBunReleaseAssetsMustMatchSelectedOwnerBeforeMetadataWrites(t *testing.T) {
	for _, name := range []string{"bun-linux-amd64", "bun-NOTICE.txt"} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			binary := filepath.Join(root, "helox-linux-amd64")
			if err := os.WriteFile(binary, []byte("not a Go binary; binding rejection must precede buildinfo"), 0600); err != nil {
				t.Fatal(err)
			}
			assets := releaseAssets(t, root, binary)
			lock := filepath.Join(root, "runtimes.lock.json")
			if err := os.WriteFile(lock, syntheticReleaseLock(t, assets), 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(root, name), []byte("substituted after materialization"), 0600); err != nil {
				t.Fatal(err)
			}
			sbom, manifest := filepath.Join(root, "sbom.json"), filepath.Join(root, "manifest.json")
			err := buildRelease("v1.2.3", strings.Repeat("b", 40), "https://github.com/rahoney/heliopause/actions/runs/123", lock, sbom, filepath.Join(root, "images.json"), manifest, assets)
			if err == nil || !strings.Contains(err.Error(), "bun release asset differs") {
				t.Fatalf("missing source-owner rejection: %v", err)
			}
			for _, path := range []string{sbom, manifest} {
				if _, err := os.Lstat(path); !os.IsNotExist(err) {
					t.Fatal("substituted bun produced metadata")
				}
			}
		})
	}
}

func TestPipxReleaseDataMustMatchOwnerAndCensusBeforeMetadataWrites(t *testing.T) {
	for _, name := range []string{"pipx-runtime-linux-amd64.zip", "pipx-NOTICE.txt"} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			binary := filepath.Join(root, "helox-linux-amd64")
			buildNativeHeloxTest(t, binary)
			assets := releaseAssets(t, root, binary)
			lock := filepath.Join(root, "runtimes.lock.json")
			if err := os.WriteFile(lock, syntheticReleaseLock(t, assets), 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(root, name), []byte("substitution"), 0600); err != nil {
				t.Fatal(err)
			}
			images := filepath.Join(root, "helox-runtime-images.json")
			if err := os.WriteFile(images, []byte("metadata"), 0600); err != nil {
				t.Fatal(err)
			}
			output := filepath.Join(root, "helox-release-manifest.json")
			sbom := filepath.Join(root, "helox-release-sbom.cdx.json")
			err := buildRelease("v1.2.3", strings.Repeat("b", 40), "https://github.com/rahoney/heliopause/actions/runs/123", lock, sbom, images, output, assets)
			if err == nil || !strings.Contains(err.Error(), "pipx release DATA differs") {
				t.Fatal("substituted DATA accepted", err)
			}
			for _, path := range []string{output, sbom} {
				if _, err := os.Lstat(path); !os.IsNotExist(err) {
					t.Fatal("invalid DATA produced metadata")
				}
			}
		})
	}
}

func TestReleaseBoundScannerBundleUsesSameManifestForVerification(t *testing.T) {
	root := t.TempDir()
	dist := filepath.Join(root, "dist")
	if err := os.Mkdir(dist, 0700); err != nil {
		t.Fatal(err)
	}
	binary := filepath.Join(dist, "helox-linux-amd64")
	buildNativeHeloxTest(t, binary)
	assets := releaseAssets(t, dist, binary)
	archive, err := releasefixture.ScannerArchive(releasefixture.ScannerWorker(1))
	if err != nil {
		t.Fatal(err)
	}
	for name, contents := range map[string][]byte{
		runtimeidentity.SourceScannerAssetName:  archive,
		runtimeidentity.SourceScannerNoticeName: []byte("test notices"),
		runtimeidentity.SourceScannerRelinkName: []byte("test relink"),
	} {
		file := filepath.Join(dist, name)
		if err := os.WriteFile(file, contents, 0600); err != nil {
			t.Fatal(err)
		}
		assets = append(assets, file)
	}
	lock := filepath.Join(root, "runtimes.lock.json")
	if err := os.WriteFile(lock, syntheticReleaseLock(t, assets), 0600); err != nil {
		t.Fatal(err)
	}
	images := filepath.Join(dist, imageFileName)
	if err := os.WriteFile(images, []byte("test runtime images"), 0600); err != nil {
		t.Fatal(err)
	}
	version, commit, run := "v0.1.1-rc.11", strings.Repeat("b", 40), "https://github.com/rahoney/heliopause/actions/runs/123"
	manifestPath := filepath.Join(dist, manifestFileName)
	if err := buildRelease(version, commit, run, lock, filepath.Join(dist, sbomFileName), images, manifestPath, assets); err != nil {
		t.Fatal(err)
	}
	if err := writeChecksums(manifestPath, filepath.Join(dist, checksumFileName), version, commit, run); err != nil {
		t.Fatal(err)
	}
	manifestBody, err := os.ReadFile(manifestPath)
	if err != nil {
		t.Fatal(err)
	}
	manifest, err := releaseinstall.ParseReleaseManifest(manifestBody)
	if err != nil {
		t.Fatal(err)
	}
	if image, err := manifest.SourceScannerImage(archive); err != nil || !image.Valid() {
		t.Fatal("the produced manifest did not select the measured archive", err)
	}
	if _, err := verifyBundle(dist, version, commit, run); err != nil {
		t.Fatal("the signed-bundle input was not accepted by its verifier", err)
	}
	replacement, err := releasefixture.ScannerArchive(releasefixture.ScannerWorker(2))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dist, runtimeidentity.SourceScannerAssetName), replacement, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := verifyBundle(dist, version, commit, run); err == nil {
		t.Fatal("a different valid scanner passed the frozen bundle verification")
	}
}
