package pypi

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	artifactpypi "github.com/rahoney/heliopause/internal/artifact/pypi"
	"github.com/rahoney/heliopause/internal/core/domain"
	"github.com/rahoney/heliopause/internal/core/ports"
	"github.com/rahoney/heliopause/internal/inspection/content"
	"github.com/rahoney/heliopause/internal/inspection/sourcewire"
)

const (
	pythonSourceProfile = "python-source-rules-v2/ast-grep-0.51.3/python-grammar-1"
	pythonSourceRule    = "PYTHON_DECODE_TO_EVALUATION"
	pythonSourceCheck   = "pypi-source-content"
)

// Severity is assigned by the inspector, never by scanner output. Changing the
// set or interpretation of rules requires a new pythonSourceProfile.
type pythonSourceRuleDefinition struct {
	id, severity string
	version      int
}

var pythonSourceRules = [...]pythonSourceRuleDefinition{
	{pythonSourceRule, "medium", 1},
	{"PYTHON_ENVIRONMENT_POST", "high", 1},
	{"PYTHON_REMOTE_TEXT_EXECUTION", "high", 1},
	{"PYTHON_SERVICE_ENABLE", "medium", 1},
}

type pythonSourceInspection struct {
	wheelELF bool
	scan     func(context.Context, io.Reader) ([]byte, error)
	check    domain.CheckID
	profile  domain.ContentDigest
}

// WithSourceContent enables a required check on a copy of the inspector.
// The composition root must authenticate the supply and protected transport.
func (i *StaticInspector) WithSourceContent(scan func(context.Context, io.Reader) ([]byte, error), supply domain.ContentDigest) (*StaticInspector, error) {
	if i == nil || i.source != nil || scan == nil || supply.String() == "" {
		return nil, errors.New("PyPI source inspection requires a protected scanner supply")
	}
	check, err := domain.NewCheckID(pythonSourceCheck)
	if err != nil {
		return nil, err
	}
	profile, err := domain.CheckProfileDigest("pypi-source-content-v3", pythonSourceProfile+"/"+supply.String())
	if err != nil {
		return nil, err
	}
	configured := *i
	configured.source = &pythonSourceInspection{scan: scan, check: check, profile: profile}
	return &configured, nil
}

// WithDistributionContent enables both protected Python source scanning and
// local ELF inspection of the wheel's installed Python extensions.
func (i *StaticInspector) WithDistributionContent(scan func(context.Context, io.Reader) ([]byte, error), supply domain.ContentDigest) (*StaticInspector, error) {
	configured, err := i.WithSourceContent(scan, supply)
	if err != nil {
		return nil, err
	}
	configured.source.wheelELF = true
	return configured, nil
}

func (i *StaticInspector) inspectDistributionContent(ctx context.Context, artifact domain.AcquiredArtifact, inspection any) (domain.InspectionReport, error) {
	var inventory artifactpypi.PythonSourceInventory
	var extensions *content.ELFInventory
	var inspect artifactpypi.ExtensionInspector
	if i.source.wheelELF && artifact.Identity().Variant() != "sdist" {
		extensions = content.NewWheelELFInventory(artifact)
		inspect = extensions.Inspect
	}
	switch measured := inspection.(type) {
	case artifactpypi.WheelInspection:
		inventory = measured.PythonSourceInventory()
	case artifactpypi.SdistInspection:
		inventory = measured.PythonSourceInventory
	}
	var source domain.InspectionReport
	var err error
	complete := false
	if inspection == nil {
		source, err = i.source.report(artifact, domain.ExecutionNotExecuted, "S04_SOURCE_ARCHIVE_UNAVAILABLE", "Python source inspection requires a verified archive.", "")
	} else {
		files, readErr := i.readPythonContent(ctx, artifact, inventory, artifactpypi.PythonSourceMaxInputBytes, inspect)
		complete = readErr == nil
		if complete {
			source, err = i.inspectSourceContent(ctx, artifact, files)
		} else {
			source, err = i.source.report(artifact, domain.ExecutionIncomplete, "S04_SOURCE_INPUT_UNAVAILABLE", "Exact Python source members could not be verified and read.", "")
		}
	}
	if err != nil || extensions == nil {
		return source, err
	}
	binary, err := extensions.Report(complete)
	if err != nil {
		return domain.InspectionReport{}, err
	}
	return domain.NewCompositeInspectionReport([]domain.InspectionReport{source, binary})
}

func (i *StaticInspector) inspectSourceContent(ctx context.Context, artifact domain.AcquiredArtifact, files []artifactpypi.PythonSourceFile) (domain.InspectionReport, error) {
	if len(files) == 0 {
		return i.source.report(artifact, domain.ExecutionCompleted, "", "No .py members in the verified distribution.", "")
	}
	// ReadPythonSourceInput already validated the private run in this handle.
	run := strings.Split(artifact.ContentHandle(), ":")[1]
	subject := artifact.Digest().String()
	var header bytes.Buffer
	if err := sourcewire.WriteFrame(&header, struct {
		Schema string `json:"schema"`
		Run    string `json:"run"`
	}{sourcewire.Schema, run}); err != nil {
		return domain.InspectionReport{}, err
	}
	parts := make([]io.Reader, 0, 2*len(files)+2)
	parts = append(parts, &header)
	for _, file := range files {
		// Match the receiver's path bound before allocating request metadata.
		if len(file.Path) > sourcewire.MemberPathLimit || !utf8.ValidString(file.Path) {
			return i.source.report(artifact, domain.ExecutionIncomplete, "S04_SOURCE_INPUT_UNAVAILABLE", "A Python member path cannot be sent to the scanner.", "")
		}
		var metadata bytes.Buffer
		if err := sourcewire.WriteFrame(&metadata, struct {
			Subject  string `json:"subject"`
			Member   string `json:"member"`
			Language string `json:"language"`
			Size     int    `json:"size"`
		}{subject, file.Path, "python", len(file.Body)}); err != nil {
			return i.source.report(artifact, domain.ExecutionIncomplete, "S04_SOURCE_INPUT_UNAVAILABLE", "Python member metadata exceeds the scanner request bounds.", "")
		}
		parts = append(parts, &metadata, bytes.NewReader(file.Body))
	}
	end := bytes.NewReader([]byte{0, 0, 0, 0})
	input := io.NopCloser(io.MultiReader(append(parts, end)...))
	output, err := i.source.scan(ctx, input)
	if imageErr, ok := err.(*ports.ScannerImageError); ok && imageErr != nil && imageErr.Cause != nil && ctx.Err() == nil && len(output) == 0 {
		return i.source.report(artifact, domain.ExecutionIncomplete, "S04_SOURCE_IMAGE_UNAVAILABLE", "The protected scanner image could not be verified before launch.", "")
	}
	if err != nil || ctx.Err() != nil || end.Len() != 0 {
		return i.source.report(artifact, domain.ExecutionIncomplete, "S04_SOURCE_EXECUTION_INCOMPLETE", "Protected Python source inspection did not finish with verified observation.", "")
	}
	count, locations, limitation := verifyPythonSourceReport(output, run, subject, files)
	if limitation != "" {
		summary := fmt.Sprintf("Protected Python source inspection is incomplete. Verified rule locations: %d.", count)
		return i.source.report(artifact, domain.ExecutionIncomplete, limitation, summary, locations)
	}
	summary := fmt.Sprintf("Python source profile checked %d .py members. Rule locations measured: %d.", len(files), count)
	return i.source.report(artifact, domain.ExecutionCompleted, "", summary, locations)
}

func verifyPythonSourceReport(output []byte, run, subject string, files []artifactpypi.PythonSourceFile) (int, string, string) {
	const invalid = "S04_SOURCE_REPORT_INVALID"
	report, err := sourcewire.DecodeReport(output, pythonSourceProfile, run, len(files))
	if err != nil {
		return 0, "", invalid
	}
	count, limitation := 0, ""
	var locations [len(pythonSourceRules)]string
	var totals [len(pythonSourceRules)]int
	for index, row := range report.Members {
		file := files[index]
		if row.Key != sourcewire.MemberKey(run, subject, file.Path, "python", file.SHA256) ||
			row.Findings == nil || len(row.Findings) > sourcewire.FindingLimit {
			return 0, "", invalid
		}
		rowLimitation, valid := pythonSourceStatus(row.Status, len(row.Findings))
		if !valid {
			return 0, "", invalid
		}
		if limitation == "" {
			limitation = rowLimitation
		}
		if len(row.Findings) == 0 {
			continue
		}
		boundary, err := pythonSourceBoundary(file.Body)
		if err != nil {
			return 0, "", invalid
		}
		lastStart, lastRule := -1, ""
		for _, finding := range row.Findings {
			start, end := finding.Bytes.Start, finding.Bytes.End
			rule := slices.IndexFunc(pythonSourceRules[:], func(r pythonSourceRuleDefinition) bool { return r.id == finding.Rule })
			if rule < 0 || start < 0 || start < lastStart || (start == lastStart && finding.Rule <= lastRule) || end <= start ||
				end > len(file.Body) || !boundary(start) || !boundary(end) {
				return 0, "", invalid
			}
			lastStart, lastRule = start, finding.Rule
			count++
			totals[rule]++
			if locations[rule] == "" {
				locations[rule] = fmt.Sprintf("member path SHA-256 %x, bytes %d to %d", sha256.Sum256([]byte(file.Path)), start, end)
			}
		}
	}
	var details []string
	for i, location := range locations {
		if location != "" {
			rule := pythonSourceRules[i]
			details = append(details, fmt.Sprintf("Rule %s v%d (%s), %d matches, first at %s.", rule.id, rule.version, rule.severity, totals[i], location))
		}
	}
	return count, strings.Join(details, " "), limitation
}

func pythonSourceStatus(status sourcewire.Status, findings int) (string, bool) {
	switch status {
	case sourcewire.Complete:
		return "", true
	case sourcewire.ParseIncomplete:
		return "S04_SOURCE_PARSE_INCOMPLETE", findings == 0
	case sourcewire.ParserUnavailable:
		return "S04_SOURCE_PARSER_UNAVAILABLE", findings == 0
	case sourcewire.UnsupportedLanguage:
		return "S04_SOURCE_LANGUAGE_UNAVAILABLE", findings == 0
	case sourcewire.OutputIncomplete:
		return "S04_SOURCE_OUTPUT_INCOMPLETE", findings == sourcewire.FindingLimit
	case sourcewire.EncodingIncomplete:
		return "S04_SOURCE_ENCODING_INCOMPLETE", findings == 0
	default:
		return "", false
	}
}

var pythonCodingCookie = regexp.MustCompile(`coding[:=][ \t]*([A-Za-z0-9_.-]+)`)

// Check reported boundaries in the original bytes using the worker's supported
// encoding declarations. The protected worker owns decoding and AST matching.
func pythonSourceBoundary(body []byte) (func(int) bool, error) {
	const bom = "\xef\xbb\xbf"
	source := bytes.TrimPrefix(body, []byte(bom))
	mark := len(body) - len(source)
	label := pythonSourceCodingCookie(source)
	codec := strings.ReplaceAll(strings.ToLower(label), "_", "-")
	singleByte := false
	switch codec {
	case "", "utf-8", "utf8", "utf-8-sig":
		if !utf8.Valid(source) || (mark != 0 && codec == "utf8") {
			return nil, errors.New("invalid Python UTF-8 source")
		}
	case "ascii", "us-ascii", "646":
		if mark != 0 || bytes.IndexFunc(source, func(r rune) bool { return r > 127 }) != -1 {
			return nil, errors.New("invalid Python ASCII source")
		}
		singleByte = true
	case "latin-1", "latin1", "iso-8859-1", "iso8859-1", "l1", "cp819":
		if mark != 0 {
			return nil, errors.New("unexpected UTF-8 BOM in Latin-1 source")
		}
		singleByte = true
	default:
		return nil, errors.New("unsupported Python source encoding")
	}
	return func(offset int) bool {
		return offset >= mark && (offset == len(body) || ((offset == 0 || body[offset-1] != '\r' || body[offset] != '\n') &&
			(singleByte || utf8.RuneStart(body[offset]))))
	}, nil
}

func pythonSourceCodingCookie(source []byte) string {
	for range 2 {
		end := bytes.IndexAny(source, "\r\n")
		line := source
		if end >= 0 {
			cr := source[end] == '\r'
			line, source = source[:end], source[end+1:]
			if cr && len(source) > 0 && source[0] == '\n' {
				source = source[1:]
			}
		} else {
			source = nil
		}
		line = bytes.TrimLeft(line, " \t\f")
		if len(line) == 0 {
			continue
		}
		if line[0] != '#' {
			break
		}
		if match := pythonCodingCookie.FindSubmatch(line); len(match) != 0 {
			return string(match[1])
		}
	}
	return ""
}

func (s *pythonSourceInspection) report(artifact domain.AcquiredArtifact, status domain.ExecutionStatus, limitation, summary, locations string) (domain.InspectionReport, error) {
	execution, err := domain.NewCheckExecution(s.check, domain.CheckInspection, true, domain.CapabilitySupported, status, limitation, s.profile)
	if err != nil {
		return domain.InspectionReport{}, err
	}
	id, err := domain.NewEvidenceID("pypi-source-content-result")
	if err != nil {
		return domain.InspectionReport{}, err
	}
	if locations != "" {
		summary += " " + locations
	}
	evidence, err := domain.NewEvidence(id, s.check, artifact.Identity(), artifact.Digest(), pythonSourceCheck, summary, s.profile)
	if err != nil {
		return domain.InspectionReport{}, err
	}
	var findings []domain.Finding
	if locations != "" && status == domain.ExecutionCompleted {
		finding, err := domain.NewFinding("S04_PYPI_SUSPICIOUS_SOURCE", []domain.EvidenceID{id})
		if err != nil {
			return domain.InspectionReport{}, err
		}
		findings = append(findings, finding)
	}
	return domain.NewInspectionReport(execution, findings, []domain.Evidence{evidence})
}
