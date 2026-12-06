package gomodule

import (
	"context"
	"errors"
	"io"

	artifactgo "github.com/rahoney/heliopause/internal/artifact/gomodule"
	"github.com/rahoney/heliopause/internal/core/domain"
	"github.com/rahoney/heliopause/internal/inspection/sourceproject"
)

const (
	goSourceProfile = "go-source-rules-v1/ast-grep-0.51.3/go-grammar-0.25.0"
	goSourceCheck   = "go-source-content"
	goSourceRule    = "GO_ENV_TO_SHELL_COMMAND"
	goSourceFinding = "S04_GO_SUSPICIOUS_SOURCE"
)

func (i *StaticInspector) WithSourceContent(scan func(context.Context, io.Reader) ([]byte, error), supply domain.ContentDigest) (*sourceproject.Inspector, error) {
	if i == nil {
		return nil, errors.New("go source inspection requires a static inspector")
	}
	return sourceproject.NewInspector(sourceproject.Profile{
		Source: artifactgo.Source(), Language: "go", Worker: goSourceProfile, Rule: goSourceRule,
		Check: goSourceCheck, Evidence: "go-source-content-result", Finding: goSourceFinding,
		LimitationPrefix: "S04_GO_SOURCE", Coverage: "Go source profile covers .go members outside testdata directories",
	}, supply, scan, i.inspect, i.ExpectedChecks)
}
