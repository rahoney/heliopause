// Package sourceproject adds bounded UTF-8 source inspection to verified dependency archives.
package sourceproject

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

	"github.com/rahoney/heliopause/internal/core/domain"
	"github.com/rahoney/heliopause/internal/inspection/sourcewire"
)

const (
	maxMembers = 10_000
	maxBytes   = 200 << 20
	maxFile    = 20 << 20
)

// Profile identifies a single UTF-8 language in the protected worker and its
// corresponding inspection check. Coverage describes the archive selection.
type Profile struct {
	Source                                               domain.SourceID
	Language, Worker, Rule                               string
	Check, Evidence, Finding, LimitationPrefix, Coverage string
}

// Inspector uses the ecosystem's verified archive reader and check declaration.
// The composition root authenticates the installed scanner supply and transport.
type Inspector struct {
	inspectArchive        func(context.Context, domain.AcquiredArtifact, func(string, []byte) error) (domain.InspectionReport, error)
	expectedArchiveChecks func(context.Context, domain.AcquiredArtifact, domain.CheckKind) ([]domain.CheckRequirement, error)
	scan                  func(context.Context, io.Reader) ([]byte, error)
	config                Profile
	check                 domain.CheckID
	profile               domain.ContentDigest
	evidence              domain.EvidenceID
}

func NewInspector(config Profile, supply domain.ContentDigest,
	scan func(context.Context, io.Reader) ([]byte, error),
	inspectArchive func(context.Context, domain.AcquiredArtifact, func(string, []byte) error) (domain.InspectionReport, error),
	expectedArchiveChecks func(context.Context, domain.AcquiredArtifact, domain.CheckKind) ([]domain.CheckRequirement, error),
) (*Inspector, error) {
	if scan == nil || supply.String() == "" || inspectArchive == nil || expectedArchiveChecks == nil {
		return nil, errors.New("project source inspection requires an authenticated scanner and archive reader")
	}
	check, err := domain.NewCheckID(config.Check)
	if err != nil {
		return nil, err
	}
	profile, err := domain.CheckProfileDigest(config.Check+"-v3", config.Worker+"/"+supply.String())
	if err != nil {
		return nil, err
	}
	evidence, err := domain.NewEvidenceID(config.Evidence)
	if err != nil {
		return nil, err
	}
	return &Inspector{
		inspectArchive: inspectArchive, expectedArchiveChecks: expectedArchiveChecks,
		scan: scan, config: config, check: check, profile: profile, evidence: evidence,
	}, nil
}

func (i *Inspector) ExpectedChecks(ctx context.Context, a domain.AcquiredArtifact, kind domain.CheckKind) ([]domain.CheckRequirement, error) {
	base, err := i.expectedArchiveChecks(ctx, a, kind)
	if err != nil {
		return nil, err
	}
	required, err := domain.NewCheckRequirement(i.check, kind, true, i.profile)
	if err != nil {
		return nil, err
	}
	return append(base, required), nil
}

func (i *Inspector) Inspect(ctx context.Context, a domain.AcquiredArtifact) (domain.InspectionReport, error) {
	batch := batchScan{ctx: ctx, inspector: i}
	entry, err := i.inspectArtifact(ctx, a, &batch)
	if err != nil {
		return domain.InspectionReport{}, err
	}
	batch.flush()
	return i.sourceReport(entry)
}

func (i *Inspector) InspectProject(ctx context.Context, snapshot domain.ProjectDependencySnapshot, acquired map[domain.DependencyNodeID]domain.AcquiredArtifact) (map[domain.DependencyNodeID]domain.InspectionReport, error) {
	if ctx == nil || !snapshot.Valid() || snapshot.Source() != i.config.Source || len(acquired) != len(snapshot.Dependencies()) {
		return nil, errors.New("project source inspection needs the exact acquired project")
	}
	dependencies := snapshot.Dependencies()
	entries := make(map[domain.DependencyNodeID]*artifactScan, len(acquired))
	batch := batchScan{ctx: ctx, inspector: i}
	for _, resolved := range dependencies {
		node, err := domain.ProjectDependencyNodeID(resolved.Identity())
		if err != nil {
			return nil, err
		}
		a, ok := acquired[node]
		integrity, declared := a.DeclaredIntegrity()
		if !ok || a.Identity() != resolved.Identity() || !declared || integrity != resolved.DeclaredIntegrity() {
			return nil, errors.New("project source inspection subject differs from the acquired project")
		}
		entries[node], err = i.inspectArtifact(ctx, a, &batch)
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

type artifactScan struct {
	artifact     domain.AcquiredArtifact
	archive      domain.InspectionReport
	count, hits  int
	limit, first string
}

func (m *artifactScan) markIncomplete(reason string) {
	if m.limit == "" {
		m.limit = reason
	}
}

type memberScan struct {
	owner *artifactScan
	path  string
	body  []byte
}

type batchScan struct {
	ctx       context.Context
	inspector *Inspector
	members   []memberScan
	size      int
}

func (i *Inspector) inspectArtifact(ctx context.Context, a domain.AcquiredArtifact, batch *batchScan) (*artifactScan, error) {
	entry := &artifactScan{artifact: a}
	base, err := i.inspectArchive(ctx, a, func(path string, body []byte) error {
		if len(body) > maxFile || len(path) > sourcewire.MemberPathLimit ||
			!utf8.ValidString(path) || strings.ContainsRune(path, ':') || strings.ContainsFunc(path, unicode.IsControl) {
			entry.markIncomplete(i.config.LimitationPrefix + "_INPUT_LIMIT")
			return nil
		}
		if len(batch.members) == maxMembers || batch.size+len(body) > maxBytes {
			batch.flush()
		}
		batch.members = append(batch.members, memberScan{entry, path, body})
		batch.size += len(body)
		return ctx.Err()
	})
	if err != nil {
		return nil, err
	}
	entry.archive = base
	if len(base.Findings()) != 0 {
		entry.markIncomplete(i.config.LimitationPrefix + "_ARCHIVE_REJECTED")
	}
	return entry, nil
}

func (b *batchScan) flush() {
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
			member.owner.markIncomplete(limitation)
		}
	}
}

func (b *batchScan) scanMembers() string {
	run, err := domain.NewRunID()
	if err != nil {
		return b.inspector.config.LimitationPrefix + "_EXECUTION_INCOMPLETE"
	}
	var header bytes.Buffer
	if err := sourcewire.WriteFrame(&header, struct {
		Schema string `json:"schema"`
		Run    string `json:"run"`
	}{sourcewire.Schema, run.String()}); err != nil {
		return b.inspector.config.LimitationPrefix + "_INPUT_LIMIT"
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
		}{member.owner.artifact.Digest().String(), member.path, b.inspector.config.Language, len(member.body)}); err != nil {
			return b.inspector.config.LimitationPrefix + "_INPUT_LIMIT"
		}
		parts = append(parts, &frame, bytes.NewReader(member.body))
	}
	end := bytes.NewReader([]byte{0, 0, 0, 0})
	body, err := b.inspector.scan(b.ctx, io.MultiReader(append(parts, end)...))
	if err != nil || end.Len() != 0 || b.ctx.Err() != nil {
		return b.inspector.config.LimitationPrefix + "_EXECUTION_INCOMPLETE"
	}
	report, err := sourcewire.DecodeReport(body, b.inspector.config.Worker, run.String(), len(b.members))
	if err != nil {
		return b.inspector.config.LimitationPrefix + "_REPORT_INVALID"
	}
	for index, member := range b.members {
		row := report.Members[index]
		digest := fmt.Sprintf("%x", sha256.Sum256(member.body))
		if row.Key != sourcewire.MemberKey(run.String(), member.owner.artifact.Digest().String(), member.path, b.inspector.config.Language, digest) ||
			!validRow(row, member.body, b.inspector.config.Rule) {
			return b.inspector.config.LimitationPrefix + "_REPORT_INVALID"
		}
	}
	for index, member := range b.members {
		row := report.Members[index]
		m := member.owner
		if row.Status != sourcewire.Complete {
			m.markIncomplete(b.inspector.config.LimitationPrefix + "_MEMBER_INCOMPLETE")
		} else {
			m.count++
		}
		m.hits += len(row.Findings)
		if m.first == "" && len(row.Findings) != 0 {
			location := row.Findings[0].Bytes
			m.first = fmt.Sprintf(" Rule %s at member path SHA-256 %x, bytes %d to %d.", b.inspector.config.Rule, sha256.Sum256([]byte(member.path)), location.Start, location.End)
		}
	}
	return ""
}

func validRow(row sourcewire.Result, body []byte, rule string) bool {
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
		if finding.Rule != rule || start <= previous || end <= start || end > len(body) ||
			!utf8.RuneStart(body[start]) || (end < len(body) && !utf8.RuneStart(body[end])) {
			return false
		}
		previous = start
	}
	return true
}

func (i *Inspector) sourceReport(m *artifactScan) (domain.InspectionReport, error) {
	status := domain.ExecutionCompleted
	if m.limit != "" {
		status = domain.ExecutionIncomplete
	}
	execution, err := domain.NewCheckExecution(i.check, domain.CheckInspection, true, domain.CapabilitySupported, status, m.limit, i.profile)
	if err != nil {
		return domain.InspectionReport{}, err
	}
	summary := fmt.Sprintf("%s. Completed members: %d. Rule locations measured: %d.%s", i.config.Coverage, m.count, m.hits, m.first)
	a := m.artifact
	evidence, err := domain.NewEvidence(i.evidence, i.check, a.Identity(), a.Digest(), i.config.Check, summary, i.profile)
	if err != nil {
		return domain.InspectionReport{}, err
	}
	var findings []domain.Finding
	if m.hits != 0 && status == domain.ExecutionCompleted {
		finding, err := domain.NewFinding(i.config.Finding, []domain.EvidenceID{i.evidence})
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
