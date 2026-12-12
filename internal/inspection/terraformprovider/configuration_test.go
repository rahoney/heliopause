package terraformprovider

import (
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

	artifact "github.com/rahoney/heliopause/internal/artifact/terraformprovider"
	"github.com/rahoney/heliopause/internal/core/domain"
	"github.com/rahoney/heliopause/internal/inspection/sourcewire"
)

func TestConfigurationInspectionBindsNativeAndJSONResults(t *testing.T) {
	const native = "terraform {\n required_providers {\n random = { source = \"hashicorp/random\" }\n }\n}\n"
	for _, test := range []struct {
		name, command, response string
		findings                int
		status                  domain.ExecutionStatus
	}{
		{"literal", `"var.fixture"`, "normal", 0, domain.ExecutionCompleted},
		{"literal-shell-punctuation", `"fixed( literal"`, "normal", 0, domain.ExecutionCompleted},
		{"interpolation", `"${var.fixture}"`, "normal", 1, domain.ExecutionCompleted},
		{"escaped-interpolation", `"${var\u002efixture}"`, "normal", 1, domain.ExecutionCompleted},
		{"templated-command", `"prefix ${var.fixture}"`, "normal", 0, domain.ExecutionCompleted},
		{"invalid-json-template", `"${var.fixture"`, "normal", 0, domain.ExecutionIncomplete},
		{"unconsumed-request", `"fixed"`, "unconsumed", 0, domain.ExecutionIncomplete},
		{"foreign-member-key", `"fixed"`, "foreign-key", 0, domain.ExecutionIncomplete},
		{"truncated-native-output", `"${var.fixture}"`, "partial", 0, domain.ExecutionIncomplete},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := context.Background()
			root := t.TempDir()
			jsonSource := `{"resource":{"random_integer":{"fixture":{"provisioner":[{"local-exec":{"command":` + test.command + `}}]}}}}`
			for name, body := range map[string]string{"main.tf": native, "config.tf.json": jsonSource} {
				if err := os.WriteFile(filepath.Join(root, name), []byte(body), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			capture, err := artifact.CaptureProject(ctx, root)
			if err != nil {
				t.Fatal(err)
			}
			control := capture.Controls[0]
			run, _ := domain.NewRunID()
			identity, err := domain.ProjectControlSubject(control.Digest(), control.Digest(), control.Name())
			if err != nil {
				t.Fatal(err)
			}
			i, err := NewConfigurationInspector(func(_ context.Context, input io.Reader) ([]byte, error) {
				if _, ok := input.(io.ReadCloser); !ok {
					t.Fatalf("protected source scanner requires closeable input, got %T", input)
				}
				if test.response == "unconsumed" {
					return []byte("{}"), nil
				}
				var req struct{ Schema, Run string }
				readConfigFrame(t, input, &req)
				if req.Run != run.String() || req.Schema != sourcewire.Schema {
					t.Fatal("request differs from control Run")
				}
				var member struct {
					Subject, Member, Language string
					Size                      int
				}
				readConfigFrame(t, input, &member)
				if member.Subject != control.Digest().String() || member.Member != "main.tf" || member.Language != "hcl" || member.Size != len(native) {
					t.Fatalf("wrong native request: %+v", member)
				}
				body, err := io.ReadAll(input)
				if err != nil || len(body) != len(native)+4 || string(body[:len(native)]) != native || !bytes.Equal(body[len(native):], make([]byte, 4)) {
					t.Fatal("wrong native source or terminator", err)
				}
				row := sourcewire.Result{Key: sourcewire.MemberKey(req.Run, member.Subject, member.Member, member.Language, fmt.Sprintf("%x", sha256.Sum256([]byte(native)))), Findings: []sourcewire.Finding{}}
				if test.response == "foreign-key" {
					row.Key = strings.Repeat("a", 64)
				}
				if test.response == "partial" {
					row.Status = sourcewire.ParseIncomplete
				}
				return json.Marshal(sourcewire.Report{Schema: req.Schema, Profile: nativeProfile, Run: req.Run, Members: []sourcewire.Result{row}})
			}, control.Digest())
			if err != nil {
				t.Fatal(err)
			}
			report, err := i.Inspect(ctx, run, identity, control)
			if err != nil || report.Execution().Status() != test.status || len(report.Findings()) != test.findings || len(report.Evidence()) != 1 {
				t.Fatalf("wrong coverage: %v findings=%d err=%v", report.Execution().Status(), len(report.Findings()), err)
			}
			proof := report.Evidence()[0]
			if proof.Identity() != identity || proof.Digest() != control.Digest() || proof.ProfileDigest() != i.ExpectedCheck().ProfileDigest() {
				t.Fatal("configuration Evidence lost original binding")
			}
			clean := test.status == domain.ExecutionCompleted && test.findings == 0
			if (proof.Kind() == artifact.ConfigurationSourceClear) != clean {
				t.Fatal("incorrect clear Evidence")
			}
			if test.findings != 0 {
				start := strings.Index(jsonSource, test.command)
				if !strings.Contains(proof.Summary(), localExecRule+" v1 (medium)") {
					t.Fatal("missing configuration rule details", proof.Summary())
				}
				if !strings.Contains(proof.Summary(), fmt.Sprintf("bytes %d to %d", start, start+len(test.command))) {
					t.Fatal("JSON finding lost the original byte range", proof.Summary())
				}
			}
		})
	}
}

func TestConfigurationInspectionCoversRemovedJSONProvisioners(t *testing.T) {
	member := artifact.ConfigurationMember{
		Path: "retired.tf.json",
		Body: []byte(`{"removed":[{"from":"terraform_data.fixture","provisioner":[{"local-exec":{"when":"destroy","command":"literal"}},{"local-exec":{"when":"destroy","command":"${var.fixture}"}}]}]}`),
	}
	findings, complete := jsonLocalExecCommands(member)
	const command = `"${var.fixture}"`
	start := bytes.Index(member.Body, []byte(command))
	if !complete || len(findings) != 1 || findings[0].Bytes.Start != start || findings[0].Bytes.End != start+len(command) {
		t.Fatalf("removed-block coverage: complete=%t findings=%+v", complete, findings)
	}
}

func readConfigFrame(t *testing.T, input io.Reader, target any) {
	t.Helper()
	var size uint32
	if err := binary.Read(input, binary.BigEndian, &size); err != nil || size == 0 || size > sourcewire.MessageLimit {
		t.Fatal("invalid scanner frame", size, err)
	}
	body := make([]byte, size)
	if _, err := io.ReadFull(input, body); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(body, target); err != nil {
		t.Fatal(err)
	}
}
