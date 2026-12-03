//go:build !linux

package bootstrap

import (
	"context"

	"github.com/rahoney/heliopause/internal/cli"
	"github.com/rahoney/heliopause/internal/hosttool"
	inspectionnpm "github.com/rahoney/heliopause/internal/inspection/npm"
	"github.com/rahoney/heliopause/internal/releaseinstall"
	"github.com/rahoney/heliopause/internal/runtimeidentity"
	"github.com/rahoney/heliopause/internal/sandbox"
)

func commandRuntime(ctx context.Context) (context.Context, func() error, error) { return ctx, nil, nil }

func newNPMArtifactInspector(_ context.Context, intake string, _ *hosttool.Executor, _ *sandbox.ObserverSupervisor) (*inspectionnpm.Inspector, error) {
	return inspectionnpm.NewInspector(intake)
}

func installationAndHostChecks(ctx context.Context, root string) []cli.DoctorCheck {
	installation := releaseinstall.CheckInstallation(root)
	return append([]cli.DoctorCheck{{Name: installation.Name, Healthy: installation.Healthy, Detail: installation.Detail}}, doctorHostChecks(ctx, runtimeidentity.SourceScannerImage{})...)
}

func TryProtectedHealth(context.Context, []string) (bool, error) { return false, nil }
