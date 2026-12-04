package githubrelease

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rahoney/heliopause/internal/core/domain"
	"github.com/rahoney/heliopause/internal/inspection/content"
	"github.com/rahoney/heliopause/internal/policy"
	verification "github.com/rahoney/heliopause/internal/verification/githubrelease"
)

func TestStandaloneReleaseELFCoverageAndPolicy(t *testing.T) {
	for _, sample := range []struct {
		name, filename, fault string
		memberCount           int
		flagged               bool
		status                domain.ExecutionStatus
		decision              domain.Decision
	}{
		{"plain ZIP", "tool.zip", "", 0, false, domain.ExecutionCompleted, domain.DecisionAllow},
		{"ELF in ZIP", "tool.zip", "", 1, false, domain.ExecutionCompleted, domain.DecisionAllow},
		{"ELF in TAR", "tool.tar.gz", "", 1, true, domain.ExecutionCompleted, domain.DecisionManualReview},
		{"TAR split across gzip members", "tool.tar.gz", "split-gzip", 1, false, domain.ExecutionCompleted, domain.DecisionAllow},
		{"other architecture in ZIP", "tool.zip", "architecture", 1, false, domain.ExecutionIncomplete, domain.DecisionManualReview},
		{"late ZIP CRC", "tool.zip", "crc", 0, true, domain.ExecutionNotExecuted, domain.DecisionBlock},
		{"late gzip trailer", "tool.tar.gz", "crc", 0, true, domain.ExecutionNotExecuted, domain.DecisionBlock},
		{"different archive SHA", "tool.zip", "different-sha", 0, false, domain.ExecutionNotExecuted, domain.DecisionBlock},
		{"standalone ELF", "tool", "", 1, false, domain.ExecutionCompleted, domain.DecisionAllow},
		{"standalone ELF with risk", "tool", "", 1, true, domain.ExecutionCompleted, domain.DecisionManualReview},
	} {
		t.Run(sample.name, func(t *testing.T) {
			ctx := context.Background()
			var elf []byte
			if sample.memberCount != 0 || sample.fault != "" {
				elf = releaseELFFixture(sample.flagged)
			}
			if sample.fault == "architecture" {
				binary.LittleEndian.PutUint16(elf[18:], 183)
			}
			body := standaloneFixture(t, sample.filename, elf)
			if sample.fault == "split-gzip" {
				body = splitGzipFixture(t, body)
			}
			if sample.fault == "crc" {
				if strings.HasSuffix(sample.filename, ".zip") {
					body[bytes.Index(body, []byte("fixture text"))] = 'X'
				} else {
					body[len(body)-8] ^= 0xff
				}
			}
			digest := fmt.Sprintf("%x", sha256.Sum256(body))
			if sample.fault == "different-sha" {
				digest = strings.Repeat("a", 64)
			}
			root := t.TempDir()
			run, _ := domain.NewRunID()
			asset := filepath.Join(root, run.String(), "asset")
			if err := os.MkdirAll(filepath.Dir(asset), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(asset, body, 0o600); err != nil {
				t.Fatal(err)
			}
			source, _ := domain.NewSourceID("github-release")
			identity, _ := domain.NewResolvedArtifactIdentity(source, "owner-repo", "v1", sample.filename)
			sha, _ := domain.NewSHA256Digest(digest)
			artifact, err := domain.NewAcquiredArtifactWithDeclaredIntegrity(identity, sha, "intake:"+run.String()+":github-release", uint64(len(body)), "sha256:"+digest)
			if err != nil {
				t.Fatal(err)
			}
			if sample.fault == "split-gzip" {
				legacy, _ := NewStaticInspector(root)
				report, err := legacy.Inspect(ctx, artifact)
				if err != nil || len(report.Findings()) != 0 {
					t.Fatal("baseline rejected the tar stream across valid gzip members", err)
				}
			}
			static, err := NewBinaryStaticInspector(root)
			if err != nil {
				t.Fatal(err)
			}
			dynamic, _ := NewDynamicInspector(githubFakeSandbox{result(t, domain.SandboxCompleted, "", nil)})
			inspector, err := NewCompositeInspector(static, dynamic)
			if err != nil {
				t.Fatal(err)
			}
			inspection, err := inspector.Inspect(ctx, artifact)
			if err != nil {
				t.Fatal(err)
			}
			var coverage, signals domain.Evidence
			var status domain.ExecutionStatus
			for _, fact := range inspection.Evidence() {
				switch fact.CheckID().String() {
				case content.ReleaseELFCoverage:
					coverage = fact
				case content.ReleaseELFSignals:
					signals = fact
				}
			}
			for _, check := range inspection.Executions() {
				if check.ID().String() == content.ReleaseELFCoverage {
					status = check.Status()
				}
			}
			if status != sample.status || !strings.Contains(coverage.Summary(), fmt.Sprintf(`"elf_members":%d`, sample.memberCount)) || coverage.Summary() != signals.Summary() || strings.Contains(coverage.Summary(), "hidden.dat") {
				t.Fatalf("unexpected ELF inventory %s, %s", status, coverage.Summary())
			}
			if err := content.ValidateReleaseELFApproval(coverage, signals, sample.filename == "tool"); (err == nil) != (sample.decision == domain.DecisionAllow) {
				t.Fatal("retained proof differs from ELF coverage", err)
			}
			if sample.status == domain.ExecutionNotExecuted {
				for _, finding := range inspection.Findings() {
					if finding.Code() == "M13_BINARY_REVIEW" {
						t.Fatal("partial member findings escaped static rejection")
					}
				}
			}
			verify := verification.IntegrityVerifier{}
			verified, err := verify.Verify(ctx, artifact)
			if err != nil {
				t.Fatal(err)
			}
			verificationPlan, err := verify.ExpectedChecks(ctx, artifact, domain.CheckVerification)
			if err != nil {
				t.Fatal(err)
			}
			inspectionPlan, err := inspector.ExpectedChecks(ctx, artifact, domain.CheckInspection)
			if err != nil {
				t.Fatal(err)
			}
			plan, err := domain.NewCheckPlan(run, artifact, append(verificationPlan, inspectionPlan...))
			if err != nil {
				t.Fatal(err)
			}
			var references []domain.EvidenceReference
			for _, fact := range append(verified.Evidence(), inspection.Evidence()...) {
				ref, err := domain.NewEvidenceReference(fact.ID(), "evidence:"+run.String()+":"+fact.ID().String())
				if err != nil {
					t.Fatal(err)
				}
				references = append(references, ref)
			}
			input, err := domain.NewPolicyInput(run, artifact, verified, inspection, references, plan)
			if err != nil {
				t.Fatal(err)
			}
			decision, err := (policy.M6{}).Evaluate(input)
			if err != nil || decision.Decision() != sample.decision {
				t.Fatalf("M6 decision %v, want %v, error %v", decision.Decision(), sample.decision, err)
			}
		})
	}
}

func TestStandaloneReleaseELFBeyondArchiveMemberLimit(t *testing.T) {
	root := t.TempDir()
	run, _ := domain.NewRunID()
	asset := filepath.Join(root, run.String(), "asset")
	if err := os.MkdirAll(filepath.Dir(asset), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(asset, releaseELFFixture(false), 0o600); err != nil {
		t.Fatal(err)
	}
	const size = archiveFileLimit + 1
	if err := os.Truncate(asset, size); err != nil {
		t.Fatal(err)
	}
	file, err := os.Open(asset)
	if err != nil {
		t.Fatal(err)
	}
	hash := sha256.New()
	_, readErr := io.Copy(hash, file)
	if err := errors.Join(readErr, file.Close()); err != nil {
		t.Fatal(err)
	}
	sum, _ := domain.NewSHA256Digest(fmt.Sprintf("%x", hash.Sum(nil)))
	source, _ := domain.NewSourceID("github-release")
	identity, _ := domain.NewResolvedArtifactIdentity(source, "owner-repo", "v1", "standalone")
	artifact, err := domain.NewAcquiredArtifact(identity, sum, "intake:"+run.String()+":github-release", size)
	if err != nil {
		t.Fatal(err)
	}
	inspector, _ := NewBinaryStaticInspector(root)
	report, err := inspector.Inspect(context.Background(), artifact)
	if err != nil || len(report.Evidence()) != 3 || content.ValidateReleaseELFApproval(report.Evidence()[1], report.Evidence()[2], true) != nil {
		t.Fatal("standalone ELF inherited the smaller archive member bound", err)
	}
}

func releaseELFFixture(flagged bool) []byte {
	body := make([]byte, 128)
	copy(body, []byte{0x7f, 'E', 'L', 'F', 2, 1, 1})
	order := binary.LittleEndian
	order.PutUint16(body[16:], 2)
	order.PutUint16(body[18:], 62)
	order.PutUint32(body[20:], 1)
	order.PutUint64(body[32:], 64)
	order.PutUint16(body[52:], 64)
	order.PutUint16(body[54:], 56)
	order.PutUint16(body[56:], 1)
	order.PutUint16(body[58:], 64)
	order.PutUint32(body[64:], 1)
	order.PutUint32(body[68:], 5)
	if flagged {
		order.PutUint32(body[68:], 7)
	}
	order.PutUint64(body[96:], uint64(len(body)))
	order.PutUint64(body[104:], uint64(len(body)))
	return body
}

func splitGzipFixture(t *testing.T, compressed []byte) []byte {
	t.Helper()
	reader, err := gzip.NewReader(bytes.NewReader(compressed))
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := io.ReadAll(reader)
	if err := errors.Join(err, reader.Close()); err != nil {
		t.Fatal(err)
	}
	var output bytes.Buffer
	for _, member := range [][]byte{decoded[:64], decoded[64:]} {
		writer := gzip.NewWriter(&output)
		if _, err := writer.Write(member); err != nil {
			t.Fatal(err)
		}
		if err := writer.Close(); err != nil {
			t.Fatal(err)
		}
	}
	return output.Bytes()
}

func standaloneFixture(t *testing.T, filename string, elf []byte) []byte {
	t.Helper()
	type fixtureEntry struct {
		name string
		body []byte
	}
	var entries []fixtureEntry
	if len(elf) != 0 {
		entries = append(entries, fixtureEntry{"hidden.dat", elf})
	}
	entries = append(entries, fixtureEntry{"readme.txt", []byte("fixture text")})
	var archive bytes.Buffer
	switch {
	case strings.HasSuffix(filename, ".zip"):
		writer := zip.NewWriter(&archive)
		for _, entry := range entries {
			header := &zip.FileHeader{Name: entry.name, Method: zip.Store}
			header.SetMode(0o644)
			file, err := writer.CreateHeader(header)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := file.Write(entry.body); err != nil {
				t.Fatal(err)
			}
		}
		if err := writer.Close(); err != nil {
			t.Fatal(err)
		}
	case strings.HasSuffix(filename, ".tar.gz"):
		compress := gzip.NewWriter(&archive)
		writer := tar.NewWriter(compress)
		for _, entry := range entries {
			if err := writer.WriteHeader(&tar.Header{Name: entry.name, Mode: 0o644, Size: int64(len(entry.body)), Typeflag: tar.TypeReg}); err != nil {
				t.Fatal(err)
			}
			if _, err := writer.Write(entry.body); err != nil {
				t.Fatal(err)
			}
		}
		if err := writer.Close(); err != nil {
			t.Fatal(err)
		}
		if err := compress.Close(); err != nil {
			t.Fatal(err)
		}
	default:
		return elf
	}
	return archive.Bytes()
}
