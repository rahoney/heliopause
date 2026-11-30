package npm

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"strings"
	"unicode/utf8"

	artifactnpm "github.com/rahoney/heliopause/internal/artifact/npm"
	"github.com/rahoney/heliopause/internal/core/domain"
)

const (
	sourceContentSchema  = "helox.source-scan/v3"
	sourceContentProfile = "npm-source-rules-v1/ast-grep-0.51.3/ts-grammar-1"
	sourceContentRule    = "JS_DECODE_TO_EVALUATION"
	sourceContentFinding = "S04_NPM_SUSPICIOUS_SOURCE"
	sourceMessageLimit   = 1 << 20
	sourceFindingLimit   = 32
)

// SourceContentScan is the protected scanner transport. A successful return
// requires authenticated supply, normal external observation and resource cleanup.
type SourceContentScan func(context.Context, io.Reader) ([]byte, error)

type sourceContentInspection struct {
	scan    SourceContentScan
	check   domain.CheckID
	profile domain.ContentDigest
}

// WithSourceContent returns a separately configured inspector. The caller owns
// verification of the immutable supply descriptor and the protected transport.
func (i *Inspector) WithSourceContent(scan SourceContentScan, supply domain.ContentDigest) (*Inspector, error) {
	if i == nil || i.source != nil || scan == nil || supply.String() == "" {
		return nil, errors.New("npm source inspection requires a protected scanner supply")
	}
	check, err := domain.NewCheckID("npm-source-content")
	if err != nil {
		return nil, err
	}
	profile, err := domain.CheckProfileDigest("npm-source-content-v3", sourceContentProfile+"/"+supply.String())
	if err != nil {
		return nil, err
	}
	return &Inspector{intakeRoot: i.intakeRoot, source: &sourceContentInspection{scan: scan, check: check, profile: profile}}, nil
}

type sourceScanMember struct {
	Subject      string `json:"subject"`
	Member       string `json:"member"`
	Language     string `json:"language"`
	Size         int    `json:"size"`
	continuation []byte
}

type sourceScanRequest struct {
	Schema  string             `json:"schema"`
	Run     string             `json:"run"`
	Members []sourceScanMember `json:"-"`
}

type sourceScanFinding struct {
	Rule  string `json:"rule"`
	Bytes struct {
		Start int `json:"start"`
		End   int `json:"end"`
	} `json:"bytes"`
}

type sourceScanStatus uint8

const (
	sourceScanComplete sourceScanStatus = iota
	sourceScanParseIncomplete
	sourceScanParserUnavailable
	sourceScanUnsupportedLanguage
	sourceScanOutputIncomplete
)

type sourceScanResult struct {
	Key      string              `json:"key"`
	Status   sourceScanStatus    `json:"status"`
	Findings []sourceScanFinding `json:"findings"`
}

type sourceScanReport struct {
	Schema  string             `json:"schema"`
	Profile string             `json:"profile"`
	Run     string             `json:"run"`
	Members []sourceScanResult `json:"members"`
}

func sourceMemberLanguage(member string) string {
	switch strings.ToLower(path.Ext(member)) {
	case ".js", ".jsx", ".mjs", ".cjs":
		return "javascript"
	case ".ts", ".mts", ".cts":
		return "typescript"
	case ".tsx":
		return "tsx"
	default:
		return ""
	}
}

func (i *Inspector) includeSourceContent(ctx context.Context, subject domain.AcquiredArtifact, inventory artifactnpm.ArchiveInventory, archive domain.InspectionReport) (domain.InspectionReport, error) {
	report, err := i.inspectSourceContent(ctx, subject, inventory)
	if err != nil {
		return archive, err
	}
	return domain.NewCompositeInspectionReport([]domain.InspectionReport{archive, report})
}

func (i *Inspector) inspectSourceContent(ctx context.Context, subject domain.AcquiredArtifact, inventory artifactnpm.ArchiveInventory) (domain.InspectionReport, error) {
	if !inventory.Matches(subject) {
		return i.source.report(subject, "S04_SOURCE_ARCHIVE_UNAVAILABLE", "Source inspection requires a verified archive inventory.", "")
	}
	parts := strings.Split(subject.ContentHandle(), ":") // ArchiveInventory validates the exact Intake handle.
	request := sourceScanRequest{Schema: sourceContentSchema, Run: parts[1]}
	expected := make(map[string]artifactnpm.ArchiveEntry)
	outside := 0
	for _, entry := range inventory.Entries() {
		if entry.Directory {
			continue
		}
		if sourceMemberLanguage(entry.Path) == "" {
			outside++
			continue
		}
		expected[entry.Path] = entry
	}
	if len(expected) == 0 {
		summary := fmt.Sprintf("No members in the npm JS/TS source profile. Regular members outside the profile: %d.", outside)
		return i.source.report(subject, "", summary, "")
	}
	reader, writer := io.Pipe()
	defer reader.Close()
	finished := make(chan error, 1)
	go func() {
		err := i.writeSourceInput(ctx, writer, inventory, expected, &request)
		_ = writer.CloseWithError(err)
		finished <- err
	}()
	output, scanErr := i.source.scan(ctx, reader)
	_ = reader.Close()
	inputErr := <-finished
	if errors.Is(inputErr, errSourceEncoding) {
		return i.source.report(subject, "S04_SOURCE_ENCODING_INCOMPLETE", "A declared source member is not valid UTF-8.", "")
	}
	if inputErr != nil && !errors.Is(inputErr, io.ErrClosedPipe) {
		return i.source.report(subject, "S04_SOURCE_INPUT_UNAVAILABLE", "Exact source members could not be verified and read.", "")
	}
	if scanErr != nil || inputErr != nil || ctx.Err() != nil {
		return i.source.report(subject, "S04_SOURCE_EXECUTION_INCOMPLETE", "Protected source inspection did not finish with verified observation.", "")
	}
	count, first, limitation := verifySourceScanReport(output, request, expected)
	summary := fmt.Sprintf("Npm source profile checked %d selected members. Regular members outside the profile: %d. Rule locations measured: %d.", len(expected), outside, count)
	if limitation != "" {
		summary = "Protected source report is incomplete or does not match the verified input."
		if count > 0 {
			summary = fmt.Sprintf("Protected source inspection is incomplete. Verified rule locations: %d.", count)
		}
	}
	return i.source.report(subject, limitation, summary, first)
}

var errSourceEncoding = errors.New("npm source member is not UTF-8")

// The trusted worker can consume individually verified members while the
// archive is read. Only a successful whole-archive read emits the end record.
func (i *Inspector) writeSourceInput(ctx context.Context, w io.Writer, inventory artifactnpm.ArchiveInventory, expected map[string]artifactnpm.ArchiveEntry, request *sourceScanRequest) error {
	if err := writeSourceFrame(w, request); err != nil {
		return err
	}
	capture := &archiveCapture{selected: make(map[string]archiveSelection, len(expected))}
	for path, entry := range expected {
		capture.selected[path] = archiveSelection{size: entry.Size}
	}
	subject := inventory.Artifact()
	capture.visit = func(entry artifactnpm.ArchiveEntry, body []byte) error {
		if entry != expected[entry.Path] {
			return errors.New("npm source member changed after inventory")
		}
		if !utf8.Valid(body) {
			return errSourceEncoding
		}
		member := sourceScanMember{Subject: subject.Digest().String(), Member: entry.Path, Language: sourceMemberLanguage(entry.Path), Size: len(body)}
		if err := writeSourceFrame(w, member); err != nil {
			return err
		}
		if _, err := w.Write(body); err != nil {
			return err
		}
		// Retain only UTF-8 continuation positions, for independent validation
		// of reported byte ranges without keeping the source bodies in memory.
		for offset, value := range body {
			if value&0xc0 != 0x80 {
				continue
			}
			if member.continuation == nil {
				member.continuation = make([]byte, (len(body)+7)/8)
			}
			member.continuation[offset/8] |= 1 << (offset % 8)
		}
		request.Members = append(request.Members, member)
		return nil
	}
	report, err := i.inspect(ctx, subject, capture)
	if err != nil {
		return err
	}
	if len(report.Findings()) != 0 || !inventory.Equal(capture.inventory) || len(request.Members) != len(expected) {
		return errors.New("npm source archive changed after inventory")
	}
	_, err = w.Write([]byte{0, 0, 0, 0})
	return err
}

func writeSourceFrame(w io.Writer, value any) error {
	body, err := json.Marshal(value)
	if err != nil {
		return err
	}
	if len(body) == 0 || len(body) > sourceMessageLimit {
		return errors.New("source scanner metadata frame exceeds its bound")
	}
	var size [4]byte
	binary.BigEndian.PutUint32(size[:], uint32(len(body)))
	if _, err := w.Write(size[:]); err != nil {
		return err
	}
	_, err = w.Write(body)
	return err
}

func (m sourceScanMember) runeBoundary(offset int) bool {
	return offset == m.Size || len(m.continuation) == 0 || m.continuation[offset/8]&(1<<(offset%8)) == 0
}

// A fixed-size key binds the exact archive and member without repeating a
// potentially long path in the report. None of the fields can contain NUL.
func (m sourceScanMember) reportKey(run string, digest domain.ContentDigest) string {
	hash := sha256.New()
	_, _ = fmt.Fprint(hash, "helox.source-member/v3\x00", run, "\x00", m.Subject, "\x00", m.Member, "\x00", m.Language, "\x00", digest.String())
	return fmt.Sprintf("%x", hash.Sum(nil))
}

func verifySourceScanReport(body []byte, expected sourceScanRequest, expectedEntries map[string]artifactnpm.ArchiveEntry) (int, string, string) {
	const invalid = "S04_SOURCE_REPORT_INVALID"
	var report sourceScanReport
	if len(body) == 0 || len(body) > sourceMessageLimit || !utf8.Valid(body) || json.Unmarshal(body, &report) != nil ||
		report.Schema != sourceContentSchema || report.Profile != sourceContentProfile || report.Run != expected.Run ||
		len(report.Members) != len(expected.Members) {
		return 0, "", invalid
	}
	// Compact, ordered JSON has no raw member paths. Unknown, duplicate and
	// differently cased fields cannot survive the exact encoding check.
	if canonical, err := json.Marshal(report); err != nil || !bytes.Equal(body, canonical) {
		return 0, "", invalid
	}
	count, first, limitation := 0, "", ""
	for index, row := range report.Members {
		member := expected.Members[index]
		if row.Key != member.reportKey(expected.Run, expectedEntries[member.Member].Digest) ||
			row.Findings == nil || len(row.Findings) > sourceFindingLimit {
			return 0, "", invalid
		}
		rowLimitation := ""
		switch row.Status {
		case sourceScanComplete:
		case sourceScanParseIncomplete, sourceScanParserUnavailable, sourceScanUnsupportedLanguage:
			if len(row.Findings) != 0 {
				return 0, "", invalid
			}
			switch row.Status {
			case sourceScanParseIncomplete:
				rowLimitation = "S04_SOURCE_PARSE_INCOMPLETE"
			case sourceScanParserUnavailable:
				rowLimitation = "S04_SOURCE_PARSER_UNAVAILABLE"
			case sourceScanUnsupportedLanguage:
				rowLimitation = "S04_SOURCE_LANGUAGE_UNAVAILABLE"
			}
		case sourceScanOutputIncomplete:
			if len(row.Findings) != sourceFindingLimit {
				return 0, "", invalid
			}
			rowLimitation = "S04_SOURCE_OUTPUT_INCOMPLETE"
		default:
			return 0, "", invalid
		}
		if limitation == "" {
			limitation = rowLimitation
		}
		lastStart := -1
		for _, finding := range row.Findings {
			start, end := finding.Bytes.Start, finding.Bytes.End
			if finding.Rule != sourceContentRule || start <= lastStart || end <= start || end > member.Size ||
				!member.runeBoundary(start) || !member.runeBoundary(end) {
				return 0, "", invalid
			}
			lastStart = start
			count++
			if first == "" {
				first = fmt.Sprintf("Rule %s at member path SHA-256 %x, bytes %d to %d.", finding.Rule, sha256.Sum256([]byte(member.Member)), start, end)
			}
		}
	}
	return count, first, limitation
}

func (s *sourceContentInspection) report(subject domain.AcquiredArtifact, limitation, summary, first string) (domain.InspectionReport, error) {
	status := domain.ExecutionCompleted
	if limitation != "" {
		status = domain.ExecutionIncomplete
	}
	execution, err := domain.NewCheckExecution(s.check, domain.CheckInspection, true, domain.CapabilitySupported, status, limitation, s.profile)
	if err != nil {
		return domain.InspectionReport{}, err
	}
	id, err := domain.NewEvidenceID("npm-source-content-result")
	if err != nil {
		return domain.InspectionReport{}, err
	}
	if first != "" {
		summary += " " + first
	}
	evidence, err := domain.NewEvidence(id, s.check, subject.Identity(), subject.Digest(), "npm-source-content", summary, s.profile)
	if err != nil {
		return domain.InspectionReport{}, err
	}
	var findings []domain.Finding
	if first != "" && limitation == "" {
		finding, err := domain.NewFinding(sourceContentFinding, []domain.EvidenceID{id})
		if err != nil {
			return domain.InspectionReport{}, err
		}
		findings = append(findings, finding)
	}
	return domain.NewInspectionReport(execution, findings, []domain.Evidence{evidence})
}
