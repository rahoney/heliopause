package releaseinstall

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rahoney/heliopause/internal/runtimeidentity"
	"github.com/rahoney/heliopause/internal/testutil/releasefixture"
)

func sourceScannerManifestFixture(t *testing.T) manifest {
	t.Helper()
	value := pipxDataManifestFixture(t, true)
	value.Schema = runtimeidentity.SourceScannerReleaseSchema
	value.Assets = append(value.Assets,
		asset{runtimeidentity.SandboxResponderAssetName, "linux/amd64", "sandbox-responder", strings.Repeat("f", 64), 123},
		asset{runtimeidentity.SourceScannerNoticeName, "linux/amd64", "release-metadata", runtimeidentity.SourceScannerNoticeSHA256, runtimeidentity.SourceScannerNoticeSize},
		asset{runtimeidentity.SourceScannerRelinkName, "linux/amd64", runtimeidentity.SourceScannerRelinkRole, strings.Repeat("e", 64), 28000000},
		asset{runtimeidentity.SourceScannerAssetName, "linux/amd64", runtimeidentity.SourceScannerRole, runtimeidentity.SourceScannerArchiveSHA256, runtimeidentity.SourceScannerArchiveSize},
	)
	return value
}

func TestSourceScannerReleaseRequiresExactPassiveAsset(t *testing.T) {
	for _, scenario := range []string{"valid", "missing", "renamed", "wrong-role", "wrong-platform", "wrong-size", "wrong-digest", "legacy-schema", "wrong-notice", "missing-relink", "executable-relink", "oversized-relink"} {
		t.Run(scenario, func(t *testing.T) {
			value := sourceScannerManifestFixture(t)
			index := len(value.Assets) - 1
			scanner := &value.Assets[index]
			switch scenario {
			case "missing":
				value.Assets = value.Assets[:index]
			case "renamed":
				scanner.Name = "foreign.tar"
			case "wrong-role":
				scanner.Role = "release-metadata"
			case "wrong-platform":
				scanner.Platform = "darwin/arm64"
			case "wrong-size":
				scanner.Size++
			case "wrong-digest":
				scanner.SHA256 = strings.Repeat("0", 64)
			case "legacy-schema":
				value.Schema = manifestSchema
			case "wrong-notice":
				value.Assets[index-2].SHA256 = strings.Repeat("0", 64)
			case "missing-relink":
				value.Assets = append(value.Assets[:index-1], *scanner)
			case "executable-relink":
				value.Assets[index-1].Role = runtimeidentity.SourceScannerRole
			case "oversized-relink":
				value.Assets[index-1].Size = runtimeidentity.SourceScannerRelinkMaxSize + 1
			}
			body, err := json.Marshal(value)
			if err != nil {
				t.Fatal(err)
			}
			parsed, err := ParseReleaseManifest(body)
			if scenario != "valid" {
				if err == nil {
					t.Fatal("invalid scanner archive declaration was accepted")
				}
				return
			}
			if err != nil || !parsed.HasSourceScanner() {
				t.Fatal("scanner release manifest is unavailable", err)
			}
			files, err := parsed.NativeUpdatePayloads()
			if err != nil || len(files) != 15 {
				t.Fatal("scanner omitted from complete native payloads", err)
			}
			for _, file := range files {
				if file.Name == scanner.Name && (!file.IsPassivePayload() || file != ReleaseFile(*scanner)) {
					t.Fatal("scanner payload role or identity changed")
				}
				if file.Name == runtimeidentity.SourceScannerRelinkName {
					t.Fatal("relink materials must stay outside native payloads")
				}
			}
			for _, platform := range []struct{ os, arch string }{{"linux", "amd64"}, {"darwin", "arm64"}} {
				selected, err := selectFiles(value, platform.os, platform.arch)
				if err != nil {
					t.Fatal(err)
				}
				found := 0
				for _, file := range selected {
					if file.Name == runtimeidentity.SourceScannerRelinkName {
						t.Fatal("relink materials must stay outside the installed payload")
					}
					if file.Name == scanner.Name || file.Name == runtimeidentity.SourceScannerNoticeName {
						found++
						if assetCopyMode(file, 0o555, 0o444) != 0o444 {
							t.Fatal("scanner must be copied as read-only data")
						}
					}
				}
				if platform.os == "linux" && found != 2 || platform.os != "linux" && found != 0 {
					t.Fatal("scanner installation platform changed")
				}
			}
		})
	}
}

func TestReleaseBoundScannerInstallRotateAndRollback(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	destination := filepath.Join(root, "installed")
	installer, err := newInstaller(allowVerifier{}, "linux", "amd64")
	if err != nil {
		t.Fatal(err)
	}
	old := writeScannerBundle(t, root, "v0.1.1-rc.11", releasefixture.ScannerWorker(1))
	next := writeScannerBundle(t, root, "v0.1.1-rc.12", releasefixture.ScannerWorker(2))
	bad := writeScannerBundle(t, root, "v0.1.1-rc.13", []byte("invalid worker even with a matching manifest digest"))
	oldResult, err := installer.Install(ctx, Request{old, destination})
	if err != nil {
		t.Fatal(err)
	}
	nextResult, err := installer.Install(ctx, Request{next, destination})
	if err != nil {
		t.Fatal(err)
	}
	installed := func(result Result) string { return filepath.Join(destination, "versions", result.Version) }
	current := func() string {
		t.Helper()
		path, err := os.Readlink(nextResult.ActivePath)
		if err != nil {
			t.Fatal(err)
		}
		return filepath.Join(destination, path)
	}
	if _, err := installer.Install(ctx, Request{bad, destination}); err == nil || current() != installed(nextResult) {
		t.Fatal("invalid scanner in a declared bundle moved the current pointer", err)
	}
	oldImage := scannerFromBundle(t, installed(oldResult))
	nextImage := scannerFromBundle(t, installed(nextResult))
	if oldImage == nextImage {
		t.Fatal("two verified releases share the same scanner identity")
	}
	if _, err := installer.ActivateExisting(ctx, Request{installed(oldResult), destination}); err != nil || current() != installed(oldResult) || scannerFromBundle(t, current()) != oldImage {
		t.Fatal("rollback did not recover the old scanner binding", err)
	}
	for _, name := range []string{runtimeidentity.SourceScannerAssetName, runtimeidentity.SourceScannerNoticeName} {
		info, err := os.Stat(filepath.Join(installed(oldResult), name))
		if err != nil || info.Mode().Perm() != 0600 {
			t.Fatal("scanner payload is missing or executable", err)
		}
	}
	archive := filepath.Join(installed(nextResult), runtimeidentity.SourceScannerAssetName)
	previous, err := os.ReadFile(filepath.Join(installed(oldResult), runtimeidentity.SourceScannerAssetName))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(archive, previous, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := installer.ActivateExisting(ctx, Request{installed(nextResult), destination}); err == nil || current() != installed(oldResult) {
		t.Fatal("substituted retained scanner passed reactivation", err)
	}
}

func writeScannerBundle(t *testing.T, root, version string, worker []byte) string {
	t.Helper()
	archive, err := releasefixture.ScannerArchive(worker)
	if err != nil {
		t.Fatal(err)
	}
	value := sourceScannerManifestFixture(t)
	value.Schema, value.Version = runtimeidentity.ReleaseBoundSourceScannerSchema, version
	bundle := filepath.Join(root, version)
	if err := os.Mkdir(bundle, 0700); err != nil {
		t.Fatal(err)
	}
	write := func(name string, body []byte) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(bundle, name), body, 0600); err != nil {
			t.Fatal(err)
		}
	}
	for i, file := range value.Assets {
		body := []byte("unexecuted fixture " + file.Name)
		if file.Name == runtimeidentity.SourceScannerAssetName {
			body = archive
		}
		write(file.Name, body)
		value.Assets[i].Size, value.Assets[i].SHA256 = int64(len(body)), digest(body)
	}
	for _, data := range []*record{&value.SBOM, &value.RuntimeImages} {
		body := []byte("test data " + data.Name)
		write(data.Name, body)
		*data = fileRecord(data.Name, body)
	}
	body, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	write(manifestName, body)
	return bundle
}

func scannerFromBundle(t *testing.T, directory string) runtimeidentity.SourceScannerImage {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(directory, manifestName))
	if err != nil {
		t.Fatal(err)
	}
	m, err := ParseReleaseManifest(raw)
	if err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(filepath.Join(directory, runtimeidentity.SourceScannerAssetName))
	if err != nil {
		t.Fatal(err)
	}
	image, err := m.SourceScannerImage(body)
	if err != nil || !image.Valid() {
		t.Fatal("no scanner identity for the installed fixture", err)
	}
	return image
}
