package pypi

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
	"unicode/utf8"

	artifactpypi "github.com/rahoney/heliopause/internal/artifact/pypi"
	"github.com/rahoney/heliopause/internal/core/domain"
	"github.com/rahoney/heliopause/internal/inspection/sourcewire"
)

const (
	pythonSourceProfile = "python-source-rules-v1/ast-grep-0.51.3/python-grammar-1"
	pythonSourceRule    = "PYTHON_DECODE_TO_EVALUATION"
	pythonSourceCheck   = "pypi-source-content"
)

type pythonSourceInspection struct {
	scan    func(context.Context, io.Reader) ([]byte, error)
	check   domain.CheckID
	profile domain.ContentDigest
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

func (i *StaticInspector) inspectSourceContent(ctx context.Context, artifact domain.AcquiredArtifact, inventory artifactpypi.PythonSourceInventory) (domain.InspectionReport, error) {
	files, err := i.ReadPythonSourceInput(ctx, artifact, inventory, artifactpypi.PythonSourceMaxInputBytes)
	if err != nil {
		return i.source.report(artifact, domain.ExecutionIncomplete, "S04_SOURCE_INPUT_UNAVAILABLE", "Exact Python source members could not be verified and read.", "")
	}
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
	if err != nil || ctx.Err() != nil || end.Len() != 0 {
		return i.source.report(artifact, domain.ExecutionIncomplete, "S04_SOURCE_EXECUTION_INCOMPLETE", "Protected Python source inspection did not finish with verified observation.", "")
	}
	count, first, limitation := verifyPythonSourceReport(output, run, subject, files)
	if limitation != "" {
		summary := fmt.Sprintf("Protected Python source inspection is incomplete. Verified rule locations: %d.", count)
		return i.source.report(artifact, domain.ExecutionIncomplete, limitation, summary, first)
	}
	summary := fmt.Sprintf("Python source profile checked %d .py members. Rule locations measured: %d.", len(files), count)
	return i.source.report(artifact, domain.ExecutionCompleted, "", summary, first)
}

func verifyPythonSourceReport(output []byte, run, subject string, files []artifactpypi.PythonSourceFile) (int, string, string) {
	const invalid = "S04_SOURCE_REPORT_INVALID"
	report, err := sourcewire.DecodeReport(output, pythonSourceProfile, run, len(files))
	if err != nil {
		return 0, "", invalid
	}
	count, first, limitation := 0, "", ""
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
		lastStart := -1
		for _, finding := range row.Findings {
			start, end := finding.Bytes.Start, finding.Bytes.End
			if finding.Rule != pythonSourceRule || start <= lastStart || end <= start ||
				end > len(file.Body) || !boundary(start) || !boundary(end) {
				return 0, "", invalid
			}
			lastStart = start
			count++
			if first == "" {
				first = fmt.Sprintf("Rule %s at member path SHA-256 %x, bytes %d to %d.", finding.Rule, sha256.Sum256([]byte(file.Path)), start, end)
			}
		}
	}
	return count, first, limitation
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

func (s *pythonSourceInspection) report(artifact domain.AcquiredArtifact, status domain.ExecutionStatus, limitation, summary, first string) (domain.InspectionReport, error) {
	execution, err := domain.NewCheckExecution(s.check, domain.CheckInspection, true, domain.CapabilitySupported, status, limitation, s.profile)
	if err != nil {
		return domain.InspectionReport{}, err
	}
	id, err := domain.NewEvidenceID("pypi-source-content-result")
	if err != nil {
		return domain.InspectionReport{}, err
	}
	if first != "" {
		summary += " " + first
	}
	evidence, err := domain.NewEvidence(id, s.check, artifact.Identity(), artifact.Digest(), pythonSourceCheck, summary, s.profile)
	if err != nil {
		return domain.InspectionReport{}, err
	}
	var findings []domain.Finding
	if first != "" && status == domain.ExecutionCompleted {
		finding, err := domain.NewFinding("S04_PYPI_SUSPICIOUS_SOURCE", []domain.EvidenceID{id})
		if err != nil {
			return domain.InspectionReport{}, err
		}
		findings = append(findings, finding)
	}
	return domain.NewInspectionReport(execution, findings, []domain.Evidence{evidence})
}
