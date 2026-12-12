package pypi

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"debug/elf"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	artifactpypi "github.com/rahoney/heliopause/internal/artifact/pypi"
	"github.com/rahoney/heliopause/internal/core/domain"
	"github.com/rahoney/heliopause/internal/core/ports"
	"github.com/rahoney/heliopause/internal/inspection/sourcewire"
	"github.com/rahoney/heliopause/internal/sandbox"
)

func TestPythonSourceReportBindsOriginalBytes(t *testing.T) {
	const run = "run_aaaaaaaaaaaaaaaaaaaaaaaaaa"
	subject := strings.Repeat("a", 64)
	file := artifactpypi.PythonSourceFile{Path: "example/main.py", Body: []byte("\xef\xbb\xbf# é\r\npass\n")}
	file.SHA256 = fmt.Sprintf("%x", sha256.Sum256(file.Body))
	for _, tc := range []struct {
		name, limit string
		mutate      func(*sourcewire.Report)
	}{
		{"complete", "", func(*sourcewire.Report) {}},
		{"other run", "S04_SOURCE_REPORT_INVALID", func(r *sourcewire.Report) { r.Run = "run_bbbbbbbbbbbbbbbbbbbbbbbbba" }},
		{"other profile", "S04_SOURCE_REPORT_INVALID", func(r *sourcewire.Report) { r.Profile = "other" }},
		{"missing member", "S04_SOURCE_REPORT_INVALID", func(r *sourcewire.Report) { r.Members = nil }},
		{"other member", "S04_SOURCE_REPORT_INVALID", func(r *sourcewire.Report) { r.Members[0].Key = strings.Repeat("a", 64) }},
		{"null findings", "S04_SOURCE_REPORT_INVALID", func(r *sourcewire.Report) { r.Members[0].Findings = nil }},
		{"unknown status", "S04_SOURCE_REPORT_INVALID", func(r *sourcewire.Report) { r.Members[0].Status = 200 }},
		{"unknown rule", "S04_SOURCE_REPORT_INVALID", func(r *sourcewire.Report) { r.Members[0].Findings[0].Rule = "unapproved" }},
		{"BOM boundary", "S04_SOURCE_REPORT_INVALID", func(r *sourcewire.Report) { r.Members[0].Findings[0].Bytes.Start = 0 }},
		{"UTF-8 split", "S04_SOURCE_REPORT_INVALID", func(r *sourcewire.Report) { r.Members[0].Findings[0].Bytes.Start = 6 }},
		{"CRLF split", "S04_SOURCE_REPORT_INVALID", func(r *sourcewire.Report) { r.Members[0].Findings[0].Bytes.Start = 8 }},
		{"past EOF", "S04_SOURCE_REPORT_INVALID", func(r *sourcewire.Report) { r.Members[0].Findings[0].Bytes.End = len(file.Body) + 1 }},
		{"short truncation", "S04_SOURCE_REPORT_INVALID", func(r *sourcewire.Report) { r.Members[0].Status = sourcewire.OutputIncomplete }},
		{"encoding with finding", "S04_SOURCE_REPORT_INVALID", func(r *sourcewire.Report) { r.Members[0].Status = sourcewire.EncodingIncomplete }},
		{"encoding incomplete", "S04_SOURCE_ENCODING_INCOMPLETE", func(r *sourcewire.Report) {
			r.Members[0].Status = sourcewire.EncodingIncomplete
			r.Members[0].Findings = []sourcewire.Finding{}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			finding := sourcewire.Finding{Rule: pythonSourceRule}
			finding.Bytes.Start, finding.Bytes.End = 9, 13
			report := pythonReport(run, subject, file.Path, file.Body)
			report.Members[0].Findings = []sourcewire.Finding{finding}
			tc.mutate(&report)
			count, first, limitation := verifyPythonSourceReport(pythonReportBytes(t, report), run, subject, []artifactpypi.PythonSourceFile{file})
			if limitation != tc.limit || (limitation != "" && (count != 0 || first != "")) {
				t.Fatalf("count=%d location=%q limitation=%q", count, first, limitation)
			}
			if limitation == "" && (count != 1 || !strings.Contains(first, "bytes 9 to 13") || strings.Contains(first, file.Path)) {
				t.Fatalf("location was not normalized: %q", first)
			}
		})
	}
	latin := []byte("#!/usr/bin/env python\r\n# coding: latin_1\r# \xc3\xa9\r")
	boundary, err := pythonSourceBoundary(latin)
	if err != nil || !boundary(len(latin)-2) {
		t.Fatal("a Latin-1 byte was treated as a UTF-8 continuation", err)
	}
}

func TestPythonSourceReportVerifiesEachRuleAndBindsItsEvidence(t *testing.T) {
	const run = "run_aaaaaaaaaaaaaaaaaaaaaaaaaa"
	subject := strings.Repeat("a", 64)
	body := []byte("fixture bytes")
	file := artifactpypi.PythonSourceFile{Path: "sample.py", Body: body, SHA256: fmt.Sprintf("%x", sha256.Sum256(body))}
	report := pythonReport(run, subject, file.Path, body)
	find := func(rule string, start, end int) sourcewire.Finding {
		f := sourcewire.Finding{Rule: rule}
		f.Bytes.Start, f.Bytes.End = start, end
		return f
	}
	verify := func() (int, string, string) {
		return verifyPythonSourceReport(pythonReportBytes(t, report), run, subject, []artifactpypi.PythonSourceFile{file})
	}
	rows := []sourcewire.Finding{find(pythonSourceRule, 0, 1), find("PYTHON_ENVIRONMENT_POST", 0, 2), find(pythonSourceRule, 2, 3), find("PYTHON_REMOTE_TEXT_EXECUTION", 3, 4), find("PYTHON_SERVICE_ENABLE", 4, 5)}
	report.Members[0].Findings = rows
	count, details, limit := verify()
	if count != len(rows) || limit != "" || !strings.Contains(details, pythonSourceRule+" v1 (medium), 2 matches") {
		t.Fatalf("unexpected multi-rule result: %d %q %q", count, details, limit)
	}
	for _, row := range rows {
		if !strings.Contains(details, row.Rule+" v1") {
			t.Fatalf("missing rule %q in %s", row.Rule, details)
		}
	}
	for _, bad := range [][]sourcewire.Finding{{rows[0], rows[0]}, {rows[1], rows[0]}, {rows[1], find("untrusted", 2, 3)}} {
		report.Members[0].Findings = bad
		if _, _, reason := verify(); reason != "S04_SOURCE_REPORT_INVALID" {
			t.Fatalf("accepted invalid rows: %+v", bad)
		}
	}
	report.Profile = strings.Replace(pythonSourceProfile, "rules-v2", "rules-v1", 1)
	report.Members[0].Findings = []sourcewire.Finding{}
	if _, _, reason := verify(); reason != "S04_SOURCE_REPORT_INVALID" {
		t.Fatal("old clean report satisfied new profile")
	}
}

func TestDistributionContentBindsWheelExtensionsBeforeExecution(t *testing.T) {
	ctx := context.Background()
	base, _, _ := consoleIntakeFixture(t)
	supply, _ := domain.NewSHA256Digest(strings.Repeat("b", 64))
	// Minimal ELF64 shared object with one writable/executable PT_LOAD.
	body := make([]byte, 120)
	copy(body, "\x7fELF\x02\x01\x01")
	order := binary.LittleEndian
	order.PutUint16(body[16:], uint16(elf.ET_DYN))
	order.PutUint16(body[18:], uint16(elf.EM_X86_64))
	order.PutUint32(body[20:], 1)
	order.PutUint64(body[32:], 64)
	order.PutUint16(body[52:], 64)
	order.PutUint16(body[54:], 56)
	order.PutUint16(body[56:], 1)
	order.PutUint32(body[64:], uint32(elf.PT_LOAD))
	order.PutUint32(body[68:], uint32(elf.PF_R|elf.PF_W|elf.PF_X))
	const extension = "example-1.0.data/platlib/example/native.abi3.so"
	for _, tc := range []struct {
		name    string
		extra   map[string]string
		status  domain.ExecutionStatus
		members int
		review  bool
	}{
		{"none", nil, domain.ExecutionCompleted, 0, false},
		{"unsupported", map[string]string{extension: "invalid"}, domain.ExecutionIncomplete, 1, false},
		{"review", map[string]string{extension: string(body), "example/other.abi3.so": "invalid"}, domain.ExecutionIncomplete, 2, true},
		{"wx", map[string]string{extension: string(body)}, domain.ExecutionCompleted, 1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			artifact := prerequisiteFixtureWheel(t, base.intakeRoot, "example", "py3-none-any", tc.extra, "")
			run := strings.Split(artifact.ContentHandle(), ":")[1]
			configured, err := base.WithDistributionContent(func(_ context.Context, input io.Reader) ([]byte, error) {
				if _, err := io.Copy(io.Discard, input); err != nil {
					return nil, err
				}
				return pythonReportBytes(t, pythonReport(run, artifact.Digest().String(), "example/__init__.py", []byte("pass\n"))), nil
			}, supply)
			if err != nil {
				t.Fatal(err)
			}
			var runner sandbox.PythonWheelRunner = panicWheelRunner{}
			wantDynamic := domain.ExecutionNotExecuted
			if tc.status == domain.ExecutionCompleted && !tc.review {
				runner = &wheelRunner{result: completedResult(t)}
				wantDynamic = domain.ExecutionCompleted
			}
			dynamic, err := NewDynamicInspector(runner)
			if err != nil {
				t.Fatal(err)
			}
			composite, err := NewCompositeInspector(configured, dynamic)
			if err != nil {
				t.Fatal(err)
			}
			checks, err := composite.ExpectedChecks(ctx, artifact, domain.CheckInspection)
			if err != nil || len(checks) != 5 || !checks[2].Required() || checks[2].ID().String() != "pypi-extension-elf" {
				t.Fatal("missing required ELF coverage", checks, err)
			}
			report, err := composite.Inspect(ctx, artifact)
			executions := report.Executions()
			if err != nil || len(executions) != len(checks) || executions[2].Status() != tc.status || executions[4].Status() != wantDynamic {
				t.Fatal("incorrect static or dynamic coverage", executions, err)
			}
			if (len(report.Findings()) != 0) != tc.review || tc.review && report.Findings()[0].Code() != "M13_BINARY_REVIEW" {
				t.Fatal("wrong extension finding", report.Findings())
			}
			proof := report.Evidence()[2]
			if proof.Digest() != artifact.Digest() || proof.Identity() != artifact.Identity() || proof.ProfileDigest() != checks[2].ProfileDigest() ||
				!strings.Contains(proof.Summary(), fmt.Sprintf(`"elf_members":%d`, tc.members)) || strings.Contains(proof.Summary(), extension) ||
				tc.review && !strings.Contains(proof.Summary(), `"writable_executable_programs":1`) {
				t.Fatal("incorrect extension evidence", proof.Summary())
			}
		})
	}
}

func TestRequiredPythonSourceCheckPrecedesWheelExecution(t *testing.T) {
	const member, source = "example/__init__.py", "pass\n"
	for _, tc := range []struct {
		name, limit string
		status      domain.ExecutionStatus
		finding     bool
	}{
		{"clean", "", domain.ExecutionCompleted, false},
		{"finding", "", domain.ExecutionCompleted, true},
		{"new rule", "", domain.ExecutionCompleted, true},
		{"syntax", "S04_SOURCE_PARSE_INCOMPLETE", domain.ExecutionIncomplete, false},
		{"encoding", "S04_SOURCE_ENCODING_INCOMPLETE", domain.ExecutionIncomplete, false},
		{"forged", "S04_SOURCE_REPORT_INVALID", domain.ExecutionIncomplete, false},
		{"unread", "S04_SOURCE_EXECUTION_INCOMPLETE", domain.ExecutionIncomplete, false},
		{"runner failure", "S04_SOURCE_EXECUTION_INCOMPLETE", domain.ExecutionIncomplete, false},
		{"missing image", "S04_SOURCE_IMAGE_UNAVAILABLE", domain.ExecutionIncomplete, false},
		{"unproven close", "S04_SOURCE_EXECUTION_INCOMPLETE", domain.ExecutionIncomplete, false},
		{"archive failure", "S04_SOURCE_ARCHIVE_UNAVAILABLE", domain.ExecutionNotExecuted, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			base, _, _ := consoleIntakeFixture(t)
			artifact := prerequisiteFixtureWheel(t, base.intakeRoot, "example", "py3-none-any", nil, "")
			run := strings.Split(artifact.ContentHandle(), ":")[1]
			subject := artifact.Digest().String()
			called := false
			supply, _ := domain.NewSHA256Digest(strings.Repeat("b", 64))
			configured, err := base.WithSourceContent(func(_ context.Context, input io.Reader) ([]byte, error) {
				called = true
				imageErr := &ports.ScannerImageError{Cause: errors.New("image unavailable")}
				if tc.name == "missing image" {
					return nil, imageErr
				}
				if tc.name == "unproven close" {
					return nil, errors.Join(imageErr, errors.New("close failed"))
				}
				report := pythonReport(run, subject, member, []byte(source))
				if tc.name == "unread" {
					return pythonReportBytes(t, report), nil
				}
				body, err := io.ReadAll(input)
				header := fmt.Sprintf(`{"schema":%q,"run":%q}`, sourcewire.Schema, run)
				metadata := fmt.Sprintf(`{"subject":%q,"member":%q,"language":"python","size":5}`, subject, member)
				var expected bytes.Buffer
				for _, frame := range []string{header, metadata} {
					expected.Write([]byte{0, 0, 0, byte(len(frame))})
					expected.WriteString(frame)
				}
				expected.WriteString(source)
				expected.Write([]byte{0, 0, 0, 0})
				if err != nil || !bytes.Equal(body, expected.Bytes()) {
					t.Fatal("scanner did not receive the v3 request with exact bytes", err)
				}
				switch tc.name {
				case "syntax":
					report.Members[0].Status = sourcewire.ParseIncomplete
				case "encoding":
					report.Members[0].Status = sourcewire.EncodingIncomplete
				case "finding", "new rule":
					finding := sourcewire.Finding{Rule: pythonSourceRule}
					if tc.name == "new rule" {
						finding.Rule = "PYTHON_ENVIRONMENT_POST"
					}
					finding.Bytes.End = 4
					report.Members[0].Findings = append(report.Members[0].Findings, finding)
				case "forged":
					report.Members[0].Key = subject
				case "runner failure":
					return pythonReportBytes(t, report), errors.New("observer failed")
				}
				return pythonReportBytes(t, report), nil
			}, supply)
			if err != nil {
				t.Fatal(err)
			}
			if tc.name == "archive failure" {
				artifact, err = domain.NewAcquiredArtifactWithDeclaredIntegrity(artifact.Identity(), artifact.Digest(), artifact.ContentHandle(), artifact.SizeBytes(), "sha256:"+strings.Repeat("c", 64))
				if err != nil {
					t.Fatal(err)
				}
			}
			_, report, err := configured.InspectWheel(ctx, artifact)
			var runner sandbox.PythonWheelRunner = panicWheelRunner{}
			wantDynamic := domain.ExecutionNotExecuted
			if tc.name == "clean" {
				runner = &wheelRunner{result: completedResult(t)}
				wantDynamic = domain.ExecutionCompleted
			}
			dynamic, dynamicErr := NewDynamicInspector(runner)
			if dynamicErr != nil {
				t.Fatal(dynamicErr)
			}
			composite, compositeErr := NewCompositeInspector(configured, dynamic)
			if compositeErr != nil {
				t.Fatal(compositeErr)
			}
			combined, combinedErr := composite.Inspect(ctx, artifact)
			if combinedErr != nil || len(combined.Executions()) != 3 || combined.Executions()[2].Status() != wantDynamic {
				t.Fatalf("unexpected dynamic check: %v, %v", combined.Executions(), combinedErr)
			}
			checks := report.Executions()
			declared, planErr := configured.ExpectedChecks(ctx, artifact, domain.CheckInspection)
			if err != nil || planErr != nil || len(checks) != 2 || len(declared) != 2 ||
				checks[1].ID() != declared[1].ID() || checks[1].ProfileDigest() != declared[1].ProfileDigest() ||
				!declared[1].Required() || checks[1].Status() != tc.status {
				t.Fatalf("archive and mandatory source results do not match their plan: %v, %v, %v", checks, err, planErr)
			}
			if limitation, _ := checks[1].LimitationCode(); limitation != tc.limit {
				t.Fatalf("limitation=%q want=%q", limitation, tc.limit)
			}
			if tc.name == "archive failure" {
				if called || len(report.Findings()) != 1 || report.Findings()[0].Code() != "M5_WHEEL_STATIC_INVALID" {
					t.Fatal("archive rejection was not retained")
				}
				return
			}
			if !called || (len(report.Findings()) != 0) != tc.finding {
				t.Fatalf("unexpected findings or transport use: %v %v", report.Findings(), called)
			}
			for _, evidence := range report.Evidence()[1:] {
				if evidence.Digest() != artifact.Digest() || evidence.ProfileDigest() != declared[1].ProfileDigest() {
					t.Fatal("source evidence lost the artifact or supply binding")
				}
			}
		})
	}
}

func pythonReport(run, subject, path string, body []byte) sourcewire.Report {
	key := sourcewire.MemberKey(run, subject, path, "python", fmt.Sprintf("%x", sha256.Sum256(body)))
	return sourcewire.Report{
		Schema: sourcewire.Schema, Profile: pythonSourceProfile, Run: run,
		Members: []sourcewire.Result{{Key: key, Findings: []sourcewire.Finding{}}},
	}
}

func pythonReportBytes(t *testing.T, report sourcewire.Report) []byte {
	t.Helper()
	payload, err := json.Marshal(report)
	if err != nil {
		t.Fatal(err)
	}
	return payload
}

func TestPythonSourceIncompleteDependencyPreventsGraphExecution(t *testing.T) {
	base, _, _ := consoleIntakeFixture(t)
	graph, acquired, prerequisite := prerequisiteGraphFixture(t, base.intakeRoot)
	supply, _ := domain.NewSHA256Digest(strings.Repeat("b", 64))
	configured, err := base.WithSourceContent(func(_ context.Context, input io.Reader) ([]byte, error) {
		body, err := io.ReadAll(input)
		if err != nil {
			return nil, err
		}
		for _, artifact := range acquired {
			name := artifact.Identity().Name()
			run := strings.Split(artifact.ContentHandle(), ":")[1]
			if !bytes.Contains(body, []byte(run)) {
				continue
			}
			report := pythonReport(run, artifact.Digest().String(), name+"/__init__.py", []byte("pass\n"))
			if artifact.Digest().String() == prerequisite.TargetDigest {
				report.Members[0].Status = sourcewire.ParseIncomplete
			}
			return pythonReportBytes(t, report), nil
		}
		return nil, errors.New("unexpected Run in graph")
	}, supply)
	if err != nil {
		t.Fatal(err)
	}
	runner := &prerequisiteRunner{t: t}
	dynamic, err := NewDynamicInspector(runner)
	if err != nil {
		t.Fatal(err)
	}
	composite, err := NewCompositeInspector(configured, dynamic)
	if err != nil {
		t.Fatal(err)
	}
	reports, err := composite.InspectGraph(context.Background(), graph, acquired)
	if err != nil || len(reports) != 2 || len(runner.calls) != 0 {
		t.Fatalf("incomplete graph reached dynamic inspection: %v, %v", runner.calls, err)
	}
	for node, report := range reports {
		checks := report.Executions()
		if len(checks) != 3 || checks[2].Status() != domain.ExecutionNotExecuted {
			t.Fatalf("node %v lacks a skipped dynamic result: %v", node, checks)
		}
		limit, _ := checks[1].LimitationCode()
		if node == graph.Primary() && limit != "" || node != graph.Primary() && limit != "S04_SOURCE_PARSE_INCOMPLETE" {
			t.Fatalf("node %v source limitation=%q", node, limit)
		}
	}
}

func TestPythonSourceSdistGraphKeepsBothChecksAndDiagnostic(t *testing.T) {
	base, _, _ := consoleIntakeFixture(t)
	const member = "example-1.0/example/__init__.py"
	for _, withSource := range []bool{true, false} {
		var body bytes.Buffer
		compressed := gzip.NewWriter(&body)
		archive := tar.NewWriter(compressed)
		files := map[string]string{
			"example-1.0/PKG-INFO":       "Name: example\nVersion: 1.0\n",
			"example-1.0/pyproject.toml": "[build-system]\nrequires = [\"wheel\"]\nbuild-backend = \"backend\"\n",
			"example-1.0/config.h":       "/* outside the Python source profile */\n",
		}
		if withSource {
			files[member] = "pass\n"
		}
		for name, data := range files {
			if err := archive.WriteHeader(&tar.Header{Name: name, Mode: 0600, Size: int64(len(data)), Format: tar.FormatPAX, PAXRecords: map[string]string{"comment": "fixture"}}); err != nil {
				t.Fatal(err)
			}
			if _, err := io.WriteString(archive, data); err != nil {
				t.Fatal(err)
			}
		}
		if err := errors.Join(archive.Close(), compressed.Close()); err != nil {
			t.Fatal(err)
		}
		run, _ := domain.NewRunID()
		directory := filepath.Join(base.intakeRoot, run.String())
		if err := os.Mkdir(directory, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(directory, "filename"), []byte("example-1.0.tar.gz"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(directory, "sdist.tar.gz"), body.Bytes(), 0600); err != nil {
			t.Fatal(err)
		}
		source, _ := domain.NewSourceID("pypi")
		identity, _ := domain.NewResolvedArtifactIdentity(source, "example", "1.0", "sdist")
		digest, _ := domain.NewSHA256Digest(fmt.Sprintf("%x", sha256.Sum256(body.Bytes())))
		artifact, err := domain.NewAcquiredArtifactWithDeclaredIntegrity(identity, digest, "intake:"+run.String()+":sdist", uint64(body.Len()), "sha256:"+digest.String())
		if err != nil {
			t.Fatal(err)
		}
		calls := 0
		supply, _ := domain.NewSHA256Digest(strings.Repeat("b", 64))
		configured, err := base.WithSourceContent(func(_ context.Context, input io.Reader) ([]byte, error) {
			calls++
			if _, err := io.Copy(io.Discard, input); err != nil {
				return nil, err
			}
			return pythonReportBytes(t, pythonReport(run.String(), digest.String(), member, []byte("pass\n"))), nil
		}, supply)
		if err != nil {
			t.Fatal(err)
		}
		composite := CompositeInspector{static: configured}
		_, report, err := composite.inspectGraphStatic(context.Background(), artifact)
		checks, diagnostics := report.Executions(), report.Diagnostics()
		if err != nil || len(checks) != 2 || checks[1].Status() != domain.ExecutionCompleted ||
			len(diagnostics) != 1 || diagnostics[0].Cause() != domain.InspectionDiagnosticSdistDynamicUnavailable ||
			(calls == 1) != withSource {
			t.Fatalf("sdist source or graph diagnostic lost (with source=%v): %v, %v, %v", withSource, checks, diagnostics, err)
		}
	}
}
