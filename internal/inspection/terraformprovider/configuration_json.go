package terraformprovider

import (
	"encoding/json"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	artifact "github.com/rahoney/heliopause/internal/artifact/terraformprovider"
	"github.com/rahoney/heliopause/internal/inspection/sourcewire"
)

func jsonLocalExecCommands(member artifact.ConfigurationMember) ([]sourcewire.Finding, bool) {
	body, err := member.JSONBody()
	if err != nil {
		return nil, false
	}
	parents, _, diagnostics := body.PartialContent(&hcl.BodySchema{Blocks: []hcl.BlockHeaderSchema{
		{Type: "resource", LabelNames: []string{"type", "name"}},
		{Type: "removed"},
	}})
	if diagnostics.HasErrors() {
		return nil, false
	}
	var findings []sourcewire.Finding
	for _, parent := range parents.Blocks {
		provisioners, _, diagnostics := parent.Body.PartialContent(&hcl.BodySchema{Blocks: []hcl.BlockHeaderSchema{
			{Type: "provisioner", LabelNames: []string{"type"}},
		}})
		if diagnostics.HasErrors() {
			return findings, false
		}
		for _, block := range provisioners.Blocks {
			if block.Labels[0] != "local-exec" {
				continue
			}
			attributes, _, diagnostics := block.Body.PartialContent(&hcl.BodySchema{Attributes: []hcl.AttributeSchema{
				{Name: "command", Required: true},
			}})
			if diagnostics.HasErrors() {
				return findings, false
			}
			span := attributes.Attributes["command"].Expr.Range()
			matched, complete := directJSONVariable(member.Body, span)
			if !complete || matched && len(findings) >= sourcewire.FindingLimit {
				return findings, false
			}
			if matched {
				finding := sourcewire.Finding{Rule: localExecRule}
				finding.Bytes.Start, finding.Bytes.End = span.Start.Byte, span.End.Byte
				findings = append(findings, finding)
			}
		}
	}
	return findings, true
}

func directJSONVariable(body []byte, span hcl.Range) (matched, complete bool) {
	start, end := span.Start.Byte, span.End.Byte
	if start < 0 || end <= start || end > len(body) || body[start] != '"' {
		return false, false
	}
	var stringValue string
	if err := json.Unmarshal(body[start:end], &stringValue); err != nil {
		return false, false
	}
	expression, err := artifact.ParseConfigurationTemplate(stringValue)
	if err != nil {
		return false, false
	}
	wrapped, ok := expression.(*hclsyntax.TemplateWrapExpr)
	if !ok {
		return false, true
	}
	traversal, diagnostics := hcl.AbsTraversalForExpr(wrapped.Wrapped)
	if diagnostics.HasErrors() || len(traversal) != 2 || traversal.RootName() != "var" {
		return false, true
	}
	_, direct := traversal[1].(hcl.TraverseAttr)
	return direct, true
}
