package releaseinstall

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/rahoney/heliopause/internal/runtimeidentity"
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
