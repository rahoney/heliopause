package gomodule

import (
	"archive/zip"
	"bytes"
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

	artifactgo "github.com/rahoney/heliopause/internal/artifact/gomodule"
	"github.com/rahoney/heliopause/internal/core/domain"
	"github.com/rahoney/heliopause/internal/inspection/sourcewire"
)

func TestGoProjectSourceInspectionBindsReportsToExactModules(t *testing.T) {
	root := t.TempDir()
	first, a := goSourceProjectFixture(t, root, "example.com/first")
	second, b := goSourceProjectFixture(t, root, "example.com/second")
	firstID, _ := domain.ProjectDependencyNodeID(a.Identity())
	secondID, _ := domain.ProjectDependencyNodeID(b.Identity())
	subjects := map[domain.DependencyNodeID]domain.AcquiredArtifact{firstID: a, secondID: b}
	target, _ := domain.NewInstallTarget(root)
	install, _ := domain.NewInstallContext(target)
	control, _ := domain.NewProjectControlDigest("go.mod", a.Digest())
	snapshot, err := domain.NewProjectDependencySnapshot(install, artifactgo.Source(), []domain.ProjectControlDigest{control}, []domain.ResolvedArtifact{second, first}, a.Digest())
	if err != nil {
		t.Fatal(err)
	}
	base, err := NewStaticInspector(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"findings", "partial-findings", "parse-incomplete", "swapped", "wrong-profile", "invalid-range", "unconsumed"} {
		t.Run(mode, func(t *testing.T) {
			calls := 0
			configured, err := base.WithSourceContent(func(_ context.Context, r io.Reader) ([]byte, error) {
				if _, ok := r.(io.ReadCloser); !ok {
					t.Fatalf("protected source scanner requires closeable input, got %T", r)
				}
				calls++
				if mode == "unconsumed" {
					return []byte("{}"), nil
				}
				report := sourcewire.Report{Profile: goSourceProfile}
				var request struct{ Schema, Run string }
				goSourceTestFrame(t, r, &request)
				report.Schema, report.Run = request.Schema, request.Run
				for _, artifact := range []domain.AcquiredArtifact{a, b} {
					var member struct {
						Subject, Member, Language string
						Size                      int
					}
					goSourceTestFrame(t, r, &member)
					body := make([]byte, member.Size)
					if _, err := io.ReadFull(r, body); err != nil {
						t.Fatal(err)
					}
					if member.Subject != artifact.Digest().String() || member.Language != "go" || member.Member != "module.go" || string(body) != goSourceFixtureBody {
						t.Fatal("scanner did not receive the exact applicable module member", member)
					}
					key := sourcewire.MemberKey(request.Run, member.Subject, member.Member, member.Language, fmt.Sprintf("%x", sha256.Sum256(body)))
					report.Members = append(report.Members, sourcewire.Result{Key: key, Findings: []sourcewire.Finding{}})
				}
				end, err := io.ReadAll(r)
				if err != nil || !bytes.Equal(end, make([]byte, 4)) {
					t.Fatal("request omitted exact end or introduced extra members", err)
				}
				switch mode {
				case "findings":
					finding := sourcewire.Finding{Rule: goSourceRule}
					finding.Bytes.End = len("package")
					report.Members[1].Findings = append(report.Members[1].Findings, finding)
				case "partial-findings":
					report.Members[1].Status = sourcewire.OutputIncomplete
					for offset := range sourcewire.FindingLimit {
						finding := sourcewire.Finding{Rule: goSourceRule}
						finding.Bytes.Start, finding.Bytes.End = offset, offset+1
						report.Members[1].Findings = append(report.Members[1].Findings, finding)
					}
				case "parse-incomplete":
					report.Members[1].Status = sourcewire.ParseIncomplete
				case "swapped":
					report.Members[0], report.Members[1] = report.Members[1], report.Members[0]
				case "wrong-profile":
					report.Profile = "another-profile"
				case "invalid-range":
					finding := sourcewire.Finding{Rule: goSourceRule}
					finding.Bytes.End = 100
					report.Members[1].Findings = append(report.Members[1].Findings, finding)
				}
				return json.Marshal(report)
			}, a.Digest())
			if err != nil {
				t.Fatal(err)
			}
			reports, err := configured.InspectProject(context.Background(), snapshot, subjects)
			if err != nil || calls != 1 || len(reports) != 2 {
				t.Fatal("missing a single project batch report", calls, err)
			}
			for _, node := range []domain.DependencyNodeID{firstID, secondID} {
				report := reports[node]
				artifact := subjects[node]
				checks, err := configured.ExpectedChecks(context.Background(), artifact, domain.CheckInspection)
				executions, evidence := report.Executions(), report.Evidence()
				if err != nil || len(checks) != 2 || len(executions) != 2 || len(evidence) != 2 {
					t.Fatal("archive and content checks must both be retained", err)
				}
				if evidence[1].Digest() != artifact.Digest() || evidence[1].Identity() != artifact.Identity() ||
					executions[1].ID().String() != goSourceCheck || !executions[1].Required() ||
					executions[1].ProfileDigest() != checks[1].ProfileDigest() || evidence[1].ProfileDigest() != checks[1].ProfileDigest() {
					t.Fatal("lost exact module or required source check")
				}
				wantStatus := domain.ExecutionIncomplete
				if mode == "findings" || (mode == "parse-incomplete" || mode == "partial-findings") && node == firstID {
					wantStatus = domain.ExecutionCompleted
				}
				if executions[1].Status() != wantStatus {
					t.Fatal("wrong completeness for module", node, mode)
				}
				if mode == "partial-findings" && node == secondID && !strings.Contains(evidence[1].Summary(), "Rule locations measured: 32.") {
					t.Fatal("incomplete output lost verified rule locations")
				}
				findings := report.Findings()
				if len(findings) != 0 && !strings.Contains(evidence[1].Summary(), goSourceRule+" v1 (medium), first at member path SHA-256") {
					t.Fatal("missing rule details", evidence[1].Summary())
				}
				if want := mode == "findings" && node == secondID; (len(findings) == 1) != want || want && findings[0].Code() != goSourceFinding {
					t.Fatal("finding did not stay with its original module", findings)
				}
			}
		})
	}
}

func goSourceTestFrame(t *testing.T, r io.Reader, output any) {
	t.Helper()
	var size uint32
	if err := binary.Read(r, binary.BigEndian, &size); err != nil || size == 0 || size > sourcewire.MessageLimit {
		t.Fatal("invalid scanner input frame", size, err)
	}
	body := make([]byte, size)
	if _, err := io.ReadFull(r, body); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(body, output); err != nil {
		t.Fatal(err)
	}
}

const goSourceFixtureBody = "package fixture\n// A longer inert sample for report location bounds.\n"

func goSourceProjectFixture(t *testing.T, root, name string) (domain.ResolvedArtifact, domain.AcquiredArtifact) {
	t.Helper()
	var archive bytes.Buffer
	writer := zip.NewWriter(&archive)
	for _, member := range []struct{ path, body string }{
		{"module.go", goSourceFixtureBody}, {"testdata/unparsed.go", "intentionally incomplete"},
	} {
		file, err := writer.Create(name + "@v1.0.0/" + member.path)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(file, member.body); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	mod := "module " + name + "\n"
	body := append([]byte("HAA-GO-MODULE-1\n"), binary.BigEndian.AppendUint64(nil, uint64(len(mod)))...)
	body = append(body, []byte(mod)...)
	body = append(body, archive.Bytes()...)
	run, _ := domain.NewRunID()
	dir := filepath.Join(root, run.String())
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "module.bundle"), body, 0o600); err != nil {
		t.Fatal(err)
	}
	digest, _ := domain.NewSHA256Digest(fmt.Sprintf("%x", sha256.Sum256(body)))
	identity, _ := domain.NewResolvedArtifactIdentity(artifactgo.Source(), name, "v1.0.0", "module")
	integrity := "h1:" + strings.Repeat("A", 43) + "="
	resolved, err := domain.NewResolvedArtifact(identity, "https://proxy.golang.org/"+name+"/@v/v1.0.0.zip", integrity)
	if err != nil {
		t.Fatal(err)
	}
	acquired, err := domain.NewAcquiredArtifactWithDeclaredIntegrity(identity, digest, "intake:"+run.String()+":module", uint64(len(body)), integrity)
	if err != nil {
		t.Fatal(err)
	}
	return resolved, acquired
}
