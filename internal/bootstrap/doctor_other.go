//go:build !linux

package bootstrap

import (
	"context"

	"github.com/rahoney/heliopause/internal/cli"
	"github.com/rahoney/heliopause/internal/runtimeidentity"
)

func doctorHostChecks(context.Context, runtimeidentity.SourceScannerImage) []cli.DoctorCheck {
	return []cli.DoctorCheck{
		{Name: "trusted-host-runtime", Detail: "LINUX_AMD64_REQUIRED"},
		{Name: "observer-helper", Detail: "LINUX_AMD64_REQUIRED"},
		{Name: "sandbox-responder", Detail: "LINUX_AMD64_REQUIRED"},
		{Name: "network-policy-service", Detail: "LINUX_AMD64_REQUIRED"},
		{Name: "runtime-images", Detail: "LINUX_AMD64_REQUIRED"},
	}
}
