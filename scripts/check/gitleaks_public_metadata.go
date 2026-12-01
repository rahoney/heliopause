package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

// The scanner mistakes a public wheel MD5 and a public Ubuntu index MD5 for
// payment tokens. Match the complete original bytes and the exact findings.
const publicPygmentsMetadata = "tools/pipx/supply/pygments/metadata.json"
const publicUbuntuSnapshotMetadata = "tools/source-scanner/ubuntu-snapshot/20261128T000000Z/dists/noble-security/InRelease"

type publicMetadataSpec struct {
	sha256  string
	line    int
	columns []int
}

func publicMetadataFile(path string) (publicMetadataSpec, bool) {
	switch path {
	case publicPygmentsMetadata:
		return publicMetadataSpec{
			sha256: "330104a10adc8a587e3f98f4e207557125ca0c1d489e129334da5acb2b813a03",
			line:   1, columns: []int{3155, 3357},
		}, true
	case publicUbuntuSnapshotMetadata:
		return publicMetadataSpec{
			sha256: "a3849ffa5d069c5a6cc929dc55e1fd946aff6e3da4f97d88f20059b6b7d6d203",
			line:   426, columns: []int{3},
		}, true
	default:
		return publicMetadataSpec{}, false
	}
}

type publicMetadataFinding struct {
	RuleID, File, SymlinkFile, Commit          string
	StartLine, EndLine, StartColumn, EndColumn int
}

func (c *checker) runGitleaksWithPublicMetadata(step, executable string, arguments ...string) error {
	directory, err := os.MkdirTemp("", "helox-gitleaks-report-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(directory)
	report := filepath.Join(directory, "redacted.json")
	args := append(append([]string(nil), arguments...), "--report-format=json", "--report-path", report)
	output, scanErr := c.runCommandWithTimeout(step, 5*time.Minute, c.offlineEnvironment(), executable, args...)
	if scanErr == nil {
		return nil
	}
	var exitError *exec.ExitError
	if !errors.As(scanErr, &exitError) || exitError.ExitCode() != 1 || strings.Contains(strings.ToLower(output), "invalid configuration") {
		return scanErr
	}
	original := &checkFailure{class: findingFailure, step: step, detail: strings.TrimSpace(output)}
	body, err := readPublicMetadataBounded(report)
	if err != nil {
		return original
	}
	var findings []publicMetadataFinding
	if json.Unmarshal(body, &findings) != nil || len(findings) == 0 {
		return original
	}
	if err := c.verifyPublicMetadataFindings(findings); err != nil {
		return original
	}
	fmt.Fprintf(c.stdout, "[check] verified %d exact public metadata MD5 false positives; all scanner rules retained\n", len(findings))
	return nil
}

func readPublicMetadataBounded(filename string) ([]byte, error) {
	info, err := os.Lstat(filename)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > 1<<20 {
		return nil, errors.New("public metadata/report is not a bounded regular file")
	}
	file, err := os.Open(filename)
	if err != nil {
		return nil, err
	}
	body, readErr := io.ReadAll(io.LimitReader(file, (1<<20)+1))
	closeErr := file.Close()
	if readErr != nil || closeErr != nil || len(body) > 1<<20 {
		return nil, errors.Join(errors.New("public metadata/report read failed"), readErr, closeErr)
	}
	return body, nil
}

func (c *checker) verifyPublicMetadataFindings(findings []publicMetadataFinding) error {
	if len(findings) == 0 {
		return errors.New("public metadata findings missing")
	}
	type blob struct {
		path, commit string
	}
	groups := map[blob]map[int]bool{}
	for _, f := range findings {
		key := blob{path: filepath.ToSlash(f.File), commit: f.Commit}
		spec, found := publicMetadataFile(key.path)
		if !found || f.RuleID != "square-access-token" || f.SymlinkFile != "" || f.StartLine != spec.line || f.EndLine != spec.line || !slices.Contains(spec.columns, f.StartColumn) || f.EndColumn != f.StartColumn+32 {
			return errors.New("finding is outside exact public metadata")
		}
		if groups[key] == nil {
			groups[key] = map[int]bool{}
		}
		if groups[key][f.StartColumn] {
			return errors.New("duplicate public metadata finding")
		}
		groups[key][f.StartColumn] = true
	}
	for key, positions := range groups {
		spec, _ := publicMetadataFile(key.path)
		if len(positions) != len(spec.columns) {
			return errors.New("public metadata findings incomplete")
		}
		var body []byte
		var err error
		if key.commit == "" {
			body, err = readPublicMetadataBounded(filepath.Join(c.root, key.path))
		} else {
			if !regexp.MustCompile(`^[a-f0-9]{40}$`).MatchString(key.commit) {
				return errors.New("historical finding commit is invalid")
			}
			git, lookErr := exec.LookPath(executableName("git"))
			if lookErr != nil {
				return lookErr
			}
			var output string
			output, err = c.runCommandWithTimeout("Gitleaks exact public metadata blob", time.Minute, c.offlineEnvironment(), git, "show", key.commit+":"+key.path)
			body = []byte(output)
		}
		if err != nil {
			return err
		}
		digest := sha256.Sum256(body)
		if hex.EncodeToString(digest[:]) != spec.sha256 {
			return errors.New("public metadata original bytes differ")
		}
	}
	return nil
}
