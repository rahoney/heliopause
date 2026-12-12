package cargo

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	artifactcargo "github.com/rahoney/heliopause/internal/artifact/cargo"
	"github.com/rahoney/heliopause/internal/core/domain"
	"github.com/rahoney/heliopause/internal/inspection/sourcewire"
)

func TestCargoProjectSourceUsesVerifiedMembersAndBindsReports(t *testing.T) {
	ctx := context.Background()
	root := sourceIntake(t)
	const code = "fn main() {}"
	first, a := sourceCrateFixture(t, root, "first", map[string]string{"src/lib.rs": code, "build.rs": code, "native.c": "included"})
	second, b := sourceCrateFixture(t, root, "second", map[string]string{"src/lib.rs": code, "README.txt": "included"})
	firstID, _ := domain.ProjectDependencyNodeID(a.Identity())
	secondID, _ := domain.ProjectDependencyNodeID(b.Identity())
	acquired := map[domain.DependencyNodeID]domain.AcquiredArtifact{secondID: b, firstID: a}
	target, _ := domain.NewInstallTarget(root)
	install, _ := domain.NewInstallContext(target)
	control, _ := domain.NewProjectControlDigest("Cargo.lock", a.Digest())
	snapshot, err := domain.NewProjectDependencySnapshot(install, artifactcargo.Source(), []domain.ProjectControlDigest{control}, []domain.ResolvedArtifact{second, first}, a.Digest())
	if err != nil {
		t.Fatal(err)
	}
	base, err := NewStaticInspector(root)
	if err != nil {
		t.Fatal(err)
	}
	supply, err := domain.NewSHA256Digest(strings.Repeat("1", 64))
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name                string
		limitation          string
		firstAlsoIncomplete bool
		finding             bool
	}{
		{name: "clean"},
		{name: "bound-finding", finding: true},
		{name: "encoding-incomplete", limitation: "S04_CARGO_SOURCE_MEMBER_INCOMPLETE"},
		{name: "wrong-subject", limitation: "S04_CARGO_SOURCE_REPORT_INVALID", firstAlsoIncomplete: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			calls := 0
			inspector, err := base.WithSourceContent(func(_ context.Context, r io.Reader) ([]byte, error) {
				if _, ok := r.(io.ReadCloser); !ok {
					t.Fatalf("protected source scanner requires closeable input, got %T", r)
				}
				calls++
				var request struct{ Schema, Run string }
				readSourceFrame(t, r, &request)
				if _, err := domain.ParseRunID(request.Run); err != nil || request.Schema != sourcewire.Schema {
					t.Fatalf("invalid scanner request: %+v, %v", request, err)
				}
				result := sourcewire.Report{Schema: request.Schema, Run: request.Run, Profile: rustSourceProfile}
				for _, expected := range []struct{ subject, path string }{
					{a.Digest().String(), "build.rs"}, {a.Digest().String(), "src/lib.rs"}, {b.Digest().String(), "src/lib.rs"},
				} {
					var member struct {
						Subject, Member, Language string
						Size                      int
					}
					readSourceFrame(t, r, &member)
					if member.Subject != expected.subject || member.Member != expected.path || member.Language != "rust" || member.Size != len(code) {
						t.Fatalf("unexpected scanner member: %+v", member)
					}
					body := make([]byte, member.Size)
					if _, err := io.ReadFull(r, body); err != nil || string(body) != code {
						t.Fatalf("scanner did not get exact bytes: %v", err)
					}
					key := sourcewire.MemberKey(request.Run, member.Subject, member.Member, member.Language, fmt.Sprintf("%x", sha256.Sum256(body)))
					result.Members = append(result.Members, sourcewire.Result{Key: key, Findings: []sourcewire.Finding{}})
				}
				tail, err := io.ReadAll(r)
				if err != nil || !bytes.Equal(tail, make([]byte, 4)) {
					t.Fatal("extra scanner members or missing terminator", err)
				}
				switch test.name {
				case "bound-finding":
					finding := sourcewire.Finding{Rule: rustSourceRule}
					finding.Bytes.End = len("fn")
					result.Members[2].Findings = append(result.Members[2].Findings, finding)
				case "encoding-incomplete":
					result.Members[2].Status = sourcewire.EncodingIncomplete
				case "wrong-subject":
					result.Members[2].Key = result.Members[1].Key
				}
				return json.Marshal(result)
			}, supply)
			if err != nil {
				t.Fatal(err)
			}
			reports, err := inspector.InspectProject(ctx, snapshot, acquired)
			if err != nil || calls != 1 || len(reports) != len(acquired) {
				t.Fatalf("expected one two-crate inspection: calls=%d reports=%d err=%v", calls, len(reports), err)
			}
			for _, node := range []domain.DependencyNodeID{firstID, secondID} {
				artifact, report := acquired[node], reports[node]
				checks, err := inspector.ExpectedChecks(ctx, artifact, domain.CheckInspection)
				executions, evidence, findings := report.Executions(), report.Evidence(), report.Findings()
				if err != nil || len(checks) != 2 || len(executions) != 2 || len(evidence) != 2 {
					t.Fatal("missing archive and source checks", err)
				}
				profile, _ := domain.CheckProfileDigest("cargo-source-content-v3", rustSourceProfile+"/"+supply.String())
				if executions[0].ID().String() != "cargo-crate-static" || executions[1].ID().String() != rustSourceCheck ||
					!checks[1].Required() || checks[1].ProfileDigest() != profile || executions[1].ProfileDigest() != profile ||
					evidence[1].ProfileDigest() != profile || evidence[1].Identity() != artifact.Identity() || evidence[1].Digest() != artifact.Digest() {
					t.Fatal("profile or artifact binding was lost", node)
				}
				wantStatus, wantLimit := domain.ExecutionCompleted, ""
				if test.limitation != "" && (node == secondID || test.firstAlsoIncomplete) {
					wantStatus, wantLimit = domain.ExecutionIncomplete, test.limitation
				}
				if limitation, _ := executions[1].LimitationCode(); executions[1].Status() != wantStatus || limitation != wantLimit {
					t.Fatalf("wrong completeness for %v: %v, %q", node, executions[1].Status(), limitation)
				}
				if len(findings) != 0 && !strings.Contains(evidence[1].Summary(), rustSourceRule+" v1 (medium), first at member path SHA-256") {
					t.Fatal("missing rule details", evidence[1].Summary())
				}
				if want := test.finding && node == secondID; (len(findings) == 1) != want || want && findings[0].Code() != rustSourceFinding {
					t.Fatal("wrong finding attribution", node, findings)
				}
			}
		})
	}
}

func TestCargoSourceDistinguishesEmptyOversizeAndRejectedArchives(t *testing.T) {
	ctx := context.Background()
	root := sourceIntake(t)
	base, err := NewStaticInspector(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name        string
		files       map[string]string
		limitation  string
		archiveCode string
	}{
		{name: "no-rust", files: map[string]string{"native.c": "included"}},
		{name: "over-source-limit", files: map[string]string{"src/lib.rs": strings.Repeat(" ", (20<<20)+1)}, limitation: "S04_CARGO_SOURCE_INPUT_LIMIT"},
		{name: "wrong-manifest", files: map[string]string{"Cargo.toml": "[package]\nname = \"other\"\nversion = \"1.0.0\"\n", "build.rs": "fn main() {}"}, limitation: "S04_CARGO_SOURCE_ARCHIVE_REJECTED", archiveCode: "M12_CARGO_ARCHIVE_INVALID"},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, artifact := sourceCrateFixture(t, root, test.name, test.files)
			configured, err := base.WithSourceContent(func(context.Context, io.Reader) ([]byte, error) {
				t.Fatal("scanner called for an empty, oversize, or rejected inventory")
				return nil, nil
			}, artifact.Digest())
			if err != nil {
				t.Fatal(err)
			}
			report, err := configured.Inspect(ctx, artifact)
			if err != nil || len(report.Executions()) != 2 {
				t.Fatal("expected archive and source executions", err)
			}
			source := report.Executions()[1]
			limitation, _ := source.LimitationCode()
			if (source.Status() == domain.ExecutionCompleted) != (test.limitation == "") || limitation != test.limitation {
				t.Fatal("incorrect coverage", source.Status(), limitation)
			}
			findings := report.Findings()
			if (len(findings) == 1) != (test.archiveCode != "") || len(findings) != 0 && findings[0].Code() != test.archiveCode {
				t.Fatal("existing archive finding changed", findings)
			}
		})
	}
}

func sourceIntake(t *testing.T) string {
	t.Helper()
	root := filepath.Join(t.TempDir(), "intake")
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	return root
}

func readSourceFrame(t *testing.T, r io.Reader, target any) {
	t.Helper()
	var length uint32
	if err := binary.Read(r, binary.BigEndian, &length); err != nil || length == 0 || length > sourcewire.MessageLimit {
		t.Fatal("invalid request frame", length, err)
	}
	data := make([]byte, length)
	if _, err := io.ReadFull(r, data); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, target); err != nil {
		t.Fatal(err)
	}
}

func sourceCrateFixture(t *testing.T, root, name string, members map[string]string) (domain.ResolvedArtifact, domain.AcquiredArtifact) {
	t.Helper()
	var compressed bytes.Buffer
	gz := gzip.NewWriter(&compressed)
	archive := tar.NewWriter(gz)
	if _, exists := members["Cargo.toml"]; !exists {
		members["Cargo.toml"] = fmt.Sprintf("[package]\nname = %q\nversion = \"1.0.0\"\n", name)
	}
	for path, body := range members {
		header := &tar.Header{Name: name + "-1.0.0/" + path, Size: int64(len(body)), Mode: 0o644, Typeflag: tar.TypeReg}
		if err := archive.WriteHeader(header); err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(archive, body); err != nil {
			t.Fatal(err)
		}
	}
	if err := archive.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	id, _ := domain.NewResolvedArtifactIdentity(artifactcargo.Source(), name, "1.0.0", "crate")
	digest, _ := domain.NewSHA256Digest(fmt.Sprintf("%x", sha256.Sum256(compressed.Bytes())))
	run, _ := domain.NewRunID()
	directory := filepath.Join(root, run.String())
	if err := os.Mkdir(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, "package.crate"), compressed.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	resolved, err := domain.NewResolvedArtifact(id, "https://static.crates.io/crates/"+name+"/"+name+"-1.0.0.crate", digest.String())
	if err != nil {
		t.Fatal(err)
	}
	acquired, err := domain.NewAcquiredArtifactWithDeclaredIntegrity(id, digest, "intake:"+run.String()+":crate", uint64(compressed.Len()), digest.String())
	if err != nil {
		t.Fatal(err)
	}
	return resolved, acquired
}
