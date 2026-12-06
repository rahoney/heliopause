package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rahoney/heliopause/internal/runtimeidentity"
)

func TestRepositoryCIWorkflow(t *testing.T) {
	t.Parallel()

	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatalf("resolve repository root: %v", err)
	}
	if err := checkCIWorkflow(root); err != nil {
		t.Fatalf("checkCIWorkflow error: %v", err)
	}
}

func TestGvisorObserverSharedSDKPreparationIsActive(t *testing.T) {
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(filepath.Join(root, workflowRelativePath))
	if err != nil {
		t.Fatal(err)
	}
	original := string(body)
	command := `scripts/build-gvisor-observer-release.sh "$RUNNER_TEMP/haa_gvisor_observer"`
	selected := selectedGoForTest(t)
	if findings := validateCIWorkflow(original, selected); len(findings) != 0 {
		t.Fatal(findings)
	}
	for name, fixture := range map[string]string{
		"commented preparation": strings.Replace(original, command, "# "+command, 1),
		"duplicate preparation": strings.Replace(original, command, command+"\n          "+command, 1),
		"conditional build":     strings.Replace(original, "      - name: Build exact gVisor observer helper with Bazel\n", "      - name: Build exact gVisor observer helper with Bazel\n        if: false\n", 1),
	} {
		t.Run(name, func(t *testing.T) {
			if findings := validateCIWorkflow(fixture, selected); len(findings) == 0 {
				t.Fatal("inactive/unknown SDK preparation accepted")
			}
		})
	}
}

func TestRuntimeLockWorkflowRejectsCopiedIdentity(t *testing.T) {
	t.Parallel()
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	contents, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(workflowRelativePath)))
	if err != nil {
		t.Fatal(err)
	}
	fixture := string(contents) + "\n# " + runtimeidentity.NodeImageReference + "\n"
	if findings := validateRuntimeLockWorkflow(root, fixture); len(findings) == 0 {
		t.Fatal("hand-copied runtime identity was accepted")
	}
}

func TestValidateReleaseWorkflowRejectsSecurityRegressions(t *testing.T) {
	t.Parallel()

	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatalf("resolve repository root: %v", err)
	}
	contents, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(releaseWorkflowRelativePath)))
	if err != nil {
		t.Fatalf("read release workflow: %v", err)
	}

	tests := map[string]string{
		"floating attestation action": strings.Replace(string(contents), "actions/attest@a1948c3f048ba23858d222213b7c278aabede763", "actions/attest@v4", 1),
		"write content permission":    strings.Replace(string(contents), "  contents: read", "  contents: write", 1),
		"PR trigger":                  strings.Replace(string(contents), "  push:\n", "  pull_request:\n  push:\n", 1),
		"non-tag trigger":             strings.Replace(string(contents), "      - 'v*'", "      - '*'", 1),
		"release publishing":          string(contents) + "\n      - run: gh release create $GITHUB_REF_NAME\n",
		"commented package build":     strings.Replace(string(contents), "          go run ./scripts/release-packages", "          # go run ./scripts/release-packages", 1),
		"conditional package build":   strings.Replace(string(contents), "      - name: Build deterministic native release assets\n", "      - name: Build deterministic native release assets\n        if: false\n", 1),
		"missing package build":       strings.Replace(string(contents), "go run ./scripts/release-packages", "echo skipped", 1),
		"missing package identity":    strings.Replace(string(contents), "--asset \"$dist/helox-linux-amd64.deb\"", "--asset \"$dist/unbound.deb\"", 1),

		"missing pnpm materialization":   strings.Replace(string(contents), "go run ./scripts/update-runtime materialize-pnpm", "echo skipped materialization", 1),
		"commented pnpm materialization": strings.Replace(string(contents), "          go run ./scripts/update-runtime materialize-pnpm", "          # go run ./scripts/update-runtime materialize-pnpm", 1),
		"missing pnpm native binding":    strings.Replace(string(contents), `--asset "$dist/pnpm-linux-amd64"`, `--asset "$dist/foreign-pnpm"`, 1),
		"missing passive notices":        strings.Replace(string(contents), `--asset "$dist/pnpm-NOTICE.txt"`, `--asset "$dist/foreign-notices"`, 1),
		"unbounded pnpm acquisition":     strings.Replace(string(contents), `120s bash scripts/ci-runtime-supply.sh pnpm`, `121s bash scripts/ci-runtime-supply.sh pnpm`, 1),
		"wrong pnpm production owner":    strings.Replace(string(contents), `--root "$GITHUB_WORKSPACE"`, `--root "$RUNNER_TEMP"`, 1),
		"missing release gate":           strings.Replace(string(contents), "go run ./scripts/check release-gate", "echo skipped", 1),
		"missing uv image inspection":    strings.Replace(string(contents), `          docker buildx imagetools inspect "$uv_image" >/dev/null`, "", 1),
		"wrong uv image source":          strings.Replace(string(contents), ".uv_image.reference", ".node_image.reference", 1),
		"uv inspection before selection": strings.Replace(strings.Replace(string(contents), "          docker buildx imagetools inspect \"$uv_image\" >/dev/null\n", "", 1), `          uv_image="$(jq -er '.uv_image.reference' scripts/runtimes.lock.json)"`, "          docker buildx imagetools inspect \"$uv_image\" >/dev/null\n"+`          uv_image="$(jq -er '.uv_image.reference' scripts/runtimes.lock.json)"`, 1),
		"commented uv image inspection":  strings.Replace(string(contents), `          docker buildx imagetools inspect "$uv_image" >/dev/null`, `          # docker buildx imagetools inspect "$uv_image" >/dev/null`, 1),
		"echoed uv image inspection":     strings.Replace(string(contents), `          docker buildx imagetools inspect "$uv_image" >/dev/null`, `          echo docker buildx imagetools inspect "$uv_image" >/dev/null`, 1),
		"duplicate uv image inspection":  strings.Replace(string(contents), `          docker buildx imagetools inspect "$uv_image" >/dev/null`, "          docker buildx imagetools inspect \"$uv_image\" >/dev/null\n          docker buildx imagetools inspect \"$uv_image\" >/dev/null", 1),
		"commented installer build":      strings.Replace(string(contents), `          CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -buildvcs=true -o "$dist/haa-release-installer-linux-amd64"`, `          # CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -buildvcs=true -o "$dist/haa-release-installer-linux-amd64"`, 1),
		"missing installer identity":     strings.Replace(string(contents), `--asset "$dist/haa-release-installer-linux-amd64"`, `--asset "$dist/unbound-installer"`, 1),
		"missing scanner builder":        strings.Replace(string(contents), `bash tools/source-scanner/build-in-container.sh "$scanner"`, `echo skipped`, 1),
		"missing scanner package data":   strings.Replace(string(contents), `--with-source-scanner --license LICENSE`, `--license LICENSE`, 1),
		"missing scanner notice":         strings.Replace(string(contents), `--asset "$dist/source-scanner-NOTICE.txt"`, `--asset "$dist/unbound-notice"`, 1),
		"missing scanner relink":         strings.Replace(string(contents), `--asset "$dist/source-scanner-relink-linux-amd64.tar.gz"`, `--asset "$dist/unbound-relink"`, 1),
		"echoed installer build":         strings.Replace(string(contents), `          CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -buildvcs=true -o "$dist/haa-release-installer-linux-amd64"`, `          echo CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -buildvcs=true -o "$dist/haa-release-installer-linux-amd64"`, 1),
	}
	for name, fixture := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if findings := validateReleaseWorkflow(fixture, selectedGoForTest(t)); len(findings) == 0 {
				t.Fatal("validateReleaseWorkflow findings = none, want non-empty")
			}
		})
	}
}

func TestValidateReleasePublishWorkflowRejectsSecurityRegressions(t *testing.T) {
	t.Parallel()

	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatalf("resolve repository root: %v", err)
	}
	contents, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(releasePublishWorkflowRelativePath)))
	if err != nil {
		t.Fatalf("read release publication workflow: %v", err)
	}

	tests := map[string]string{
		"floating action":                  strings.Replace(string(contents), "actions/checkout@3d3c42e5aac5ba805825da76410c181273ba90b1", "actions/checkout@main", 1),
		"push trigger":                     strings.Replace(string(contents), "  workflow_dispatch:\n", "  push:\n    tags:\n      - 'v*'\n  workflow_dispatch:\n", 1),
		"clobber":                          string(contents) + "\n      --clobber\n",
		"missing attestation":              strings.Replace(string(contents), "          gh attestation verify", "          echo skipped", 1),
		"missing main provenance":          strings.Replace(string(contents), "repos/$GH_REPO/compare/$tag_sha...$main_sha", "repos/$GH_REPO/compare/skipped", 1),
		"missing Required success":         strings.Replace(string(contents), ".name == \"Required\" and .status == \"completed\" and .conclusion == \"success\" and .app.slug == \"github-actions\"", ".name == \"Skipped\"", 1),
		"missing draft binding":            strings.Replace(string(contents), "Verify draft release asset bindings before publication", "Verify skipped release assets", 1),
		"missing quarantine":               strings.Replace(string(contents), "PUBLISHED_BUT_QUARANTINED", "PUBLISHED", 1),
		"missing exact bundle verifier":    strings.Replace(string(contents), "--verify-bundle \"$candidate\"", "--skip-bundle \"$candidate\"", 1),
		"commented manifest attestation":   strings.Replace(string(contents), "          gh attestation verify \"$candidate/helox-release-manifest.json\"", "          # gh attestation verify \"$candidate/helox-release-manifest.json\"", 1),
		"conditional bundle verification":  strings.Replace(string(contents), "      - name: Verify candidate identity and download immutable artifact\n", "      - name: Verify candidate identity and download immutable artifact\n        if: false\n", 1),
		"missing verified provenance list": strings.Replace(string(contents), "          mapfile -t expected_files < \"$RUNNER_TEMP/helox-release-files.txt\"", "          expected_files=(helox-linux-amd64)", 1),
		"draft verification after publication": strings.Replace(
			strings.Replace(string(contents), "Verify draft release asset bindings before publication", "Draft binding skipped", 1),
			"          gh release edit \"$RELEASE_TAG\" -R \"$GH_REPO\" --draft=false",
			"          gh release edit \"$RELEASE_TAG\" -R \"$GH_REPO\" --draft=false\n          # Verify draft release asset bindings before publication",
			1,
		),
	}
	for name, fixture := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if findings := validateReleasePublishWorkflow(fixture, selectedGoForTest(t)); len(findings) == 0 {
				t.Fatal("validateReleasePublishWorkflow findings = none, want non-empty")
			}
		})
	}
}

func TestValidateCIWorkflowRejectsSecurityRegressions(t *testing.T) {
	t.Parallel()

	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatalf("resolve repository root: %v", err)
	}
	contents, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(workflowRelativePath)))
	if err != nil {
		t.Fatalf("read workflow: %v", err)
	}

	tests := map[string]string{
		"PNPM runtime omitted":                         strings.Replace(string(contents), "bash scripts/ci-pnpm-runtime.sh", "# bash scripts/ci-pnpm-runtime.sh", 1),
		"floating action":                              strings.Replace(string(contents), "actions/checkout@3d3c42e5aac5ba805825da76410c181273ba90b1", "actions/checkout@main", 1),
		"missing always":                               strings.Replace(string(contents), "    if: ${{ always() }}\n", "", 1),
		"write token":                                  strings.Replace(string(contents), "  contents: read", "  contents: write", 1),
		"moving macOS runner":                          strings.Replace(string(contents), macOSRunnerExpression, "macos-latest", 1),
		"default Intel macOS runner":                   strings.Replace(string(contents), macOSRunnerExpression, "macos-26-intel", 1),
		"unguarded Intel macOS runner":                 strings.Replace(string(contents), macOSRunnerExpression, strings.Replace(macOSRunnerExpression, "github.event_name == 'workflow_dispatch' && ", "", 1), 1),
		"Intel macOS input defaults to true":           strings.Replace(string(contents), "description: Use an Intel runner for the macOS platform check.\n        required: false\n        default: false", "description: Use an Intel runner for the macOS platform check.\n        required: false\n        default: true", 1),
		"unpatched Go":                                 strings.ReplaceAll(string(contents), "go-version: '"+selectedGoForTest(t)+"'", "go-version: '1.26.8'"),
		"missing pinned Go image":                      strings.Replace(string(contents), `docker pull "$go_image"`, `echo skipped`, 1),
		"Go build integration silently skipped":        strings.Replace(string(contents), "HELOX_GO_BUILD_CLI_INTEGRATION=1", "HELOX_GO_BUILD_CLI_INTEGRATION=0", 1),
		"Go source integration silently skipped":       strings.ReplaceAll(string(contents), "HELOX_GO_RESOLVER_INTEGRATION=1", "HELOX_GO_RESOLVER_INTEGRATION=0"),
		"missing pinned Rust image":                    strings.Replace(string(contents), `docker pull "$rust_image"`, `echo skipped`, 1),
		"missing pinned UV image":                      strings.Replace(string(contents), `docker pull "$uv_image"`, `echo skipped`, 1),
		"UV startup integration silently skipped":      strings.Replace(string(contents), "HELOX_UV_NATIVE_RUNTIME=1", "HELOX_UV_NATIVE_RUNTIME=0", 1),
		"UV CLI installation silently skipped":         strings.Replace(string(contents), "HELOX_UV_INSTALL_CLI_INTEGRATION=1", "HELOX_UV_INSTALL_CLI_INTEGRATION=0", 1),
		"UV installed-aware resolver silently skipped": strings.Replace(string(contents), "HELOX_UV_PUBLIC_UPDATE_RESOLVER_INTEGRATION=1", "HELOX_UV_PUBLIC_UPDATE_RESOLVER_INTEGRATION=0", 1),
		"UV public resolver silently skipped":          strings.Replace(string(contents), "HELOX_UV_PUBLIC_RESOLVER_INTEGRATION=1", "HELOX_UV_PUBLIC_RESOLVER_INTEGRATION=0", 1),
		"UV interpreter query silently omitted":        strings.Replace(string(contents), "(NativeStartup|EmptyTargetQuery|NativeLockCollection)", "(NativeStartup|NativeLockCollection)", 1),
		"UV native output collection silently omitted": strings.Replace(string(contents), "(NativeStartup|EmptyTargetQuery|NativeLockCollection)", "(NativeStartup|EmptyTargetQuery)", 1),
		"Cargo resolver integration silently skipped":  strings.ReplaceAll(string(contents), "HELOX_CARGO_RESOLVER_INTEGRATION=1", "HELOX_CARGO_RESOLVER_INTEGRATION=0"),
		"Cargo add integration silently skipped":       strings.Replace(string(contents), "HELOX_CARGO_ADD_INTEGRATION=1", "HELOX_CARGO_ADD_INTEGRATION=0", 1),
		"Cargo build integration silently skipped":     strings.Replace(string(contents), "HELOX_CARGO_BUILD_CLI_INTEGRATION=1", "HELOX_CARGO_BUILD_CLI_INTEGRATION=0", 1),
		"missing platform check":                       strings.ReplaceAll(string(contents), "run: go run -trimpath ./scripts/check platform", "run: go test ./..."),
		"untrimmed platform bootstrap":                 strings.Replace(string(contents), "run: go run -trimpath ./scripts/check bootstrap-modules", "run: go run ./scripts/check bootstrap-modules", 1),
		"missing platform cache":                       strings.Replace(string(contents), "          GOCACHE: ${{ runner.temp }}/heliopause-platform-tools/go-build\n", "", 1),
		"different platform cache":                     strings.Replace(string(contents), "GOCACHE: ${{ runner.temp }}/heliopause-platform-tools/go-build", "GOCACHE: ${{ runner.temp }}/other-go-build", 1),
		"implicit platform flags":                      strings.Replace(string(contents), "          GOFLAGS: ''\n", "", 1),
		"extra platform flags":                         strings.Replace(string(contents), "GOFLAGS: ''", "GOFLAGS: -race", 1),
		"conditional platform profile":                 strings.Replace(string(contents), "        run: go run -trimpath ./scripts/check platform", "        if: false\n        run: go run -trimpath ./scripts/check platform", 1),
		"missing CUDA single-selection guard":          strings.Replace(string(contents), "select at most one CUDA PyTorch qualification profile", "CUDA profiles unchecked", 1),
		"missing CUDA strict freshness gate":           strings.Replace(string(contents), "go run ./scripts/check qualification-freshness", "echo skipped", 1),
		"legacy CUDA profile":                          string(contents) + "\n# HELOX_PYTORCH_PROFILE=cu128\n",
		"sidecar fallback":                             strings.Replace(string(contents), "--sidecar-usage-policy=STRICT", "--sidecar-usage-policy=LEGACY_DEPRECATED_SLOW_EMBEDDED_FALLBACK", 1),
		"permissive sidecar download":                  strings.Replace(string(contents), "--download-sidecars=NEVER", "--download-sidecars=ALWAYS", 1),
		"extra job":                                    string(contents) + "\n  security:\n    runs-on: ubuntu-24.04\n",
	}
	for name, fixture := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if findings := validateCIWorkflow(fixture, selectedGoForTest(t)); len(findings) == 0 {
				t.Fatal("validateCIWorkflow findings = none, want non-empty")
			}
		})
	}
}

func TestCargoRequiredGatesMustBeActiveInTheirLifecycleOwner(t *testing.T) {
	contents, err := os.ReadFile(filepath.Join("..", "..", workflowRelativePath))
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(string(contents), "\n") {
		command := strings.TrimSpace(line)
		if !strings.HasPrefix(command, "HELOX_CARGO_") && command != `docker pull "$rust_image"` {
			continue
		}
		t.Run(command, func(t *testing.T) {
			// A shell comment inside a valid YAML run block must not satisfy a gate.
			fixture := strings.Replace(string(contents), line, "          # "+command, 1)
			if len(validateCIWorkflow(fixture, selectedGoForTest(t))) == 0 {
				t.Fatal("commented Cargo gate satisfied Required contract")
			}
		})
	}
}

func TestCargoIntegrationRejectsSkippedOrSubstitutedOwner(t *testing.T) {
	body, err := os.ReadFile(filepath.Join("..", "..", workflowRelativePath))
	if err != nil {
		t.Fatal(err)
	}
	source := string(body)
	const fetchStart = `haa_install_ci_client "$RUNNER_TEMP/helox-pnpm-project-test"` + "\n          haa_start_policy_helper\n          if haa_ci_suite go-cargo-tf; then\n          cargo_fetch_cli_log="
	const fetchEnd = `rm -- "$cargo_fetch_cli_log"` + "\n          fi # suite\n          haa_install_ci_client"
	for name, fixture := range map[string]string{
		"wrong step":                        strings.Replace(source, "- name: Install pinned runtime and run lifecycle integration", "- name: Cargo commands outside lifecycle owner", 1),
		"conditional step":                  strings.Replace(source, "- name: Install pinned runtime and run lifecycle integration", "- name: Install pinned runtime and run lifecycle integration\n        if: false", 1),
		"ignored failure":                   strings.Replace(source, "- name: Install pinned runtime and run lifecycle integration", "- name: Install pinned runtime and run lifecycle integration\n        continue-on-error: true", 1),
		"duplicate command":                 strings.Replace(source, `          docker pull "$rust_image"`, `          docker pull "$rust_image"`+"\n"+`          docker pull "$rust_image"`, 1),
		"fetch wrong client":                strings.Replace(source, fetchStart, strings.Replace(fetchStart, "helox-pnpm-project-test", "helox-sandbox-test", 1), 1),
		"fetch missing helper rebind":       strings.Replace(source, fetchStart, strings.Replace(fetchStart, "haa_start_policy_helper", "# haa_start_policy_helper", 1), 1),
		"fetch missing sandbox restoration": strings.Replace(source, fetchEnd, strings.Replace(fetchEnd, "haa_install_ci_client", "# haa_install_ci_client", 1), 1),
	} {
		t.Run(name, func(t *testing.T) {
			if fixture == source {
				t.Fatal("fixture unchanged")
			}
			if len(validateCIWorkflow(fixture, selectedGoForTest(t))) == 0 {
				t.Fatal("inactive or duplicate Cargo gate accepted")
			}
		})
	}
}

func TestCompiledFixtureConsumersRequirePackageSubshell(t *testing.T) {
	body, err := os.ReadFile(filepath.Join("..", "..", workflowRelativePath))
	if err != nil {
		t.Fatal(err)
	}
	source := string(body)
	if findings := validatePackageFixtureWorkingDirectories(source); len(findings) != 0 {
		t.Fatal(findings)
	}
	for command, directory := range map[string]string{uvPublicResolverIntegrationCommand: "internal/sandbox", cargoSourceIntegrationCommand: "internal/sandbox", uvSyncCLIIntegrationCommand: "internal/bootstrap", cargoFetchSelectionIntegrationCommand: "internal/sandbox", cargoFetchCLIIntegrationCommand: "internal/bootstrap"} {
		cd, end := "cd "+directory, ")"
		if command == cargoFetchSelectionIntegrationCommand || command == cargoFetchCLIIntegrationCommand {
			cd += " || exit"
			log := "cargo_fetch_selection_log"
			if command == cargoFetchCLIIntegrationCommand {
				log = "cargo_fetch_cli_log"
			}
			end += ` 2>&1 | tee "$` + log + `"`
		}
		scope := "          (\n            " + cd + "\n            " + command + "\n          " + end
		if strings.Count(source, scope) != 1 {
			t.Fatal("canonical fixture command has no unique package scope")
		}
		for name, replacement := range map[string]string{
			"missing cd":        "          (\n            " + command + "\n          )",
			"wrong cd":          strings.Replace(scope, "cd "+directory, "cd internal/cli", 1),
			"commented cd":      strings.Replace(scope, "cd "+directory, "# cd "+directory, 1),
			"outside subshell":  "          cd " + directory + "\n          (\n            " + command + "\n          )",
			"unscoped command":  "          " + command,
			"commented command": strings.Replace(scope, command, "# "+command, 1),
			"duplicate scope":   scope + "\n" + scope,
		} {
			t.Run(name+command, func(t *testing.T) {
				fixture := strings.Replace(source, scope, replacement, 1)
				if len(validateCIWorkflow(fixture, selectedGoForTest(t))) == 0 {
					t.Fatal("incorrect fixture cwd scope accepted")
				}
			})
		}
	}
}

func TestTerraformRequiredGatesRejectCommentsDuplicatesAndDisabledFlags(t *testing.T) {
	body, err := os.ReadFile(filepath.Join("..", "..", workflowRelativePath))
	if err != nil {
		t.Fatal(err)
	}
	source := string(body)
	for _, command := range []string{
		`HELOX_RUN_TERRAFORM_SOURCE_INTEGRATION=1 go test -v -timeout=3m ./internal/verification/terraformprovider -run '^TestPublicTerraformProviderSourceIntegration$'`,
		`HELOX_TERRAFORM_PROVIDER_INTEGRATION=1 /usr/libexec/heliopause/helox -test.v -test.timeout=5m -test.run '^TestLinuxTerraformProvider(Probe|Security)Integration$'`,
		`HELOX_TERRAFORM_INIT_INTEGRATION=1 /usr/libexec/heliopause/helox -test.v -test.timeout=10m -test.run '^TestLinuxTerraformInit(Integration|NegativeIntegration)$'`,
	} {
		if strings.Count(source, command) != 1 {
			t.Fatal("expected actual lifecycle command missing")
		}
		for name, fixture := range map[string]string{
			"comment":            strings.Replace(source, command, "# "+command, 1),
			"disabled":           strings.Replace(source, command, strings.Replace(command, "=1", "=0", 1), 1),
			"duplicate":          strings.Replace(source, command, command+"\n          "+command, 1),
			"substituted-target": strings.Replace(source, command, strings.Replace(command, "Integration", "OtherIntegration", 1), 1),
		} {
			t.Run(name+command, func(t *testing.T) {
				if len(validateCIWorkflow(fixture, selectedGoForTest(t))) == 0 {
					t.Fatal("inactive Terraform gate accepted")
				}
			})
		}
	}
}

func TestResponderReleaseRequiresActiveBuildAndManifestBinding(t *testing.T) {
	body, err := os.ReadFile(filepath.Join("..", "..", releaseWorkflowRelativePath))
	if err != nil {
		t.Fatal(err)
	}
	baseline := string(body)
	if findings := validateReleaseWorkflow(baseline, selectedGoForTest(t)); len(findings) != 0 {
		t.Fatal(findings)
	}
	for _, command := range []string{
		`CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -buildvcs=true -ldflags='-s -w' -o "$dist/haa-sandbox-responder" ./cmd/haa-sandbox-responder`,
		`--asset "$dist/haa-sandbox-responder"`,
	} {
		candidate := strings.Replace(baseline, command, "# omitted responder", 1)
		if candidate == baseline || len(validateReleaseWorkflow(candidate, selectedGoForTest(t))) == 0 {
			t.Fatal("missing responder build/binding accepted")
		}
	}
}

func selectedGoForTest(t *testing.T) string {
	t.Helper()
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	tools, err := readToolLock(filepath.Join(root, "scripts", "tools.lock.json"))
	if err != nil {
		t.Fatal(err)
	}
	owners, err := runtimeVersionOwners(root, tools)
	if err != nil {
		t.Fatal(err)
	}
	return owners["Go"]
}

func TestCargoFetchLogsRejectIncompleteExecution(t *testing.T) {
	body, err := os.ReadFile(filepath.Join("..", "..", workflowRelativePath))
	if err != nil {
		t.Fatal(err)
	}
	native := "    cargo_fetch_real_test.go:84: cargo_fetch_native inactive_optional=INCLUDED primary=NONE original_lock=ABSENT public_auth/quarantine/build=NOT_EXERCISED\n--- PASS: TestCargoPublicFetchOptionalSelectionIntegration (1.00s)\nPASS\n"
	cli := "    cargo_fetch_integration_test.go:117: cargo_fetch_cli case=cold-first-lock crates=1 required_checks=2 Policy=ALLOW compilation=NOT_RUN manifest=PRESERVED seconds=1.00\n" +
		"    cargo_fetch_integration_test.go:117: cargo_fetch_cli case=warm-existing-lock crates=1 required_checks=2 Policy=ALLOW compilation=NOT_RUN manifest=PRESERVED seconds=1.00\n" +
		"    cargo_fetch_integration_test.go:176: cargo_fetch_cli case=cache-tamper result=REFUSED original_controls/approval=PRESERVED\n" +
		"    cargo_fetch_integration_test.go:196: cargo_fetch_cli case=existing-build approved_dependencies=CONSUMED output=APPROVED_ELF seconds=1.00\n--- PASS: TestCargoPublicFetchCLIIntegration (4.00s)\nPASS\n"
	for label, original := range map[string]string{"selection": native, "cli": cli} {
		t.Run(label, func(t *testing.T) {
			// Execute the actual workflow consumer, rather than a copied log parser.
			lines := strings.Split(string(body), "\n")
			marker := `) 2>&1 | tee "$cargo_fetch_` + label + `_log"`
			var program []string
			capturing, found := false, false
			for i, line := range lines {
				if strings.TrimSpace(line) == marker && i+1 < len(lines) && strings.TrimSpace(lines[i+1]) == "awk '" {
					capturing, found = true, true
					continue
				}
				if !capturing || strings.TrimSpace(line) == "awk '" {
					continue
				}
				if strings.TrimSpace(line) == `' "$cargo_fetch_`+label+`_log"` {
					break
				}
				program = append(program, strings.TrimSpace(line))
			}
			if !found || len(program) == 0 {
				t.Fatal("actual Cargo fetch log guard is unavailable")
			}
			fixtures := map[string]string{
				"complete":       original,
				"empty":          "",
				"skip":           original + "--- SKIP: MissingPrerequisite (0.00s)\n",
				"failure":        original + "--- FAIL: RuntimeFailure (0.00s)\n",
				"no tests":       original + "testing: warning: no tests to run\n",
				"duplicate":      original + original,
				"foreign parent": strings.Replace(original, "--- PASS: TestCargoPublicFetch", "--- PASS: TestForeignCargoFetch", 1),
				"missing parent": strings.Split(original, "--- PASS:")[0],
			}
			if label == "selection" {
				fixtures["omitted optional"] = strings.Replace(original, "inactive_optional=INCLUDED", "inactive_optional=OMITTED", 1)
			} else {
				for _, name := range []string{"cold-first-lock", "warm-existing-lock", "cache-tamper", "existing-build"} {
					var kept []string
					for _, line := range strings.Split(original, "\n") {
						if !strings.Contains(line, "case="+name+" ") {
							kept = append(kept, line)
						}
					}
					fixtures["missing "+name] = strings.Join(kept, "\n")
				}
				fixtures["policy denied"] = strings.Replace(original, "Policy=ALLOW", "Policy=DENY", 1)
				fixtures["tamper allowed"] = strings.Replace(original, "result=REFUSED", "result=ALLOWED", 1)
				fixtures["unapproved output"] = strings.Replace(original, "output=APPROVED_ELF", "output=UNAPPROVED_ELF", 1)
			}
			for name, fixture := range fixtures {
				t.Run(name, func(t *testing.T) {
					command := exec.Command("awk", strings.Join(program, "\n"))
					command.Stdin = strings.NewReader(fixture)
					output, err := command.CombinedOutput()
					if (err == nil) != (name == "complete") {
						t.Fatalf("actual log guard error=%v output=%s", err, output)
					}
				})
			}
		})
	}
}

func TestGoTidyWorkflowRequiresBothCohortsAndUniqueCaseCensus(t *testing.T) {
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(filepath.Join(root, workflowRelativePath))
	if err != nil {
		t.Fatal(err)
	}
	original := string(body)
	selected := selectedGoForTest(t)
	if findings := validateCIWorkflow(original, selected); len(findings) != 0 {
		t.Fatal(findings)
	}
	for name, fixture := range map[string]string{
		"missing native parent":     strings.Replace(original, "|TidyProjectResolver)", ")", 1),
		"missing CLI parent":        strings.Replace(original, "|TidyCLI)", ")", 1),
		"native census missing":     strings.Replace(original, goTidyNativeCensus, "echo missing native census", 1),
		"CLI census missing":        strings.Replace(original, goTidyCLICensus, "echo missing CLI census", 1),
		"native duplicate accepted": strings.Replace(original, goTidyNativeCensus, strings.Replace(goTidyNativeCensus, "seen[fields[1]]++", "0", 1), 1),
		"CLI partial accepted":      strings.Replace(original, goTidyCLICensus, strings.Replace(goTidyCLICensus, "cases != 3", "cases != 2", 1), 1),
	} {
		t.Run(name, func(t *testing.T) {
			if len(validateCIWorkflow(fixture, selected)) == 0 {
				t.Fatal("incomplete tidy workflow accepted")
			}
		})
	}
}
