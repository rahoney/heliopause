//go:build !linux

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
	"github.com/rahoney/heliopause/internal/releaseinstall"
	"github.com/rahoney/heliopause/internal/runtimeidentity"
	"github.com/rahoney/heliopause/internal/sandbox"
)

func commandRuntime(ctx context.Context) (context.Context, func() error, error) { return ctx, nil, nil }

func newNPMArtifactInspector(_ context.Context, intake string, _ *hosttool.Executor, _ *sandbox.ObserverSupervisor) (*inspectionnpm.Inspector, error) {
	return inspectionnpm.NewInspector(intake)
}

func newPyPIStaticInspector(_ context.Context, intake string, target artifactpypi.WheelTarget, _ *hosttool.Executor, _ *sandbox.ObserverSupervisor) (*inspectionpypi.StaticInspector, error) {
	return inspectionpypi.NewStaticInspector(intake, target)
}

func newGoModuleInspector(_ context.Context, intake string, _ *hosttool.Executor, _ *sandbox.ObserverSupervisor) (ports.Inspection, error) {
	return inspectiongo.NewStaticInspector(intake)
}

func newCargoInspector(_ context.Context, intake string, _ *hosttool.Executor, _ *sandbox.ObserverSupervisor) (ports.Inspection, error) {
	return inspectioncargo.NewStaticInspector(intake)
}

func sourceContentScanner(context.Context, *hosttool.Executor, *sandbox.ObserverSupervisor, bool) (func(context.Context, io.Reader) ([]byte, error), domain.ContentDigest, error) {
	return nil, domain.ContentDigest{}, nil
}

func installationAndHostChecks(ctx context.Context, root string) []cli.DoctorCheck {
	installation := releaseinstall.CheckInstallation(root)
	return append([]cli.DoctorCheck{{Name: installation.Name, Healthy: installation.Healthy, Detail: installation.Detail}}, doctorHostChecks(ctx, runtimeidentity.SourceScannerImage{})...)
}

func TryProtectedHealth(context.Context, []string) (bool, error) { return false, nil }
