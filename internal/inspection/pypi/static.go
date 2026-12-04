package pypi

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	artifactpypi "github.com/rahoney/heliopause/internal/artifact/pypi"
	"github.com/rahoney/heliopause/internal/core/domain"
)

const staticCheckProfileName = "pypi-static-archive-v1"

// StaticInspector reads an acquired PyPI distribution only from trusted intake.
type StaticInspector struct {
	intakeRoot string
	target     artifactpypi.WheelTarget
	source     *pythonSourceInspection
}

func NewStaticInspector(intakeRoot string, target artifactpypi.WheelTarget) (*StaticInspector, error) {
	if !filepath.IsAbs(intakeRoot) || target.Python == "" || target.ABI == "" || target.Platform == "" {
		return nil, errors.New("PyPI static inspector configuration is invalid")
	}
	return &StaticInspector{intakeRoot: filepath.Clean(intakeRoot), target: target}, nil
}

func (i *StaticInspector) Inspect(ctx context.Context, artifact domain.AcquiredArtifact) (domain.InspectionReport, error) {
	_, report, err := i.inspect(ctx, artifact, false)
	return report, err
}

func (i *StaticInspector) InspectWheel(ctx context.Context, artifact domain.AcquiredArtifact) (artifactpypi.WheelInspection, domain.InspectionReport, error) {
	inspection, report, err := i.inspect(ctx, artifact, false)
	if err != nil || (artifact.Identity().Variant() != "wheel" && artifact.Identity().Variant() != "derived-wheel") {
		return artifactpypi.WheelInspection{}, report, err
	}
	wheel, ok := inspection.(artifactpypi.WheelInspection)
	if !ok {
		// Finding-only static results intentionally have no typed inspection.
		// Preserve them so CompositeInspector can fail closed before dynamic
		// inspection instead of masking the concrete finding.
		if len(report.Findings()) != 0 {
			return artifactpypi.WheelInspection{}, report, nil
		}
		return artifactpypi.WheelInspection{}, domain.InspectionReport{}, errors.New("PyPI wheel static inspection is unavailable")
	}
	return wheel, report, nil
}

func (i *StaticInspector) InspectSdist(ctx context.Context, artifact domain.AcquiredArtifact) (artifactpypi.SdistInspection, error) {
	inspection, _, err := i.inspectArchive(ctx, artifact)
	if err != nil || artifact.Identity().Variant() != "sdist" {
		return artifactpypi.SdistInspection{}, err
	}
	sdist, ok := inspection.(artifactpypi.SdistInspection)
	if !ok {
		return artifactpypi.SdistInspection{}, errors.New("PyPI sdist static inspection is unavailable")
	}
	return sdist, nil
}

func (i *StaticInspector) inspect(ctx context.Context, artifact domain.AcquiredArtifact, graphSdist bool) (any, domain.InspectionReport, error) {
	inspection, archive, err := i.inspectArchive(ctx, artifact)
	if err != nil {
		return inspection, archive, err
	}
	if graphSdist && len(archive.Findings()) == 0 {
		diagnostic, err := domain.NewInspectionDiagnostic(domain.InspectionDiagnosticSdistDynamicUnavailable, "")
		if err != nil {
			return nil, domain.InspectionReport{}, err
		}
		archive, err = domain.NewInspectionReportWithDiagnostic(archive.Execution(), archive.Findings(), archive.Evidence(), diagnostic)
		if err != nil {
			return nil, domain.InspectionReport{}, err
		}
	}
	if i.source == nil {
		return inspection, archive, nil
	}
	var content domain.InspectionReport
	switch measured := inspection.(type) {
	case artifactpypi.WheelInspection:
		content, err = i.inspectSourceContent(ctx, artifact, measured.PythonSourceInventory())
	case artifactpypi.SdistInspection:
		content, err = i.inspectSourceContent(ctx, artifact, measured.PythonSourceInventory)
	default:
		content, err = i.source.report(artifact, domain.ExecutionNotExecuted, "S04_SOURCE_ARCHIVE_UNAVAILABLE", "Python source inspection requires a verified archive.", "")
	}
	if err != nil {
		return nil, archive, err
	}
	combined, err := domain.NewCompositeInspectionReport([]domain.InspectionReport{archive, content})
	return inspection, combined, err
}

func (i *StaticInspector) inspectArchive(ctx context.Context, artifact domain.AcquiredArtifact) (any, domain.InspectionReport, error) {
	if ctx == nil || ctx.Err() != nil || i == nil {
		return nil, domain.InspectionReport{}, errors.New("PyPI static inspection request is invalid")
	}
	if _, ok := artifactpypi.ProfileForSource(artifact.Identity().Source()); !ok {
		return nil, domain.InspectionReport{}, errors.New("PyPI static inspection source is unsupported")
	}
	path, filename, err := i.artifactPath(artifact)
	if err != nil {
		return nil, domain.InspectionReport{}, err
	}
	declared, ok := artifact.DeclaredIntegrity()
	if !ok || !strings.HasPrefix(declared, "sha256:") {
		return nil, domain.InspectionReport{}, errors.New("PyPI static inspection lacks declared SHA-256")
	}
	declared = strings.TrimPrefix(declared, "sha256:")
	file, err := os.Open(path)
	if err != nil {
		return nil, domain.InspectionReport{}, errors.New("open controlled PyPI distribution")
	}
	defer file.Close()
	var summary string
	switch artifact.Identity().Variant() {
	case "wheel", "derived-wheel":
		resourcePolicy := artifactpypi.ResourcePolicyFromContext(ctx)
		info, inspectErr := artifactpypi.InspectWheelForSourceInScope(ctx, file, int64(artifact.SizeBytes()), filename, declared, i.target, resourcePolicy.WheelLimits(), artifact.Identity().Source())
		if inspectErr != nil {
			cause, stage := wheelDiagnostic(inspectErr)
			return nil, i.violation(ctx, artifact, "M5_WHEEL_STATIC_INVALID", cause, stage), nil
		}
		var uncompressed int64
		for _, item := range info.Files {
			if item.Size < 0 || uncompressed > resourcePolicy.WheelLimits().MaxUncompressed-item.Size {
				return nil, i.violation(ctx, artifact, "M5_WHEEL_RESOURCE_EXCEEDED", domain.InspectionDiagnosticResourceExceeded, domain.InspectionDiagnosticStagePerArtifactUncompressed), nil
			}
			uncompressed += item.Size
		}
		if artifactpypi.ChargeUncompressedFromContext(ctx, uncompressed) != nil {
			return nil, i.violation(ctx, artifact, "M5_WHEEL_RESOURCE_EXCEEDED", domain.InspectionDiagnosticResourceExceeded, domain.InspectionDiagnosticStageGraphUncompressed), nil
		}
		if artifactpypi.ChargeFilesFromContext(ctx, int64(len(info.Files))) != nil {
			return nil, i.violation(ctx, artifact, "M5_WHEEL_RESOURCE_EXCEEDED", domain.InspectionDiagnosticResourceExceeded, domain.InspectionDiagnosticStageGraphUncompressed), nil
		}
		inventory := info.PythonSourceInventory()
		summary = fmt.Sprintf("PyPI wheel static inspection completed with %d RECORD entries. Python .py members=%d; source manifest SHA256=%s.",
			len(info.Files), inventory.MemberCount, inventory.ManifestSHA256)
		return info, i.complete(ctx, artifact, "pypi-wheel-static", summary), nil
	case "sdist":
		info, inspectErr := artifactpypi.InspectSdist(file, filename, declared, artifactpypi.DefaultSdistLimits())
		if inspectErr != nil {
			return nil, i.violation(ctx, artifact, "M5_SDIST_STATIC_INVALID", domain.InspectionDiagnosticStaticFinding, ""), nil
		}
		inventory := info.PythonSourceInventory
		summary = fmt.Sprintf("PyPI PEP 517 source distribution static inspection completed. Python .py members=%d; source manifest SHA256=%s.",
			inventory.MemberCount, inventory.ManifestSHA256)
		return info, i.complete(ctx, artifact, "pypi-sdist-static", summary), nil
	default:
		return nil, domain.InspectionReport{}, errors.New("PyPI distribution variant is unsupported")
	}
}

func (i *StaticInspector) artifactPath(artifact domain.AcquiredArtifact) (string, string, error) {
	directory, filenameRecord, name, err := i.artifactLocation(artifact)
	if err != nil {
		return "", "", err
	}
	filenameBytes, err := os.ReadFile(filepath.Join(directory, filenameRecord))
	filename := string(filenameBytes)
	if err != nil || filename == "" || strings.ContainsAny(filename, `/\\`) {
		return "", "", errors.New("PyPI intake filename is invalid")
	}
	variant, ok := pypiVariant(filename)
	if !ok || (variant != artifact.Identity().Variant() && !(variant == "wheel" && artifact.Identity().Variant() == "derived-wheel")) {
		return "", "", errors.New("PyPI intake filename does not match Artifact")
	}
	return filepath.Join(directory, name), filename, nil
}

// artifactLocation shares handle routing without reading mutable intake data.
func (i *StaticInspector) artifactLocation(artifact domain.AcquiredArtifact) (string, string, string, error) {
	parts := strings.Split(artifact.ContentHandle(), ":")
	if len(parts) != 3 || parts[0] != "intake" || parts[2] != artifact.Identity().Variant() {
		return "", "", "", errors.New("PyPI intake handle is invalid")
	}
	runID, err := domain.ParseRunID(parts[1])
	if err != nil {
		return "", "", "", errors.New("PyPI intake handle is invalid")
	}
	directory := filepath.Join(i.intakeRoot, runID.String())
	filenameRecord := "filename"
	if artifact.Identity().Variant() == "derived-wheel" {
		filenameRecord = "derived-filename"
	}
	name := map[string]string{"wheel": "wheel.whl", "derived-wheel": "derived.whl", "sdist": "sdist.tar.gz"}[artifact.Identity().Variant()]
	if name == "" {
		return "", "", "", errors.New("PyPI intake variant is unsupported")
	}
	return directory, filenameRecord, name, nil
}

func pypiVariant(filename string) (string, bool) {
	if strings.HasSuffix(filename, ".whl") {
		return "wheel", true
	}
	if strings.HasSuffix(filename, ".tar.gz") {
		return "sdist", true
	}
	return "", false
}

func (i *StaticInspector) complete(ctx context.Context, artifact domain.AcquiredArtifact, kind, summary string) domain.InspectionReport {
	checkID, _ := domain.NewCheckID("pypi-static-archive")
	check, _ := domain.NewCheckExecution(checkID, domain.CheckInspection, true, domain.CapabilitySupported, domain.ExecutionCompleted, "", i.checkProfile(ctx))
	evidenceID, _ := domain.NewEvidenceID("pypi-static-archive-result")
	evidence, _ := domain.NewEvidence(evidenceID, checkID, artifact.Identity(), artifact.Digest(), kind, summary)
	report, _ := domain.NewInspectionReport(check, nil, []domain.Evidence{evidence})
	return report
}

func (i *StaticInspector) violation(ctx context.Context, artifact domain.AcquiredArtifact, code string, cause domain.InspectionDiagnosticCause, stage domain.InspectionDiagnosticStage) domain.InspectionReport {
	checkID, _ := domain.NewCheckID("pypi-static-archive")
	check, _ := domain.NewCheckExecution(checkID, domain.CheckInspection, true, domain.CapabilitySupported, domain.ExecutionCompleted, "", i.checkProfile(ctx))
	evidenceID, _ := domain.NewEvidenceID("pypi-static-archive-result")
	evidence, _ := domain.NewEvidence(evidenceID, checkID, artifact.Identity(), artifact.Digest(), "pypi-static-archive", "PyPI static archive inspection rejected the distribution.")
	finding, _ := domain.NewFinding(code, []domain.EvidenceID{evidenceID})
	diagnostic, _ := domain.NewInspectionDiagnostic(cause, stage)
	report, _ := domain.NewInspectionReportWithDiagnostic(check, []domain.Finding{finding}, []domain.Evidence{evidence}, diagnostic)
	return report
}

func wheelDiagnostic(err error) (domain.InspectionDiagnosticCause, domain.InspectionDiagnosticStage) {
	stage, ok := artifactpypi.WheelValidationStageOf(err)
	if !ok {
		return domain.InspectionDiagnosticInvalidWheel, domain.InspectionDiagnosticStageOther
	}
	switch stage {
	case artifactpypi.WheelValidationCompressed:
		return domain.InspectionDiagnosticResourceExceeded, domain.InspectionDiagnosticStagePerArtifactCompressed
	case artifactpypi.WheelValidationUncompressed:
		return domain.InspectionDiagnosticResourceExceeded, domain.InspectionDiagnosticStagePerArtifactUncompressed
	case artifactpypi.WheelValidationFileCount:
		return domain.InspectionDiagnosticResourceExceeded, domain.InspectionDiagnosticStageFileCount
	case artifactpypi.WheelValidationMetadata:
		return domain.InspectionDiagnosticResourceExceeded, domain.InspectionDiagnosticStageMetadata
	case artifactpypi.WheelValidationFilename:
		return domain.InspectionDiagnosticInvalidWheel, domain.InspectionDiagnosticStageFilename
	case artifactpypi.WheelValidationCompatibility:
		return domain.InspectionDiagnosticInvalidWheel, domain.InspectionDiagnosticStageCompatibility
	case artifactpypi.WheelValidationZIP:
		return domain.InspectionDiagnosticInvalidWheel, domain.InspectionDiagnosticStageZIP
	case artifactpypi.WheelValidationDigest:
		return domain.InspectionDiagnosticInvalidWheel, domain.InspectionDiagnosticStageDigest
	case artifactpypi.WheelValidationMetadataIdentity:
		return domain.InspectionDiagnosticInvalidWheel, domain.InspectionDiagnosticStageMetadataIdentity
	case artifactpypi.WheelValidationDistInfoIdentity:
		return domain.InspectionDiagnosticInvalidWheel, domain.InspectionDiagnosticStageDistInfoIdentity
	case artifactpypi.WheelValidationWheelTag:
		return domain.InspectionDiagnosticInvalidWheel, domain.InspectionDiagnosticStageWheelTag
	case artifactpypi.WheelValidationRecord:
		return domain.InspectionDiagnosticInvalidWheel, domain.InspectionDiagnosticStageRecord
	case artifactpypi.WheelValidationFileType:
		return domain.InspectionDiagnosticInvalidWheel, domain.InspectionDiagnosticStageFileType
	default:
		return domain.InspectionDiagnosticInvalidWheel, domain.InspectionDiagnosticStageOther
	}
}

func (i *StaticInspector) checkProfile(ctx context.Context) domain.ContentDigest {
	profile, _ := domain.CheckProfileDigest(staticCheckProfileName, fmt.Sprintf("%q|%s", []string{i.target.Python, i.target.ABI, i.target.Platform}, pythonInspectionProfileDescriptor(ctx)))
	return profile
}

func (i *StaticInspector) ExpectedChecks(ctx context.Context, artifact domain.AcquiredArtifact, kind domain.CheckKind) ([]domain.CheckRequirement, error) {
	if i == nil || ctx == nil || ctx.Err() != nil || kind != domain.CheckInspection {
		return nil, errors.New("pypi static declaration is invalid")
	}
	if _, ok := artifactpypi.ProfileForSource(artifact.Identity().Source()); !ok {
		return nil, errors.New("pypi static source is unsupported")
	}
	id, _ := domain.NewCheckID("pypi-static-archive")
	requirement, err := domain.NewCheckRequirement(id, kind, true, i.checkProfile(ctx))
	if err != nil || i.source == nil {
		return []domain.CheckRequirement{requirement}, err
	}
	source, err := domain.NewCheckRequirement(i.source.check, kind, true, i.source.profile)
	if err != nil {
		return nil, err
	}
	return []domain.CheckRequirement{requirement, source}, nil
}

// Controlled policy values and the root lane are configuration, not artifact
// output. Including the value keeps rule limits owned by ResourcePolicy.
func pythonInspectionProfileDescriptor(ctx context.Context) string {
	return fmt.Sprintf("%q|%#v", artifactpypi.RootSourceProfileNameFromContext(ctx), artifactpypi.ResourcePolicyFromContext(ctx))
}
