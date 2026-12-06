package application_test

import (
	"context"
	"errors"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/rahoney/heliopause/internal/application"
	"github.com/rahoney/heliopause/internal/core/domain"
	"github.com/rahoney/heliopause/internal/evidence/local"
	"github.com/rahoney/heliopause/internal/policy"
)

func TestTerraformSelectedControlGatesProjectApproval(t *testing.T) {
	for _, mode := range []string{"clear", "finding", "incomplete", "wrong-profile", "provider-block"} {
		t.Run(mode, func(t *testing.T) {
			ctx := context.Background()
			name, failure := "", ""
			if mode == "provider-block" {
				name, failure = "second", "block"
			}
			_, pipeline, provider := terraformUpgradeWorkflowFixture(t, "", name, failure)
			store, err := local.NewStore(filepath.Join(canonicalRoot(t), "evidence"))
			if err != nil {
				t.Fatal(err)
			}
			service, err := application.NewProjectInspectService(provider, provider, provider, store, policy.M3{}, policy.M4{}, domain.NewOperationID, domain.NewRunID)
			if err != nil {
				t.Fatal(err)
			}
			id, _ := domain.NewCheckID("terraform-configuration-source")
			evidenceID, _ := domain.NewEvidenceID("terraform-configuration-source-result")
			profile := fixtureCheckProfile()
			check, _ := domain.NewCheckRequirement(id, domain.CheckInspection, true, profile)
			frozen := pipeline.update.SelectedControls()[0]
			configured, err := service.WithControlInspection(frozen.Name(), check, func(_ context.Context, run domain.RunID, identity domain.ResolvedArtifactIdentity, control domain.ProjectControlFile) (domain.InspectionReport, error) {
				want, _ := pipeline.snapshot.ControlSubject(frozen.Name())
				if run.String() == "" || identity != want || !reflect.DeepEqual(control, frozen) {
					t.Fatal("connected inspector did not receive frozen control")
				}
				status, limit, evidenceProfile := domain.ExecutionCompleted, "", profile
				if mode == "incomplete" {
					status, limit = domain.ExecutionIncomplete, "S04_TERRAFORM_CONFIGURATION_INCOMPLETE"
				}
				if mode == "wrong-profile" {
					evidenceProfile, _ = domain.CheckProfileDigest("foreign-configuration-profile", "")
				}
				execution, _ := domain.NewCheckExecution(id, domain.CheckInspection, true, domain.CapabilitySupported, status, limit, evidenceProfile)
				evidence, _ := domain.NewEvidence(evidenceID, id, identity, control.Digest(), "fixture", "Project control coverage.", evidenceProfile)
				var findings []domain.Finding
				if mode == "finding" || mode == "provider-block" {
					finding, _ := domain.NewFinding("S04_TERRAFORM_SUSPICIOUS_CONFIGURATION", []domain.EvidenceID{evidenceID})
					findings = append(findings, finding)
				}
				return domain.NewInspectionReport(execution, findings, []domain.Evidence{evidence})
			})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := configured.InspectProject(ctx, pipeline.snapshot); err == nil || len(provider.calls) != 0 {
				t.Fatal("configuration inspection accepted a snapshot without the selected bytes", err)
			}
			set, err := application.InitializeTerraformProject(ctx, pipeline.snapshot.Context(), pipeline, pipeline, configured, pipeline)
			if mode == "clear" {
				if err != nil || !set.Valid() || !reflect.DeepEqual(pipeline.calls, []string{"guard", "resolve", "verify-1", "verify-2", "stage", "commit", "close"}) {
					t.Fatal("valid control did not reach staging and commit", err, pipeline.calls)
				}
				return
			}
			if err == nil || set.Valid() || !reflect.DeepEqual(pipeline.calls, []string{"guard", "resolve", "verify-1", "close"}) {
				t.Fatal("material with invalid control reached staging or commit", err, pipeline.calls)
			}
			if mode != "wrong-profile" {
				var denied *application.ProjectPolicyFailure
				if !errors.As(err, &denied) {
					t.Fatal("missing decision with recorded control", err)
				}
				control, present := denied.Inspected().ControlInspection()
				want := domain.DecisionManualReview
				if mode == "provider-block" {
					want = domain.DecisionBlock
				}
				if !present || control.Passed() || denied.Decision().Decision() != want {
					t.Fatal("control or provider Policy differs", denied.Decision())
				}
			}
		})
	}
}
