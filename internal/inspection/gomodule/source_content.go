package gomodule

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

	artifactgo "github.com/rahoney/heliopause/internal/artifact/gomodule"
	"github.com/rahoney/heliopause/internal/core/domain"
	"github.com/rahoney/heliopause/internal/inspection/sourcewire"
)

const (
	goSourceProfile = "go-source-rules-v1/ast-grep-0.51.3/go-grammar-0.25.0"
	goSourceCheck   = "go-source-content"
	goSourceRule    = "GO_ENV_TO_SHELL_COMMAND"
	goSourceFinding = "S04_GO_SUSPICIOUS_SOURCE"
	goSourceMembers = 10_000
	goSourceBytes   = 200 << 20
	goSourceFile    = 20 << 20
)

// SourceInspector adds bounded content inspection to the existing ZIP inspection.
// The caller authenticates the installed scanner supply and its transport.
type SourceInspector struct {
	*StaticInspector
	scan    func(context.Context, io.Reader) ([]byte, error)
	check   domain.CheckID
	profile domain.ContentDigest
}

func (i *StaticInspector) WithSourceContent(scan func(context.Context, io.Reader) ([]byte, error), supply domain.ContentDigest) (*SourceInspector, error) {
	if i == nil || scan == nil || supply.String() == "" {
		return nil, errors.New("go source inspection requires an authenticated scanner supply")
	}
	check, err := domain.NewCheckID(goSourceCheck)
	if err != nil {
		return nil, err
	}
	profile, err := domain.CheckProfileDigest("go-source-content-v3", goSourceProfile+"/"+supply.String())
	if err != nil {
		return nil, err
	}
	return &SourceInspector{i, scan, check, profile}, nil
}

func (i *SourceInspector) ExpectedChecks(ctx context.Context, a domain.AcquiredArtifact, kind domain.CheckKind) ([]domain.CheckRequirement, error) {
	base, err := i.StaticInspector.ExpectedChecks(ctx, a, kind)
	if err != nil {
		return nil, err
	}
	required, err := domain.NewCheckRequirement(i.check, kind, true, i.profile)
	if err != nil {
		return nil, err
	}
	return append(base, required), nil
}

func (i *SourceInspector) Inspect(ctx context.Context, a domain.AcquiredArtifact) (domain.InspectionReport, error) {
	batch := goSourceBatch{ctx: ctx, scan: i.scan}
	entry, err := i.inspectModule(ctx, a, &batch)
	if err != nil {
		return domain.InspectionReport{}, err
	}
	batch.flush()
	return i.sourceReport(entry)
}

func (i *SourceInspector) InspectProject(ctx context.Context, snapshot domain.ProjectDependencySnapshot, acquired map[domain.DependencyNodeID]domain.AcquiredArtifact) (map[domain.DependencyNodeID]domain.InspectionReport, error) {
	if ctx == nil || !snapshot.Valid() || snapshot.Source() != artifactgo.Source() || len(acquired) != len(snapshot.Dependencies()) {
		return nil, errors.New("go source inspection needs the exact acquired project")
	}
	dependencies := snapshot.Dependencies()
	entries := make(map[domain.DependencyNodeID]*goSourceModule, len(acquired))
	batch := goSourceBatch{ctx: ctx, scan: i.scan}
	for _, resolved := range dependencies {
		node, err := domain.ProjectDependencyNodeID(resolved.Identity())
		if err != nil {
			return nil, err
		}
		a, ok := acquired[node]
		integrity, declared := a.DeclaredIntegrity()
		if !ok || a.Identity() != resolved.Identity() || !declared || integrity != resolved.DeclaredIntegrity() {
			return nil, errors.New("go source inspection subject differs from the acquired project")
		}
		entries[node], err = i.inspectModule(ctx, a, &batch)
		if err != nil {
			return nil, err
		}
	}
	batch.flush()
	reports := make(map[domain.DependencyNodeID]domain.InspectionReport, len(entries))
	for node, entry := range entries {
		report, err := i.sourceReport(entry)
		if err != nil {
			return nil, err
		}
		reports[node] = report
	}
	return reports, nil
}

type goSourceModule struct {
	artifact     domain.AcquiredArtifact
	archive      domain.InspectionReport
	count, hits  int
	limit, first string
}

func (m *goSourceModule) markIncomplete(reason string) {
	if m.limit == "" {
		m.limit = reason
	}
}

type goSourceMember struct {
	module *goSourceModule
	path   string
	body   []byte
}

type goSourceBatch struct {
	ctx     context.Context
	scan    func(context.Context, io.Reader) ([]byte, error)
	members []goSourceMember
	size    int
}

func (i *SourceInspector) inspectModule(ctx context.Context, a domain.AcquiredArtifact, batch *goSourceBatch) (*goSourceModule, error) {
	entry := &goSourceModule{artifact: a}
	base, err := i.StaticInspector.inspect(ctx, a, func(path string, body []byte) error {
		if len(body) > goSourceFile || len(path) > sourcewire.MemberPathLimit ||
			!utf8.ValidString(path) || strings.ContainsRune(path, ':') || strings.ContainsFunc(path, unicode.IsControl) {
			entry.markIncomplete("S04_GO_SOURCE_INPUT_LIMIT")
			return nil
		}
		if len(batch.members) == goSourceMembers || batch.size+len(body) > goSourceBytes {
			batch.flush()
		}
		batch.members = append(batch.members, goSourceMember{entry, path, body})
		batch.size += len(body)
		return ctx.Err()
	})
	if err != nil {
		return nil, err
	}
	entry.archive = base
	if len(base.Findings()) != 0 {
		entry.markIncomplete("S04_GO_SOURCE_ARCHIVE_REJECTED")
	}
	return entry, nil
}

func (b *goSourceBatch) flush() {
	if len(b.members) == 0 {
		return
	}
	defer func() {
		clear(b.members)
		b.members = b.members[:0]
		b.size = 0
	}()
	if limitation := b.scanMembers(); limitation != "" {
		for _, member := range b.members {
			member.module.markIncomplete(limitation)
		}
	}
}

func (b *goSourceBatch) scanMembers() string {
	run, err := domain.NewRunID()
	if err != nil {
		return "S04_GO_SOURCE_EXECUTION_INCOMPLETE"
	}
	var header bytes.Buffer
	if err := sourcewire.WriteFrame(&header, struct {
		Schema string `json:"schema"`
		Run    string `json:"run"`
	}{sourcewire.Schema, run.String()}); err != nil {
		return "S04_GO_SOURCE_INPUT_LIMIT"
	}
	parts := make([]io.Reader, 0, 2*len(b.members)+2)
	parts = append(parts, &header)
	for _, member := range b.members {
		var frame bytes.Buffer
		if err := sourcewire.WriteFrame(&frame, struct {
			Subject  string `json:"subject"`
			Member   string `json:"member"`
			Language string `json:"language"`
			Size     int    `json:"size"`
		}{member.module.artifact.Digest().String(), member.path, "go", len(member.body)}); err != nil {
			return "S04_GO_SOURCE_INPUT_LIMIT"
		}
		parts = append(parts, &frame, bytes.NewReader(member.body))
	}
	end := bytes.NewReader([]byte{0, 0, 0, 0})
	body, err := b.scan(b.ctx, io.MultiReader(append(parts, end)...))
	if err != nil || end.Len() != 0 || b.ctx.Err() != nil {
		return "S04_GO_SOURCE_EXECUTION_INCOMPLETE"
	}
	report, err := sourcewire.DecodeReport(body, goSourceProfile, run.String(), len(b.members))
	if err != nil {
		return "S04_GO_SOURCE_REPORT_INVALID"
	}
	for index, member := range b.members {
		row := report.Members[index]
		digest := fmt.Sprintf("%x", sha256.Sum256(member.body))
		if row.Key != sourcewire.MemberKey(run.String(), member.module.artifact.Digest().String(), member.path, "go", digest) ||
			!validGoSourceRow(row, member.body) {
			return "S04_GO_SOURCE_REPORT_INVALID"
		}
	}
	for index, member := range b.members {
		row := report.Members[index]
		m := member.module
		if row.Status != sourcewire.Complete {
			m.markIncomplete("S04_GO_SOURCE_MEMBER_INCOMPLETE")
		} else {
			m.count++
		}
		m.hits += len(row.Findings)
		if m.first == "" && len(row.Findings) != 0 {
			location := row.Findings[0].Bytes
			m.first = fmt.Sprintf(" Rule %s at member path SHA-256 %x, bytes %d to %d.", goSourceRule, sha256.Sum256([]byte(member.path)), location.Start, location.End)
		}
	}
	return ""
}

func validGoSourceRow(row sourcewire.Result, body []byte) bool {
	if row.Findings == nil || len(row.Findings) > sourcewire.FindingLimit {
		return false
	}
	switch row.Status {
	case sourcewire.Complete:
	case sourcewire.OutputIncomplete:
		if len(row.Findings) != sourcewire.FindingLimit {
			return false
		}
	case sourcewire.ParseIncomplete, sourcewire.ParserUnavailable, sourcewire.UnsupportedLanguage, sourcewire.EncodingIncomplete:
		return len(row.Findings) == 0
	default:
		return false
	}
	previous := -1
	for _, finding := range row.Findings {
		start, end := finding.Bytes.Start, finding.Bytes.End
		if finding.Rule != goSourceRule || start <= previous || end <= start || end > len(body) ||
			!utf8.RuneStart(body[start]) || (end < len(body) && !utf8.RuneStart(body[end])) {
			return false
		}
		previous = start
	}
	return true
}

func (i *SourceInspector) sourceReport(m *goSourceModule) (domain.InspectionReport, error) {
	status := domain.ExecutionCompleted
	if m.limit != "" {
		status = domain.ExecutionIncomplete
	}
	execution, err := domain.NewCheckExecution(i.check, domain.CheckInspection, true, domain.CapabilitySupported, status, m.limit, i.profile)
	if err != nil {
		return domain.InspectionReport{}, err
	}
	id, err := domain.NewEvidenceID("go-source-content-result")
	if err != nil {
		return domain.InspectionReport{}, err
	}
	summary := fmt.Sprintf("Go source profile covers .go members outside testdata directories. Completed members: %d. Rule locations measured: %d.%s", m.count, m.hits, m.first)
	a := m.artifact
	evidence, err := domain.NewEvidence(id, i.check, a.Identity(), a.Digest(), goSourceCheck, summary, i.profile)
	if err != nil {
		return domain.InspectionReport{}, err
	}
	var findings []domain.Finding
	if m.hits != 0 && status == domain.ExecutionCompleted {
		finding, err := domain.NewFinding(goSourceFinding, []domain.EvidenceID{id})
		if err != nil {
			return domain.InspectionReport{}, err
		}
		findings = append(findings, finding)
	}
	report, err := domain.NewInspectionReport(execution, findings, []domain.Evidence{evidence})
	if err != nil {
		return domain.InspectionReport{}, err
	}
	return domain.NewCompositeInspectionReport([]domain.InspectionReport{m.archive, report})
}
