package content

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"hash"
	"io"

	"github.com/rahoney/heliopause/internal/core/domain"
)

const ReleaseELFCoverage = "github-release-binary"
const ReleaseELFSignals = "github-release-binary-signals"

const releaseELFProfile = "github-release-elf-inventory-v1"

func ReleaseELFChecks() ([]domain.CheckRequirement, error) {
	profile, err := domain.CheckProfileDigest(releaseELFProfile, "elf64le-amd64-layout+upx;programs=128;sections=4096;section-names=1048576")
	if err != nil {
		return nil, err
	}
	var result []domain.CheckRequirement
	for _, name := range []string{ReleaseELFCoverage, ReleaseELFSignals} {
		id, _ := domain.NewCheckID(name)
		check, err := domain.NewCheckRequirement(id, domain.CheckInspection, name == ReleaseELFCoverage, profile)
		if err != nil {
			return nil, err
		}
		result = append(result, check)
	}
	return result, nil
}

type releaseELFSummary struct {
	Schema    string `json:"schema"`
	Members   int    `json:"elf_members"`
	Review    int    `json:"review_members"`
	Uncovered int    `json:"uncovered_members"`
	Inventory string `json:"inventory_sha256"`
	First     string `json:"first_affected_member_sha256,omitempty"`
}

// ReleaseELFInventory accumulates results for ELF members encountered by the
// existing archive reader. Only a complete inventory can prove zero selection.
type ReleaseELFInventory struct {
	subject domain.AcquiredArtifact
	members hash.Hash
	summary releaseELFSummary
}

func NewReleaseELFInventory(subject domain.AcquiredArtifact) *ReleaseELFInventory {
	return &ReleaseELFInventory{
		subject: subject,
		members: sha256.New(),
		summary: releaseELFSummary{Schema: releaseELFProfile},
	}
}

// Inspect reads only the held asset or the validated bytes of one archive
// member. The digest stream also measures the bounded byte marker.
func (i *ReleaseELFInventory) Inspect(ctx context.Context, reader io.ReaderAt, size int64, name string, mode uint32) (string, error) {
	member := io.NewSectionReader(reader, 0, size)
	digest := sha256.New()
	marker := []byte("UPX!")
	var buffer [32<<10 + 3]byte
	var measured int64
	overlap, found := 0, false
	for {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		n, err := member.Read(buffer[overlap:])
		if n > 0 {
			measured += int64(n)
			_, _ = digest.Write(buffer[overlap : overlap+n])
			found = found || bytes.Contains(buffer[:overlap+n], marker)
			retained := min(overlap+n, len(marker)-1)
			copy(buffer[:retained], buffer[overlap+n-retained:overlap+n])
			overlap = retained
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return "", err
		}
	}
	if measured != size {
		return "", errors.New("release ELF member differs from its declared size")
	}
	facts, decodeErr := decodeELFLayout(member, uint64(size))
	facts.UPXMarker = found
	facts.Packed = found && facts.UPXSections
	memberHash := hex.EncodeToString(digest.Sum(nil))
	pathHash := sha256.Sum256([]byte(name))
	i.summary.Members++
	if facts.requiresReview() {
		i.summary.Review++
	}
	if decodeErr != nil || facts.Packed {
		i.summary.Uncovered++
	}
	if (decodeErr != nil || facts.requiresReview()) && i.summary.First == "" {
		i.summary.First = hex.EncodeToString(pathHash[:])
	}
	err := json.NewEncoder(i.members).Encode(struct {
		Path, Content string
		Bytes         int64
		Mode          uint32
		Facts         binaryFacts
		Complete      bool
	}{hex.EncodeToString(pathHash[:]), memberHash, size, mode, facts, decodeErr == nil && !facts.Packed})
	return memberHash, errors.Join(err, ctx.Err())
}

func (i *ReleaseELFInventory) Report(traversalComplete bool) (domain.InspectionReport, error) {
	checks, err := ReleaseELFChecks()
	if err != nil {
		return domain.InspectionReport{}, err
	}
	summary := i.summary
	summary.Inventory = hex.EncodeToString(i.members.Sum(nil))
	if !traversalComplete {
		// Static rejection invalidates provisional member results.
		summary = releaseELFSummary{Schema: releaseELFProfile}
	}
	body, err := json.Marshal(summary)
	if err != nil {
		return domain.InspectionReport{}, err
	}
	var reports []domain.InspectionReport
	for _, check := range checks {
		status, limitation := domain.ExecutionCompleted, ""
		switch {
		case !traversalComplete:
			status, limitation = domain.ExecutionNotExecuted, "M6_BINARY_INVENTORY_UNAVAILABLE"
		case check.Required() && summary.Uncovered != 0:
			status, limitation = domain.ExecutionIncomplete, "M6_BINARY_MEMBER_INCOMPLETE"
		}
		execution, err := domain.NewCheckExecution(check.ID(), domain.CheckInspection, check.Required(), domain.CapabilitySupported, status, limitation, check.ProfileDigest())
		if err != nil {
			return domain.InspectionReport{}, err
		}
		id, _ := domain.NewEvidenceID(check.ID().String() + "-result")
		evidence, err := domain.NewEvidence(id, check.ID(), i.subject.Identity(), i.subject.Digest(), releaseELFProfile, string(body), check.ProfileDigest())
		if err != nil {
			return domain.InspectionReport{}, err
		}
		var findings []domain.Finding
		if !check.Required() && summary.Review != 0 {
			finding, _ := domain.NewFinding("M13_BINARY_REVIEW", []domain.EvidenceID{id})
			findings = append(findings, finding)
		}
		report, err := domain.NewInspectionReport(execution, findings, []domain.Evidence{evidence})
		if err != nil {
			return domain.InspectionReport{}, err
		}
		reports = append(reports, report)
	}
	return domain.NewCompositeInspectionReport(reports)
}

// ValidateReleaseELFApproval binds both clear inventory proofs to one profile.
// Promotion already checks each proof against the exact Run and asset digest.
func ValidateReleaseELFApproval(coverage, signals domain.Evidence, standaloneELF bool) error {
	checks, err := ReleaseELFChecks()
	if err != nil {
		return err
	}
	for index, item := range []domain.Evidence{coverage, signals} {
		check := checks[index]
		if item.CheckID() != check.ID() || item.ID().String() != check.ID().String()+"-result" || item.Kind() != releaseELFProfile || item.ProfileDigest() != check.ProfileDigest() {
			return errors.New("GitHub Release approval has missing or unbound ELF Evidence")
		}
	}
	var inventory releaseELFSummary
	if coverage.Summary() != signals.Summary() || json.Unmarshal([]byte(coverage.Summary()), &inventory) != nil || inventory.Schema != releaseELFProfile || inventory.Members < 0 || inventory.Uncovered != 0 || inventory.Review != 0 || inventory.First != "" || standaloneELF && inventory.Members != 1 {
		return errors.New("GitHub Release approval requires a complete clear ELF inventory")
	}
	_, err = domain.NewSHA256Digest(inventory.Inventory)
	return err
}
