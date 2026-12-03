package main

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestCIRuntimeSupplyFailureRecoveryAndCache(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("hosted Linux supply fixture uses GNU timeout/stat/sha256sum")
	}
	for _, kind := range []string{"bun", "pnpm"} {
		t.Run(kind+"-connect-then-success", func(t *testing.T) {
			fixture := newRuntimeSupplyFixture(t, kind)
			output, err := fixture.run("connect-then-success", "120s", "first.archive")
			if err != nil || !strings.Contains(output, "curl: (28) Failed to connect") || !strings.Contains(output, "attempt=2") || strings.Contains(output, "private-token") {
				t.Fatalf("recovery output=%q err=%v", output, err)
			}
			fixture.assertCalls(t, 2)
			fixture.assertArchive(t, "first.archive")
			output, err = fixture.run("http-failure", "120s", "second.archive")
			if err != nil || !strings.Contains(output, "verified job cache hit") {
				t.Fatalf("cache hit output=%q err=%v", output, err)
			}
			fixture.assertCalls(t, 2)
			fixture.assertArchive(t, "second.archive")
			if err := os.WriteFile(fixture.cache, []byte("corrupt"), 0600); err != nil {
				t.Fatal(err)
			}
			output, err = fixture.run("success", "120s", "third.archive")
			if err != nil || !strings.Contains(output, "invalid job cache discarded") || !strings.Contains(output, "attempt=1") {
				t.Fatalf("corrupt cache output=%q err=%v", output, err)
			}
			fixture.assertCalls(t, 3)
			fixture.assertArchive(t, "third.archive")
		})
	}
	for _, tc := range []struct {
		name, mode, want string
		calls, exitCode  int
	}{
		{"persistent-connect", "connect-failure", "curl: (28) Failed to connect", 2, 28},
		{"http-is-not-retried", "http-failure", "curl: (22)", 1, 22},
		{"wrong-bytes", "wrong-bytes", "archive size/SHA256 differs", 1, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := newRuntimeSupplyFixture(t, "bun")
			output, err := fixture.run(tc.mode, "120s", "failed.archive")
			if err == nil || !strings.Contains(output, tc.want) || strings.Contains(output, "private-token") {
				t.Fatalf("failure output=%q err=%v", output, err)
			}
			if tc.name != "wrong-bytes" && !strings.Contains(output, "curl 8.5.0 fake") {
				t.Fatalf("failure lost curl version diagnostic: %q", output)
			}
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ExitCode() != tc.exitCode {
				t.Fatalf("exit=%v want=%d", err, tc.exitCode)
			}
			fixture.assertCalls(t, tc.calls)
			fixture.assertNoTemporary(t)
			if _, err := os.Lstat(filepath.Join(fixture.runner, "failed.archive")); !os.IsNotExist(err) {
				t.Fatalf("failed output remains: %v", err)
			}
		})
	}
	t.Run("total-timeout-cleans-partial", func(t *testing.T) {
		fixture := newRuntimeSupplyFixture(t, "bun")
		output, err := fixture.run("slow", "1s", "timed.archive")
		if err == nil {
			t.Fatalf("timeout output=%q err=%v", output, err)
		}
		var exit *exec.ExitError
		if !errors.As(err, &exit) || exit.ExitCode() != 124 {
			t.Fatalf("timeout exit=%v", err)
		}
		fixture.assertNoTemporary(t)
		if _, err := os.Lstat(filepath.Join(fixture.runner, "timed.archive")); !os.IsNotExist(err) {
			t.Fatalf("timed output remains: %v", err)
		}
		if _, err := os.Lstat(fixture.cache); !os.IsNotExist(err) {
			t.Fatalf("timed cache remains: %v", err)
		}
	})
}

type runtimeSupplyFixture struct {
	root, runner, payload, calls, cache, kind string
	body                                      []byte
}

func newRuntimeSupplyFixture(t *testing.T, kind string) runtimeSupplyFixture {
	t.Helper()
	root := t.TempDir()
	runner := filepath.Join(root, "runner")
	fakeBin := filepath.Join(root, "bin")
	for _, path := range []string{runner, fakeBin, filepath.Join(root, "scripts")} {
		if err := os.Mkdir(path, 0700); err != nil {
			t.Fatal(err)
		}
	}
	body := []byte("exact pinned archive fixture\n")
	digest := sha256.Sum256(body)
	sha := hex.EncodeToString(digest[:])
	lock := fmt.Sprintf(`{"bun_tool":{"archive":{"url":"https://github.com/oven-sh/bun/releases/download/bun-v1.4.4/bun-linux-x64.zip","size":%d,"sha256":"%s"}},"pnpm_tool":{"archive":{"url":"https://github.com/pnpm/pnpm/releases/download/v12.15.0/pnpm-linux-x64.tar.gz","size":%d,"sha256":"%s"}}}`, len(body), sha, len(body), sha)
	if err := os.WriteFile(filepath.Join(root, "scripts", "runtimes.lock.json"), []byte(lock), 0600); err != nil {
		t.Fatal(err)
	}
	payload := filepath.Join(root, "payload")
	if err := os.WriteFile(payload, body, 0600); err != nil {
		t.Fatal(err)
	}
	fake := `#!/bin/bash
set -euo pipefail
if [[ ${1-} == -V ]]; then printf 'curl 8.5.0 fake\n'; exit 0; fi
output=
while (( $# )); do
  if [[ $1 == --output ]]; then output=$2; shift 2; else shift; fi
done
test -n "$output"
printf x >> "$HAA_FAKE_CALLS"
case "$HAA_FAKE_MODE" in
  connect-then-success) if [[ $(wc -c < "$HAA_FAKE_CALLS") == 1 ]]; then mode=connect-failure; else mode=success; fi ;;
  *) mode=$HAA_FAKE_MODE ;;
esac
case "$mode" in
  connect-failure)
    printf partial > "$output"
    printf '%s\n' '*   Trying 192.0.2.1:443...' '< Location: https://example.invalid/?token=private-token' 'curl: (28) Failed to connect to github.com port 443 after 15003 ms: Timeout was reached' >&2
    exit 28 ;;
  http-failure)
    printf partial > "$output"
    printf '%s\n' 'curl: (22) The requested URL returned error: 503' >&2
    exit 22 ;;
  wrong-bytes) printf wrong > "$output" ;;
  slow) printf partial > "$output"; sleep 3 ;;
  success) cp -- "$HAA_PAYLOAD" "$output" ;;
esac
`
	if err := os.WriteFile(filepath.Join(fakeBin, "curl"), []byte(fake), 0700); err != nil {
		t.Fatal(err)
	}
	return runtimeSupplyFixture{root: root, runner: runner, payload: payload, calls: filepath.Join(root, "calls"), cache: filepath.Join(runner, "haa-ci-"+kind+"-"+sha+".archive"), kind: kind, body: body}
}

func (f runtimeSupplyFixture) run(mode, limit, name string) (string, error) {
	script, _ := filepath.Abs(filepath.Join("..", "ci-runtime-supply.sh"))
	cmd := exec.Command("timeout", "--signal=TERM", "--kill-after=1s", limit, "bash", script, f.kind, filepath.Join(f.runner, name))
	cmd.Dir = f.root
	cmd.Env = append(os.Environ(), "PATH="+filepath.Join(f.root, "bin")+":"+os.Getenv("PATH"), "RUNNER_TEMP="+f.runner, "HAA_FAKE_MODE="+mode, "HAA_FAKE_CALLS="+f.calls, "HAA_PAYLOAD="+f.payload)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func (f runtimeSupplyFixture) assertCalls(t *testing.T, want int) {
	t.Helper()
	body, err := os.ReadFile(f.calls)
	if err != nil || len(body) != want {
		t.Fatalf("curl calls=%d want=%d err=%v", len(body), want, err)
	}
}

func (f runtimeSupplyFixture) assertNoTemporary(t *testing.T) {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join(f.runner, "haa-ci-"+f.kind+"-fetch.*"))
	if err != nil || len(paths) != 0 {
		t.Fatalf("supply temporary directories remain: %v, %v", paths, err)
	}
}

func (f runtimeSupplyFixture) assertArchive(t *testing.T, name string) {
	t.Helper()
	body, err := os.ReadFile(filepath.Join(f.runner, name))
	if err != nil || string(body) != string(f.body) {
		t.Fatalf("archive %s differs: %v", name, err)
	}
}

func TestCIRuntimeSupplyOwnerGuardRejectsLostBounds(t *testing.T) {
	body, err := os.ReadFile(filepath.Join("..", "ci-runtime-supply.sh"))
	if err != nil {
		t.Fatal(err)
	}
	baseline := string(body)
	if findings := validateCIRuntimeSupplyScript(baseline); len(findings) != 0 {
		t.Fatal(findings)
	}
	for name, old := range map[string]string{
		"curlrc":         "curl -q --fail",
		"dial-bound":     "--connect-timeout 15",
		"body-bound":     `--max-filesize "$size"`,
		"total-bound":    `remaining=$((120 - (SECONDS - started)))`,
		"cache-identity": `if verify_archive "$cache"; then`,
		"fresh-identity": `verify_archive "$work/archive"`,
		"retry-class":    `if ((attempt == 1 && status == 28))`,
	} {
		t.Run(name, func(t *testing.T) {
			candidate := strings.Replace(baseline, old, "REMOVED", 1)
			if candidate == baseline || len(validateCIRuntimeSupplyScript(candidate)) == 0 {
				t.Fatal("supply contract mutation was admitted")
			}
		})
	}
}

func TestCIRuntimePrefetchRejectsMissingOrUnboundedStep(t *testing.T) {
	body, err := os.ReadFile(filepath.Join("..", "..", workflowRelativePath))
	if err != nil {
		t.Fatal(err)
	}
	baseline := string(body)
	if findings := validateCIRuntimePrefetch(baseline); len(findings) != 0 {
		t.Fatal(findings)
	}
	for name, old := range map[string]string{
		"suite-selection": `matrix.suite == 'bun' || matrix.suite == 'pnpm'`,
		"total-bound":     `120s bash scripts/ci-runtime-supply.sh "$HAA_RUNTIME_KIND" "$prefetch"`,
		"lock-check":      `go run ./scripts/generate-runtime-lock.go -check`,
		"output-cleanup":  `rm -- "$prefetch"`,
	} {
		t.Run(name, func(t *testing.T) {
			candidate := strings.Replace(baseline, old, "REMOVED", 1)
			if candidate == baseline || len(validateCIRuntimePrefetch(candidate)) == 0 {
				t.Fatal("missing runtime prefetch guard was admitted")
			}
		})
	}
}
