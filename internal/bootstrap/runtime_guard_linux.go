//go:build linux

package bootstrap

import (
	"context"
	"io"

	artifactpypi "github.com/rahoney/heliopause/internal/artifact/pypi"
	"github.com/rahoney/heliopause/internal/cli"
	"github.com/rahoney/heliopause/internal/core/domain"
	"github.com/rahoney/heliopause/internal/core/ports"
	"github.com/rahoney/heliopause/internal/hosttool"
	inspectioncargo "github.com/rahoney/heliopause/internal/inspection/cargo"
	inspectiongo "github.com/rahoney/heliopause/internal/inspection/gomodule"
	inspectionnpm "github.com/rahoney/heliopause/internal/inspection/npm"
	inspectionpypi "github.com/rahoney/heliopause/internal/inspection/pypi"
	"github.com/rahoney/heliopause/internal/releaseactivation"
	"github.com/rahoney/heliopause/internal/releaseinstall"
	"github.com/rahoney/heliopause/internal/runtimeidentity"
	"github.com/rahoney/heliopause/internal/sandbox"
)

type commandRuntimeKey struct{}

func commandRuntime(ctx context.Context) (context.Context, func() error, error) {
	lease, err := releaseactivation.AcquireRuntimeLease(ctx)
	if err != nil {
		return ctx, nil, err
	}
	if lease == nil {
		return ctx, nil, nil
	}
	return context.WithValue(ctx, commandRuntimeKey{}, lease), lease.Close, nil
}

func newNPMArtifactInspector(ctx context.Context, intake string, executor *hosttool.Executor, observer *sandbox.ObserverSupervisor) (*inspectionnpm.Inspector, error) {
	inspector, err := inspectionnpm.NewInspector(intake)
	if err != nil {
		return nil, err
	}
	scan, supply, err := sourceContentScanner(ctx, executor, observer, true)
	if err != nil {
		return nil, err
	}
	if scan == nil {
		return inspector, nil
	}
	return inspector.WithSourceContent(scan, supply)
}

func newPyPIStaticInspector(ctx context.Context, intake string, target artifactpypi.WheelTarget, executor *hosttool.Executor, observer *sandbox.ObserverSupervisor) (*inspectionpypi.StaticInspector, error) {
	inspector, err := inspectionpypi.NewStaticInspector(intake, target)
	if err != nil {
		return nil, err
	}
	scan, supply, err := sourceContentScanner(ctx, executor, observer, false)
	if err != nil {
		return nil, err
	}
	if scan == nil {
		return inspector, nil
	}
	return inspector.WithDistributionContent(scan, supply)
}

func newGoModuleInspector(ctx context.Context, intake string, executor *hosttool.Executor, observer *sandbox.ObserverSupervisor) (ports.Inspection, error) {
	inspector, err := inspectiongo.NewStaticInspector(intake)
	if err != nil {
		return nil, err
	}
	scan, supply, err := sourceContentScanner(ctx, executor, observer, false)
	if err != nil {
		return nil, err
	}
	if scan == nil {
		return inspector, nil
	}
	return inspector.WithSourceContent(scan, supply)
}

func newCargoInspector(ctx context.Context, intake string, executor *hosttool.Executor, observer *sandbox.ObserverSupervisor) (ports.Inspection, error) {
	inspector, err := inspectioncargo.NewStaticInspector(intake)
	if err != nil {
		return nil, err
	}
	scan, supply, err := sourceContentScanner(ctx, executor, observer, false)
	if err != nil {
		return nil, err
	}
	if scan == nil {
		return inspector, nil
	}
	return inspector.WithSourceContent(scan, supply)
}

func sourceContentScanner(ctx context.Context, executor *hosttool.Executor, observer *sandbox.ObserverSupervisor, allowLegacyNPM bool) (func(context.Context, io.Reader) ([]byte, error), domain.ContentDigest, error) {
	lease, _ := ctx.Value(commandRuntimeKey{}).(*releaseactivation.RuntimeLease)
	if lease == nil {
		return nil, domain.ContentDigest{}, nil
	}
	installed, err := lease.Installed()
	if err != nil {
		return nil, domain.ContentDigest{}, err
	}
	if !installed.Manifest().HasSourceScanner() {
		return nil, domain.ContentDigest{}, nil
	}
	return newSourceContentScanner(executor, observer, installed.SourceScannerImage(), allowLegacyNPM)
}

func newSourceContentScanner(executor *hosttool.Executor, observer *sandbox.ObserverSupervisor, image runtimeidentity.SourceScannerImage, allowLegacyNPM bool) (func(context.Context, io.Reader) ([]byte, error), domain.ContentDigest, error) {
	// The fixed rc.10 image only implements the npm profile.
	if !allowLegacyNPM && image.ArchiveSHA256 == runtimeidentity.SourceScannerArchiveSHA256 {
		return nil, domain.ContentDigest{}, nil
	}
	supply, err := domain.NewSHA256Digest(image.ArchiveSHA256)
	if err != nil {
		return nil, domain.ContentDigest{}, err
	}
	scan, err := sandbox.NewProtectedSourceScanner(executor, observer, image)
	if err != nil {
		return nil, domain.ContentDigest{}, err
	}
	return scan, supply, nil
}

func installationAndHostChecks(ctx context.Context, root string) (checks []cli.DoctorCheck) {
	lease, err := releaseactivation.AcquireRuntimeLease(ctx)
	if err != nil {
		return []cli.DoctorCheck{{Name: "release-installation", Detail: "SELF_UPDATE_PROTECTED_RUNTIME_UNAVAILABLE"}}
	}
	var scanner runtimeidentity.SourceScannerImage
	if lease != nil {
		root = releaseinstall.SystemInstallRoot
		defer func() {
			if err := lease.Close(); err != nil {
				checks = append(checks, cli.DoctorCheck{Name: "release-installation", Detail: "SELF_UPDATE_RUNTIME_LEASE_CLOSE_FAILED"})
			}
		}()
		installed, err := lease.Installed()
		if err != nil {
			return []cli.DoctorCheck{{Name: "release-installation", Detail: "SELF_UPDATE_PROTECTED_RUNTIME_UNAVAILABLE"}}
		}
		scanner = installed.SourceScannerImage()
		if installed.Manifest().HasSourceScanner() && !scanner.Valid() {
			return []cli.DoctorCheck{{Name: "source-scanner-image", Detail: "SOURCE_SCANNER_IMAGE_UNAVAILABLE"}}
		}
	}
	installation := releaseinstall.CheckInstallation(root)
	return append([]cli.DoctorCheck{{Name: installation.Name, Healthy: installation.Healthy, Detail: installation.Detail}}, doctorHostChecks(ctx, scanner)...)
}

// TryProtectedHealth handles only the fixed inherited-channel operation.
// No user-selected command, target or privilege bypass is accepted.
func TryProtectedHealth(ctx context.Context, args []string) (bool, error) {
	if len(args) != 1 || args[0] != releaseactivation.ProtectedHealthArgument {
		return false, nil
	}
	return true, releaseactivation.RunProtectedHealth(ctx, func(healthContext context.Context, full bool) error {
		return checkProtectedCompatibilityHealth(healthContext, full, (doctorService{}).Diagnose, Run)
	})
}

func checkProtectedCompatibilityHealth(ctx context.Context, full bool, diagnose func(context.Context) cli.DoctorReport, run func(context.Context, []string, io.Writer, io.Writer) error) error {
	if !diagnose(ctx).Healthy {
		return releaseactivation.ErrHealth
	}
	if !full {
		return nil
	}
	return run(ctx, []string{"npm", "inspect", "is-number@7.0.0", "--output", "json"}, io.Discard, io.Discard)
}
