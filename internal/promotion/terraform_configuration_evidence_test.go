package promotion

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	artifact "github.com/rahoney/heliopause/internal/artifact/terraformprovider"
	"github.com/rahoney/heliopause/internal/core/domain"
	"github.com/rahoney/heliopause/internal/evidence/local"
)

func TestTerraformCacheBindsConfigurationForNewStaging(t *testing.T) {
	ctx := context.Background()
	promoter, install := newTerraformPromotionFixture(t)
	guard, err := promoter.Begin(ctx, install)
	if err != nil {
		t.Fatal(err)
	}
	defer guard.Close()
	update, legacy, _ := terraformApprovedFixture(t, promoter, guard)
	legacyStage, err := promoter.cache.StageProject(ctx, legacy)
	if err != nil {
		t.Fatal(err)
	}
	legacyRecord, err := promoter.cache.approval(ctx, legacy)
	if err != nil || legacyRecord.Configuration != nil {
		t.Fatal("old-format receipt was not preserved", err)
	}
	profile := cacheFixtureProfile()
	cache, err := promoter.cache.WithConfigurationCheck(profile)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cache.openDocument(ctx, legacyStage.ContentHandle(), legacyStage.Digest(), legacyRecord); err != nil {
		t.Fatal("existing receipt no longer authorizes retained providers", err)
	}
	if _, err := cache.StageProject(ctx, legacy); err == nil {
		t.Fatal("new staging accepted an approval without configured Evidence")
	}

	configure := func(t *testing.T, binding, kind string) (domain.ProjectVerifiedSet, domain.RunID) {
		t.Helper()
		var control domain.ProjectControlFile
		for _, candidate := range update.SelectedControls() {
			if candidate.Name() == artifact.ConfigurationControl {
				control = candidate
			}
		}
		id, _ := domain.NewCheckID(artifact.ConfigurationSourceCheck)
		evidenceID, _ := domain.NewEvidenceID(artifact.ConfigurationSourceEvidence)
		requirement, _ := domain.NewCheckRequirement(id, domain.CheckInspection, true, profile)
		execution, _ := domain.NewCheckExecution(id, domain.CheckInspection, true, domain.CapabilitySupported, domain.ExecutionCompleted, "", profile)
		identity, err := update.Snapshot().ControlSubject(control.Name())
		if err != nil {
			t.Fatal(err)
		}
		digest := control.Digest()
		if binding == "foreign" {
			digest, _ = domain.NewSHA256Digest(strings.Repeat("0", 64))
		}
		evidence, err := domain.NewEvidence(evidenceID, id, identity, digest, kind, "Frozen configuration fixture.", profile)
		if err != nil {
			t.Fatal(err)
		}
		report, err := domain.NewInspectionReport(execution, nil, []domain.Evidence{evidence})
		if err != nil {
			t.Fatal(err)
		}
		run, _ := domain.NewRunID()
		store, err := local.NewStore(cache.evidenceRoot)
		if err != nil {
			t.Fatal(err)
		}
		refs, err := store.Record(ctx, run, []domain.Evidence{evidence}, execution)
		if err != nil {
			t.Fatal(err)
		}
		set, err := legacy.Inspected().WithControlInspection(control.Name(), run, requirement, report, refs)
		if binding == "foreign" {
			if err == nil {
				t.Fatal("foreign control digest accepted")
			}
			return domain.ProjectVerifiedSet{}, run
		}
		if err != nil {
			t.Fatal(err)
		}
		approved, err := domain.NewProjectVerifiedSet(set, legacy.Decision())
		if err != nil {
			t.Fatal(err)
		}
		return approved, run
	}
	_, _ = configure(t, "foreign", artifact.ConfigurationSourceClear)
	unclear, _ := configure(t, "exact", artifact.ConfigurationSourceCheck)
	if _, err := cache.StageProject(ctx, unclear); err == nil {
		t.Fatal("Evidence without a clear finding outcome allowed staging")
	}
	approved, run := configure(t, "exact", artifact.ConfigurationSourceClear)
	staged, err := cache.StageProject(ctx, approved)
	if err != nil {
		t.Fatal(err)
	}
	doc, err := cache.approval(ctx, approved)
	if err != nil || doc.Configuration == nil || doc.Configuration.Run != run.String() {
		t.Fatal("current receipt did not record configuration proof", err)
	}
	if _, err := cache.OpenProjectCache(ctx, staged); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(cache.evidenceRoot, run.String(), artifact.ConfigurationSourceEvidence+".json")); err != nil {
		t.Fatal(err)
	}
	if err := cache.verifyRecordedApproval(ctx, doc); err == nil {
		t.Fatal("cached approval accepted missing recorded configuration Evidence")
	}
}
