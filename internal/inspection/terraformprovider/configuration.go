package terraformprovider

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"strings"
	"unicode"
	"unicode/utf8"

	artifact "github.com/rahoney/heliopause/internal/artifact/terraformprovider"
	"github.com/rahoney/heliopause/internal/core/domain"
	"github.com/rahoney/heliopause/internal/inspection/sourcewire"
)

const nativeProfile = "hcl-source-rules-v1/ast-grep-0.51.3/hcl-grammar-1.1.0"
const localExecRule = "HCL_LOCAL_EXEC_VARIABLE_COMMAND"

type ConfigurationInspector struct {
	scan  func(context.Context, io.Reader) ([]byte, error)
	check domain.CheckRequirement
}

func NewConfigurationInspector(scan func(context.Context, io.Reader) ([]byte, error), supply domain.ContentDigest) (*ConfigurationInspector, error) {
	if scan == nil || supply.String() == "" {
		return nil, errors.New("terraform configuration inspection requires the protected source scanner")
	}
	id, _ := domain.NewCheckID(artifact.ConfigurationSourceCheck)
	profile, err := domain.CheckProfileDigest("terraform-project-configuration-v1", nativeProfile+"/hcl-json-template-2.24.0/"+supply.String())
	if err != nil {
		return nil, err
	}
	check, err := domain.NewCheckRequirement(id, domain.CheckInspection, true, profile)
	if err != nil {
		return nil, err
	}
	return &ConfigurationInspector{scan, check}, nil
}

func (i *ConfigurationInspector) ExpectedCheck() domain.CheckRequirement { return i.check }

type configurationCoverage struct {
	native, json, hits int
	first              string
	limited            bool
}

func (c *configurationCoverage) record(path string, findings []sourcewire.Finding) {
	c.hits += len(findings)
	if c.first == "" && len(findings) > 0 {
		span := findings[0].Bytes
		c.first = fmt.Sprintf(" Rule %s at member path SHA-256 %x, bytes %d to %d.", localExecRule, sha256.Sum256([]byte(path)), span.Start, span.End)
	}
}

func (i *ConfigurationInspector) Inspect(ctx context.Context, run domain.RunID, identity domain.ResolvedArtifactIdentity, control domain.ProjectControlFile) (domain.InspectionReport, error) {
	if ctx == nil || run.String() == "" {
		return domain.InspectionReport{}, errors.New("terraform configuration inspection needs a bound Run")
	}
	var coverage configurationCoverage
	var native []artifact.ConfigurationMember
	members, err := artifact.ConfigurationMembers(control)
	if err != nil {
		coverage.limited = true
	}
	for _, member := range members {
		if strings.HasSuffix(member.Path, ".tf.json") {
			findings, complete := jsonLocalExecCommands(member)
			coverage.record(member.Path, findings)
			if complete {
				coverage.json++
			} else {
				coverage.limited = true
			}
		} else {
			native = append(native, member)
		}
	}
	if len(native) != 0 {
		report, err := i.scanNative(ctx, run.String(), control.Digest().String(), native)
		if err != nil {
			coverage.limited = true
		} else {
			for index, row := range report.Members {
				coverage.record(native[index].Path, row.Findings)
				if row.Status == sourcewire.Complete {
					coverage.native++
				} else {
					coverage.limited = true
				}
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return domain.InspectionReport{}, err
	}
	return i.configurationReport(identity, control.Digest(), coverage)
}

func (i *ConfigurationInspector) scanNative(ctx context.Context, run, subject string, members []artifact.ConfigurationMember) (sourcewire.Report, error) {
	var request bytes.Buffer
	if err := sourcewire.WriteFrame(&request, struct {
		Schema string `json:"schema"`
		Run    string `json:"run"`
	}{sourcewire.Schema, run}); err != nil {
		return sourcewire.Report{}, err
	}
	for _, member := range members {
		if len(member.Path) > sourcewire.MemberPathLimit || strings.ContainsAny(member.Path, ":\\") || strings.ContainsFunc(member.Path, unicode.IsControl) {
			return sourcewire.Report{}, errors.New("terraform configuration member path exceeds scanner bounds")
		}
		if err := sourcewire.WriteFrame(&request, struct {
			Subject  string `json:"subject"`
			Member   string `json:"member"`
			Language string `json:"language"`
			Size     int    `json:"size"`
		}{subject, member.Path, "hcl", len(member.Body)}); err != nil {
			return sourcewire.Report{}, err
		}
		request.Write(member.Body)
	}
	request.Write([]byte{0, 0, 0, 0})
	output, err := i.scan(ctx, io.NopCloser(&request))
	if err != nil || request.Len() != 0 {
		return sourcewire.Report{}, errors.New("protected terraform configuration inspection did not finish")
	}
	report, err := sourcewire.DecodeReport(output, nativeProfile, run, len(members))
	if err != nil {
		return sourcewire.Report{}, err
	}
	for index, member := range members {
		row := report.Members[index]
		digest := fmt.Sprintf("%x", sha256.Sum256(member.Body))
		if row.Key != sourcewire.MemberKey(run, subject, member.Path, "hcl", digest) ||
			!sourcewire.ValidUTF8Result(row, member.Body, localExecRule) ||
			((row.Status == sourcewire.Complete || row.Status == sourcewire.OutputIncomplete) && !utf8.Valid(member.Body)) {
			return sourcewire.Report{}, errors.New("terraform configuration scanner report differs from the request")
		}
	}
	return report, nil
}

func (i *ConfigurationInspector) configurationReport(identity domain.ResolvedArtifactIdentity, digest domain.ContentDigest, coverage configurationCoverage) (domain.InspectionReport, error) {
	status, limit, kind := domain.ExecutionCompleted, "", artifact.ConfigurationSourceClear
	if coverage.limited {
		status, limit, kind = domain.ExecutionIncomplete, "S04_TERRAFORM_CONFIGURATION_INCOMPLETE", artifact.ConfigurationSourceCheck
	} else if coverage.hits != 0 {
		kind = artifact.ConfigurationSourceCheck
	}
	execution, err := domain.NewCheckExecution(i.check.ID(), i.check.Kind(), i.check.Required(), domain.CapabilitySupported, status, limit, i.check.ProfileDigest())
	if err != nil {
		return domain.InspectionReport{}, err
	}
	id, _ := domain.NewEvidenceID(artifact.ConfigurationSourceEvidence)
	summary := fmt.Sprintf("Terraform configuration: %d native and %d JSON members completed. Rule locations measured: %d.%s", coverage.native, coverage.json, coverage.hits, coverage.first)
	evidence, err := domain.NewEvidence(id, i.check.ID(), identity, digest, kind, summary, i.check.ProfileDigest())
	if err != nil {
		return domain.InspectionReport{}, err
	}
	var findings []domain.Finding
	if status == domain.ExecutionCompleted && coverage.hits != 0 {
		finding, err := domain.NewFinding("S04_TERRAFORM_SUSPICIOUS_CONFIGURATION", []domain.EvidenceID{id})
		if err != nil {
			return domain.InspectionReport{}, err
		}
		findings = append(findings, finding)
	}
	return domain.NewInspectionReport(execution, findings, []domain.Evidence{evidence})
}
