package main

import "strings"

// The workflow invokes this one owner for Bun and PNPM. Keep the network,
// identity and retry bounds visible to the canonical workflow check.
func validateCIRuntimeSupplyScript(contents string) []string {
	required := []string{
		"set -euo pipefail",
		`case "$kind" in bun|pnpm)`,
		`sha=$(jq -er ".${kind}_tool.archive.sha256" scripts/runtimes.lock.json)`,
		`cache="$RUNNER_TEMP/haa-ci-$kind-$sha.archive"`,
		`if verify_archive "$cache"; then`,
		`verify_archive "$work/archive"`,
		`remaining=$((120 - (SECONDS - started)))`,
		`curl -q --fail --show-error --silent --verbose --location --proto '=https' --proto-redir '=https' --connect-timeout 15 --max-time "$remaining" --max-filesize "$size"`,
		`if ((attempt == 1 && status == 28))`,
		`grep -Eq '^curl: \(28\) Failed to connect to`,
		`trap cleanup EXIT`,
		`trap 'exit 124' TERM`,
	}
	var findings []string
	for _, command := range required {
		if strings.Count(contents, command) != 1 {
			findings = append(findings, "CI runtime supply owner requires one contract: "+command)
		}
	}
	if strings.Count(contents, `verify_archive "$output"`) != 2 {
		findings = append(findings, "CI runtime supply owner must reverify both copied outputs")
	}
	if strings.Contains(contents, "--retry ") || strings.Contains(contents, "--insecure") || strings.Contains(contents, "--retry-all-errors") {
		findings = append(findings, "CI runtime supply owner broadens network retry or TLS trust")
	}
	return findings
}

func validateCIRuntimePrefetch(contents string) []string {
	doc, err := parseWorkflow(contents)
	if err != nil {
		return nil
	}
	job := workflowMap(workflowMap(doc["jobs"])["gvisor-integration"])
	steps, _ := job["steps"].([]any)
	prefetch, setup, lifecycle, count := -1, -1, -1, 0
	var findings []string
	for index, raw := range steps {
		step := workflowMap(raw)
		switch step["name"] {
		case "Set up Go":
			setup = index
		case "Install pinned runtime and run lifecycle integration":
			lifecycle = index
		case "Prefetch exact Bun or PNPM archive before native build":
			count++
			prefetch = index
			if step["if"] != "${{ matrix.suite == 'bun' || matrix.suite == 'pnpm' }}" || workflowMap(step["env"])["HAA_RUNTIME_KIND"] != "${{ matrix.suite }}" || step["shell"] != "/bin/bash --noprofile --norc -e -u -o pipefail {0}" || step["continue-on-error"] != nil {
				findings = append(findings, "CI runtime prefetch requires the exact Bun/PNPM suite and strict shell")
			}
			run, _ := step["run"].(string)
			for _, command := range []string{
				"set -euo pipefail",
				`if [ "$HELOX_CI_CUDA_ONLY" = true ]; then exit 0; fi`,
				"go run ./scripts/generate-runtime-lock.go -check",
				`prefetch="$RUNNER_TEMP/haa-prefetch-$HAA_RUNTIME_KIND.archive"`,
				`timeout --signal=TERM --kill-after=5s 120s bash scripts/ci-runtime-supply.sh "$HAA_RUNTIME_KIND" "$prefetch"`,
				`rm -- "$prefetch"`,
			} {
				if strings.Count(run, command) != 1 {
					findings = append(findings, "CI runtime prefetch requires one command: "+command)
				}
			}
		}
	}
	if count != 1 || setup < 0 || lifecycle < 0 || prefetch <= setup || prefetch >= lifecycle {
		findings = append(findings, "CI runtime prefetch must precede the long native build once")
	}
	return findings
}
