package npm

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	artifactnpm "github.com/rahoney/heliopause/internal/artifact/npm"
	"github.com/rahoney/heliopause/internal/core/domain"
	"github.com/rahoney/heliopause/internal/inspection/sourcewire"
	"github.com/rahoney/heliopause/internal/policy"
	"github.com/rahoney/heliopause/internal/runtimeidentity"
)

func TestNPMRuleEvidenceAndPinnedLegacyProfile(t *testing.T) {
	member := sourceScanMember{Member: "fixture.ts", Language: "typescript", Size: 100}
	request := sourceScanRequest{Run: "run_" + strings.Repeat("a", 26), Members: []sourceScanMember{member}}
	entry := artifactnpm.ArchiveEntry{Digest: nodeReadDigest(t, []byte(strings.Repeat("a", 100)))}
	entries := map[string]artifactnpm.ArchiveEntry{member.Member: entry}
	row := sourcewire.Result{Key: member.reportKey(request.Run, entry.Digest)}
	for i, id := range sourceRules {
		hit := sourcewire.Finding{Rule: id}
		hit.Bytes.Start, hit.Bytes.End = i*10, i*10+9
		row.Findings = append(row.Findings, hit)
	}
	base, err := NewInspector(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, legacy := range []bool{true, false} {
		supply := nodeReadDigest(t, []byte("new scanner"))
		if legacy {
			supply, _ = domain.NewSHA256Digest(runtimeidentity.SourceScannerArchiveSHA256)
		}
		configured, err := base.WithSourceContent(func(context.Context, io.Reader) ([]byte, error) { return nil, nil }, supply)
		if err != nil {
			t.Fatal(err)
		}
		verify := func(profile string, hits []sourcewire.Finding) (int, string, string) {
			record := row
			record.Findings = hits
			body, err := json.Marshal(sourcewire.Report{Schema: sourcewire.Schema, Profile: profile, Run: request.Run, Members: []sourcewire.Result{record}})
			if err != nil {
				t.Fatal(err)
			}
			return configured.source.verifySourceScanReport(body, request, entries)
		}
		n, details, limit := verify(sourceContentProfile, row.Findings)
		if legacy {
			if limit == "" {
				t.Fatal("legacy scanner claimed new coverage")
			}
			if _, _, limit := verify(legacySourceProfile, row.Findings); limit == "" {
				t.Fatal("new rules accepted under the legacy profile")
			}
			if n, _, limit := verify(legacySourceProfile, row.Findings[:1]); n != 1 || limit != "" {
				t.Fatal("legacy rule lost")
			}
			continue
		}
		if n != len(sourceRules) || limit != "" {
			t.Fatal(n, limit)
		}
		for _, id := range sourceRules {
			if !strings.Contains(details, id+" v1 (medium)") {
				t.Fatal(details)
			}
		}
		if _, _, limit := verify(legacySourceProfile, row.Findings[:1]); limit == "" {
			t.Fatal("new scanner accepted a profile downgrade")
		}
	}
}

func TestSourceContentBindsArchiveAndRequiredPlan(t *testing.T) {
	ctx := context.Background()
	const script = "eval(atob(fixture));\n"
	const member = "cli\u2028<&>.js"
	root := canonicalRoot(t)
	subject := measuredInventorySubject(t, root, writeArtifact(t, root, []tarEntry{
		{name: "package/package.json", body: `{"name":"tiny","version":"1.2.3"}`},
		{name: "package/" + member, body: script},
		{name: "package/resource.c", body: "int fixture;"},
		{name: "package/src/types.cts", body: "export type Item = number;"},
	}))
	base, err := NewInspector(root)
	if err != nil {
		t.Fatal(err)
	}
	supply := nodeReadDigest(t, []byte("pinned-supply-fixture"))
	verifyID, _ := domain.NewCheckID("npm-integrity")
	verifyRequirement, _ := domain.NewCheckRequirement(verifyID, domain.CheckVerification, true, supply)
	verifyExecution, _ := domain.NewCheckExecution(verifyID, domain.CheckVerification, true, domain.CapabilitySupported, domain.ExecutionCompleted, "", supply)
	verifyEvidenceID, _ := domain.NewEvidenceID("npm-integrity-fixture")
	verifyEvidence, _ := domain.NewEvidence(verifyEvidenceID, verifyID, subject.Identity(), subject.Digest(), "npm-integrity", "Integrity fixture.")
	verification, err := domain.NewVerificationReport(verifyExecution, domain.VerificationVerified, []domain.Evidence{verifyEvidence})
	if err != nil {
		t.Fatal(err)
	}
	run, err := domain.ParseRunID("run_" + strings.Repeat("a", 26))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		edit func(*sourcewire.Report)
		wire func([]byte) ([]byte, error)
		want domain.Decision
	}{
		{name: "clean", want: domain.DecisionAllow},
		{name: "suspicious", want: domain.DecisionManualReview, edit: func(report *sourcewire.Report) {
			finding := sourcewire.Finding{Rule: sourceContentRule}
			finding.Bytes.End = len(script) - 2
			report.Members[0].Findings = []sourcewire.Finding{finding}
		}},
		{name: "parse incomplete", want: domain.DecisionManualReview, edit: func(report *sourcewire.Report) { report.Members[0].Status = sourcewire.ParseIncomplete }},
		{name: "parse incomplete with verified location", want: domain.DecisionManualReview, edit: func(report *sourcewire.Report) {
			finding := sourcewire.Finding{Rule: sourceContentRule}
			finding.Bytes.End = len(script) - 2
			report.Members[0].Findings = []sourcewire.Finding{finding}
			report.Members[1].Status = sourcewire.ParseIncomplete
		}},
		{name: "missing member", want: domain.DecisionManualReview, edit: func(report *sourcewire.Report) { report.Members = report.Members[:1] }},
		{name: "duplicate member", want: domain.DecisionManualReview, edit: func(report *sourcewire.Report) { report.Members[1] = report.Members[0] }},
		{name: "other run", want: domain.DecisionManualReview, edit: func(report *sourcewire.Report) { report.Run = "run_" + strings.Repeat("e", 26) }},
		{name: "other subject", want: domain.DecisionManualReview, edit: func(report *sourcewire.Report) {
			other := sourceScanMember{Subject: strings.Repeat("b", 64), Member: member, Language: "javascript"}
			report.Members[0].Key = other.reportKey(report.Run, nodeReadDigest(t, []byte(script)))
		}},
		{name: "other profile", want: domain.DecisionManualReview, edit: func(report *sourcewire.Report) { report.Profile = "another-profile" }},
		{name: "other file bytes", want: domain.DecisionManualReview, edit: func(report *sourcewire.Report) {
			original := sourceScanMember{Subject: subject.Digest().String(), Member: member, Language: "javascript"}
			report.Members[0].Key = original.reportKey(report.Run, nodeReadDigest(t, []byte("changed")))
		}},
		{name: "other member", want: domain.DecisionManualReview, edit: func(report *sourcewire.Report) {
			other := sourceScanMember{Subject: subject.Digest().String(), Member: "other.js", Language: "javascript"}
			report.Members[0].Key = other.reportKey(report.Run, nodeReadDigest(t, []byte(script)))
		}},
		{name: "forged location", want: domain.DecisionManualReview, edit: func(report *sourcewire.Report) {
			finding := sourcewire.Finding{Rule: sourceContentRule}
			finding.Bytes.End = len(script) + 1
			report.Members[0].Findings = []sourcewire.Finding{finding}
		}},
		{name: "null findings", want: domain.DecisionManualReview, edit: func(report *sourcewire.Report) { report.Members[0].Findings = nil }},
		{name: "duplicate JSON field", want: domain.DecisionManualReview, wire: func(body []byte) ([]byte, error) {
			return append([]byte(`{"schema":"wrong",`), body[1:]...), nil
		}},
		{name: "trailing JSON", want: domain.DecisionManualReview, wire: func(body []byte) ([]byte, error) { return append(body, []byte("{}")...), nil }},
		{name: "observation failure", want: domain.DecisionManualReview, wire: func(body []byte) ([]byte, error) { return body, errors.New("observation unavailable") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scanner := func(_ context.Context, data io.Reader) ([]byte, error) {
				request, bodies, err := readSourceFixture(data)
				if err != nil {
					t.Fatal(err)
				}
				if request.Schema != sourceContentSchema || request.Run != run.String() || len(request.Members) != 2 ||
					request.Members[0].Member != member || string(bodies[member]) != script || request.Members[0].Language != "javascript" ||
					request.Members[1].Language != "typescript" || request.Members[0].Subject != subject.Digest().String() {
					t.Fatal("scanner did not receive the profiled subject and selected bytes")
				}
				result := sourcewire.Report{Schema: request.Schema, Profile: sourceContentProfile, Run: request.Run}
				for _, item := range request.Members {
					result.Members = append(result.Members, sourcewire.Result{
						Key: item.reportKey(request.Run, nodeReadDigest(t, bodies[item.Member])), Status: sourcewire.Complete, Findings: []sourcewire.Finding{},
					})
				}
				if tc.edit != nil {
					tc.edit(&result)
				}
				reply, err := json.Marshal(result)
				if err != nil {
					t.Fatal(err)
				}
				if tc.wire != nil {
					return tc.wire(reply)
				}
				return reply, nil
			}
			inspector, err := base.WithSourceContent(scanner, supply)
			if err != nil {
				t.Fatal(err)
			}
			requirements, err := inspector.ExpectedChecks(ctx, subject, domain.CheckInspection)
			if err != nil || len(requirements) != 2 {
				t.Fatal("source check is missing from the static declaration", err)
			}
			project, err := npmProjectExpectedChecks(ctx, subject, domain.CheckInspection, inspector, []string{"node_modules/tiny"}, projectInspectionNPM)
			if err != nil || len(project) <= len(requirements) || project[1] != requirements[1] {
				t.Fatal("the project update did not declare the same source profile", err)
			}
			plan, err := domain.NewCheckPlan(run, subject, append([]domain.CheckRequirement{verifyRequirement}, requirements...))
			if err != nil {
				t.Fatal(err)
			}
			report, err := inspector.Inspect(ctx, subject)
			if err != nil {
				t.Fatal(err)
			}
			refs := []domain.EvidenceReference{}
			for _, item := range append(verification.Evidence(), report.Evidence()...) {
				if strings.Contains(item.Summary(), member) || strings.Contains(item.Summary(), script) {
					t.Fatal("raw source or member name leaked into Evidence")
				}
				ref, err := domain.NewEvidenceReference(item.ID(), "test:"+item.ID().String())
				if err != nil {
					t.Fatal(err)
				}
				refs = append(refs, ref)
			}
			input, err := domain.NewPolicyInput(run, subject, verification, report, refs, plan)
			if err != nil {
				t.Fatal(err)
			}
			decision, err := (policy.M3{}).Evaluate(input)
			if err != nil || decision.Decision() != tc.want {
				t.Fatalf("decision = %s %v, want %s", decision.Decision(), err, tc.want)
			}
			status := report.Executions()[1].Status()
			if tc.name == "suspicious" && (status != domain.ExecutionCompleted || len(report.Findings()) != 1 || report.Findings()[0].Code() != sourceContentFinding) {
				t.Fatal("suspicion was not recorded as a completed finding")
			}
			if tc.want == domain.DecisionManualReview && tc.name != "suspicious" && (status != domain.ExecutionIncomplete || len(report.Findings()) != 0) {
				t.Fatal("invalid report was accepted as completed evidence")
			}
			if tc.name == "parse incomplete with verified location" {
				var summary string
				for _, item := range report.Evidence() {
					if item.Kind() == "npm-source-content" {
						summary = item.Summary()
						break
					}
				}
				if !strings.Contains(summary, sourceContentRule+" v1 (medium)") || !strings.Contains(summary, "Verified rule locations: 1.") || !strings.Contains(summary, "member path SHA-256") {
					t.Fatalf("incomplete response lost a confirmed location: %q", summary)
				}
			}
			if tc.name == "suspicious" {
				projectPlan, err := domain.NewCheckPlan(run, subject, append([]domain.CheckRequirement{verifyRequirement}, project...))
				if err != nil {
					t.Fatal(err)
				}
				checkProjectSourceAndInstance(t, ctx, inspector, subject, projectPlan, verifyExecution)
			}
			prior, err := base.Inspect(ctx, subject)
			if err != nil {
				t.Fatal(err)
			}
			if err := plan.Validate(run, subject, append([]domain.CheckExecution{verifyExecution}, prior.Executions()...)); err == nil {
				t.Fatal("previous evidence without source inspection satisfied the new plan")
			}
		})
	}
}

func TestSourceContentPreservesScopeAndInputLimits(t *testing.T) {
	for _, tc := range []struct {
		name, member, text, limitation string
	}{
		{"out of scope", "resource.c", "int fixture;", ""},
		{"invalid source encoding", "index.js", "\xff", "S04_SOURCE_ENCODING_INCOMPLETE"},
		{"large complete source", "index.js", strings.Repeat("x", sourcewire.MessageLimit+1), ""},
		{"large after JSON escaping", "index.js", strings.Repeat("\x01", sourcewire.MessageLimit/5), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := canonicalRoot(t)
			subject := measuredInventorySubject(t, root, writeArtifact(t, root, []tarEntry{
				{name: "package/package.json", body: `{"name":"tiny","version":"1.2.3"}`},
				{name: "package/" + tc.member, body: tc.text},
			}))
			base, err := NewInspector(root)
			if err != nil {
				t.Fatal(err)
			}
			configured, err := base.WithSourceContent(func(_ context.Context, input io.Reader) ([]byte, error) {
				if sourceMemberLanguage(tc.member) == "" {
					t.Fatal("out-of-scope input was sent to the scanner")
				}
				request, bodies, err := readSourceFixture(input)
				if err != nil {
					return nil, err
				}
				if len(request.Members) != 1 || string(bodies[tc.member]) != tc.text {
					t.Fatal("scanner did not receive one complete unmodified member")
				}
				member := request.Members[0]
				return json.Marshal(sourcewire.Report{Schema: request.Schema, Profile: sourceContentProfile, Run: request.Run, Members: []sourcewire.Result{{
					Key: member.reportKey(request.Run, nodeReadDigest(t, bodies[tc.member])), Status: sourcewire.Complete, Findings: []sourcewire.Finding{},
				}}})
			}, subject.Digest())
			if err != nil {
				t.Fatal(err)
			}
			inventory, report, err := configured.InspectArchive(context.Background(), subject)
			if err != nil || !inventory.Matches(subject) || len(report.Executions()) != 2 {
				t.Fatal("the structural result or source inspection result was lost", err)
			}
			check := report.Executions()[1]
			if code, _ := check.LimitationCode(); code != tc.limitation {
				t.Fatalf("source limitation = %q, want %q", code, tc.limitation)
			}
			if sourceMemberLanguage(tc.member) == "" && !strings.Contains(report.Evidence()[len(report.Evidence())-1].Summary(), "No members in the") {
				t.Fatal("zero applicable members was not retained as a scope fact")
			}
		})
	}
}

func readSourceFixture(input io.Reader) (sourceScanRequest, map[string][]byte, error) {
	var request sourceScanRequest
	readFrame := func(value any) (bool, error) {
		var size uint32
		if err := binary.Read(input, binary.BigEndian, &size); err != nil {
			return false, err
		}
		if size == 0 {
			return false, nil
		}
		if size > sourcewire.MessageLimit {
			return false, errors.New("invalid metadata frame length")
		}
		raw := make([]byte, int(size))
		if _, err := io.ReadFull(input, raw); err != nil {
			return false, err
		}
		return true, json.Unmarshal(raw, value)
	}
	if present, err := readFrame(&request); err != nil || !present {
		return request, nil, errors.Join(errors.New("missing source request"), err)
	}
	bodies := make(map[string][]byte)
	for {
		var member sourceScanMember
		present, err := readFrame(&member)
		if err != nil {
			return request, nil, err
		}
		if !present {
			if _, err := io.ReadFull(input, make([]byte, 1)); !errors.Is(err, io.EOF) {
				return request, nil, errors.New("source stream lacks an exact endpoint")
			}
			return request, bodies, nil
		}
		if member.Size < 0 || member.Size > fileLimit {
			return request, nil, errors.New("source member exceeds file bound")
		}
		body := make([]byte, member.Size)
		if _, err := io.ReadFull(input, body); err != nil {
			return request, nil, err
		}
		bodies[member.Member] = body
		request.Members = append(request.Members, member)
	}
}

func TestSourceContentRequiresVerifiedArchiveEnd(t *testing.T) {
	root := canonicalRoot(t)
	subject := measuredInventorySubject(t, root, writeArtifact(t, root, []tarEntry{
		{name: "package/package.json", body: `{"name":"tiny","version":"1.2.3"}`},
		{name: "package/index.js", body: "const fixture = true;"},
	}))
	base, err := NewInspector(root)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	inventory, _, err := base.InspectArchive(ctx, subject)
	if err != nil || !inventory.Matches(subject) {
		t.Fatalf("fixture inventory failed: %v", err)
	}
	name := filepath.Join(root, "run_aaaaaaaaaaaaaaaaaaaaaaaaaa", "tarball.tgz")
	body, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	body[len(body)-8] ^= 1 // Keep the compressed size and corrupt the gzip checksum.
	if err := os.WriteFile(name, body, 0600); err != nil {
		t.Fatal(err)
	}
	called := false
	inspector, err := base.WithSourceContent(func(_ context.Context, reader io.Reader) ([]byte, error) {
		called = true
		if _, _, err := readSourceFixture(reader); err == nil {
			t.Fatal("source stream reached a verified end after the checksum changed")
		}
		return []byte(`{"members":[]}`), nil
	}, subject.Digest())
	if err != nil {
		t.Fatal(err)
	}
	report, err := inspector.inspectSourceContent(ctx, subject, inventory)
	if err != nil || !called || report.Execution().Status() != domain.ExecutionIncomplete {
		t.Fatalf("source completion survived damaged archive input: %v", err)
	}
	if code, _ := report.Execution().LimitationCode(); code != "S04_SOURCE_INPUT_UNAVAILABLE" {
		t.Fatalf("source limitation = %q", code)
	}
}

func checkProjectSourceAndInstance(t *testing.T, ctx context.Context, inspector *Inspector, subject domain.AcquiredArtifact, plan domain.CheckPlan, verification domain.CheckExecution) {
	t.Helper()
	const instance = "node_modules/tiny"
	result, err := inspectNPMProjectPlan(ctx, npmProjectInspectionPlan{
		client:    projectInspectionNPM,
		static:    inspector,
		subjects:  []domain.AcquiredArtifact{subject},
		instances: map[domain.AcquiredArtifact][]string{subject: {instance}},
		layout:    sourceProjectLayout{subject.Digest()},
		beginBudget: func() (npmProjectInventoryBudget, error) {
			return new(sourceProjectBudget), nil
		},
		prepare: func(_ context.Context, inventories []artifactnpm.ArchiveInventory) error {
			if len(inventories) != 1 || !inventories[0].Matches(subject) {
				t.Fatal("project did not retain the verified archive inventory")
			}
			return nil
		},
		execute: func(_ context.Context, acquired domain.AcquiredArtifact, key string) (domain.SandboxResult, error) {
			if acquired != subject || key != instance {
				t.Fatal("project lost the selected instance")
			}
			return sandboxResult(t, domain.SandboxCompleted, "", nil), nil
		},
	})
	if err != nil || len(result) != 1 {
		t.Fatal("project inspection did not complete with the separate source finding", err)
	}
	for _, report := range result {
		if len(report.Findings()) != 1 || report.Findings()[0].Code() != sourceContentFinding {
			t.Fatal("project inspection lost the verified source finding")
		}
		checks := report.Executions()
		if err := plan.Validate(plan.RunID(), subject, append([]domain.CheckExecution{verification}, checks...)); err != nil ||
			checks[len(checks)-1].Status() != domain.ExecutionCompleted {
			t.Fatal("project did not preserve required dynamic coverage and the new source check", err)
		}
	}
}

func TestProjectSourceScannerStartsAfterAggregateBudget(t *testing.T) {
	const instance = "node_modules/tiny"
	limit := errors.New("aggregate project budget exceeded")
	for _, tc := range []struct {
		name                string
		addErr, completeErr error
		invalidManifest     bool
	}{
		{name: "accepted"},
		{name: "addition rejected", addErr: limit},
		{name: "completion rejected", completeErr: limit},
		{name: "structure rejected", invalidManifest: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := canonicalRoot(t)
			manifest := `{"name":"tiny","version":"1.2.3"}`
			if tc.invalidManifest {
				manifest = "{"
			}
			subject := measuredInventorySubject(t, root, writeArtifact(t, root, []tarEntry{
				{name: "package/package.json", body: manifest},
				{name: "package/index.js", body: "const ok = true;"},
			}))
			base, err := NewInspector(root)
			if err != nil {
				t.Fatal(err)
			}
			budget := &sourceProjectBudget{addErr: tc.addErr, completeErr: tc.completeErr}
			scanned, prepared := false, false
			inspector, err := base.WithSourceContent(func(_ context.Context, input io.Reader) ([]byte, error) {
				scanned = true
				if !budget.complete {
					t.Fatal("source scanner started before successful aggregate budget confirmation")
				}
				_, err := io.Copy(io.Discard, input)
				return nil, err
			}, subject.Digest())
			if err != nil {
				t.Fatal(err)
			}
			reports, err := inspectNPMProjectPlan(context.Background(), npmProjectInspectionPlan{
				client: projectInspectionNPM, static: inspector,
				subjects: []domain.AcquiredArtifact{subject}, instances: map[domain.AcquiredArtifact][]string{subject: {instance}},
				layout:      sourceProjectLayout{subject.Digest()},
				beginBudget: func() (npmProjectInventoryBudget, error) { return budget, nil },
				prepare: func(context.Context, []artifactnpm.ArchiveInventory) error {
					prepared = true
					return nil
				},
				execute: func(context.Context, domain.AcquiredArtifact, string) (domain.SandboxResult, error) {
					return sandboxResult(t, domain.SandboxCompleted, "", nil), nil
				},
			})
			overBudget := tc.addErr != nil || tc.completeErr != nil
			accepted := !overBudget && !tc.invalidManifest
			if scanned != accepted || prepared != accepted || (err == nil) == overBudget || (overBudget && !errors.Is(err, limit)) {
				t.Fatalf("scanned=%v prepared=%v err=%v", scanned, prepared, err)
			}
			for _, report := range reports {
				if tc.invalidManifest && len(report.Findings()) == 0 {
					t.Fatal("a failed project preflight lost the structural finding")
				}
				if !accepted {
					check := report.Executions()[1]
					code, _ := check.LimitationCode()
					if check.ID().String() != "npm-source-content" || check.Status() != domain.ExecutionIncomplete || code != "S04_SOURCE_PROJECT_PREFLIGHT_INCOMPLETE" {
						t.Fatalf("missing explicit incomplete required source check: %s %s", check.ID().String(), code)
					}
				}
			}
		})
	}
}

type sourceProjectBudget struct {
	addErr, completeErr error
	complete            bool
}

func (b *sourceProjectBudget) Add(artifactnpm.ArchiveInventory) error { return b.addErr }
func (b *sourceProjectBudget) Complete() error {
	b.complete = b.completeErr == nil
	return b.completeErr
}

type sourceProjectLayout struct{ digest domain.ContentDigest }

func (l sourceProjectLayout) Digest() domain.ContentDigest { return l.digest }
func (sourceProjectLayout) RuntimeIdentity() string        { return "fixture" }
