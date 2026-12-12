package npm

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path"
	"slices"
	"strings"
	"unicode/utf8"

	artifactnpm "github.com/rahoney/heliopause/internal/artifact/npm"
	"github.com/rahoney/heliopause/internal/core/domain"
	"github.com/rahoney/heliopause/internal/inspection/sourcewire"
	"github.com/rahoney/heliopause/internal/runtimeidentity"
)

const (
	sourceContentSchema  = sourcewire.Schema
	legacySourceProfile  = "npm-source-rules-v1/ast-grep-0.51.3/ts-grammar-1"
	sourceContentProfile = "npm-source-rules-v2/ast-grep-0.51.3/ts-grammar-1"
	sourceContentRule    = "JS_DECODE_TO_EVALUATION"
	sourceContentFinding = "S04_NPM_SUSPICIOUS_SOURCE"
	sourceFindingLimit   = sourcewire.FindingLimit
)

var sourceRules = [...]string{sourceContentRule, "JS_ENVIRONMENT_POST", "JS_REMOTE_TEXT_EXECUTION", "JS_SERVICE_ENABLE"}

// SourceContentScan is the protected scanner transport. A successful return
// requires authenticated supply, normal external observation and resource cleanup.
type SourceContentScan func(context.Context, io.Reader) ([]byte, error)

type sourceContentInspection struct {
	scan        SourceContentScan
	check       domain.CheckID
	profile     domain.ContentDigest
	ruleProfile string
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
	ruleProfile := sourceContentProfile
	if supply.String() == runtimeidentity.SourceScannerArchiveSHA256 {
		ruleProfile = legacySourceProfile
	}
	profile, err := domain.CheckProfileDigest("npm-source-content-v3", ruleProfile+"/"+supply.String())
	if err != nil {
		return nil, err
	}
	return &Inspector{intakeRoot: i.intakeRoot, source: &sourceContentInspection{scan: scan, check: check, profile: profile, ruleProfile: ruleProfile}}, nil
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
	count, first, limitation := i.source.verifySourceScanReport(output, request, expected)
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
	if err := sourcewire.WriteFrame(w, request); err != nil {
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
		if err := sourcewire.WriteFrame(w, member); err != nil {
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

func (m sourceScanMember) runeBoundary(offset int) bool {
	return offset == m.Size || len(m.continuation) == 0 || m.continuation[offset/8]&(1<<(offset%8)) == 0
}

func (m sourceScanMember) reportKey(run string, digest domain.ContentDigest) string {
	return sourcewire.MemberKey(run, m.Subject, m.Member, m.Language, digest.String())
}

func (s *sourceContentInspection) verifySourceScanReport(body []byte, expected sourceScanRequest, expectedEntries map[string]artifactnpm.ArchiveEntry) (int, string, string) {
	const invalid = "S04_SOURCE_REPORT_INVALID"
	report, err := sourcewire.DecodeReport(body, s.ruleProfile, expected.Run, len(expected.Members))
	if err != nil {
		return 0, "", invalid
	}
	count, limitation := 0, ""
	var first [len(sourceRules)]string
	var totals [len(sourceRules)]int
	for index, row := range report.Members {
		member := expected.Members[index]
		if row.Key != member.reportKey(expected.Run, expectedEntries[member.Member].Digest) ||
			row.Findings == nil || len(row.Findings) > sourceFindingLimit {
			return 0, "", invalid
		}
		rowLimitation := ""
		switch row.Status {
		case sourcewire.Complete:
		case sourcewire.ParseIncomplete, sourcewire.ParserUnavailable, sourcewire.UnsupportedLanguage:
			if len(row.Findings) != 0 {
				return 0, "", invalid
			}
			switch row.Status {
			case sourcewire.ParseIncomplete:
				rowLimitation = "S04_SOURCE_PARSE_INCOMPLETE"
			case sourcewire.ParserUnavailable:
				rowLimitation = "S04_SOURCE_PARSER_UNAVAILABLE"
			case sourcewire.UnsupportedLanguage:
				rowLimitation = "S04_SOURCE_LANGUAGE_UNAVAILABLE"
			}
		case sourcewire.OutputIncomplete:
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
			rule := slices.Index(sourceRules[:], finding.Rule)
			if rule < 0 || (s.ruleProfile == legacySourceProfile && rule != 0) || start <= lastStart || end <= start || end > member.Size ||
				!member.runeBoundary(start) || !member.runeBoundary(end) {
				return 0, "", invalid
			}
			lastStart = start
			count++
			totals[rule]++
			if first[rule] == "" {
				first[rule] = sourcewire.RuleLocation(finding.Rule, member.Member, start, end)
			}
		}
	}
	var details []string
	for rule, location := range first {
		if location != "" {
			details = append(details, fmt.Sprintf("%s Matches: %d.", location, totals[rule]))
		}
	}
	return count, strings.Join(details, " "), limitation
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
