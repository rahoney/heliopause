package cargo

import (
	"context"
	"errors"
	"io"

	artifactcargo "github.com/rahoney/heliopause/internal/artifact/cargo"
	"github.com/rahoney/heliopause/internal/core/domain"
	"github.com/rahoney/heliopause/internal/inspection/sourceproject"
)

const (
	rustSourceProfile = "rust-source-rules-v1/ast-grep-0.51.3/rust-grammar-0.24.2"
	rustSourceCheck   = "cargo-source-content"
	rustSourceRule    = "RUST_ENV_TO_SHELL_COMMAND"
	rustSourceFinding = "S04_CARGO_SUSPICIOUS_SOURCE"
)

func (i *StaticInspector) WithSourceContent(scan func(context.Context, io.Reader) ([]byte, error), supply domain.ContentDigest) (*sourceproject.Inspector, error) {
	if i == nil {
		return nil, errors.New("cargo source inspection requires a static inspector")
	}
	return sourceproject.NewInspector(sourceproject.Profile{
		Source: artifactcargo.Source(), Language: "rust", Worker: rustSourceProfile, Rule: rustSourceRule,
		Check: rustSourceCheck, Evidence: "cargo-source-content-result", Finding: rustSourceFinding,
		LimitationPrefix: "S04_CARGO_SOURCE", Coverage: "Rust source profile covers regular .rs members of the verified crate",
	}, supply, scan, i.inspect, i.ExpectedChecks)
}
