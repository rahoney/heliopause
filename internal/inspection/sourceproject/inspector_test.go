package sourceproject

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"testing"

	"github.com/rahoney/heliopause/internal/core/domain"
	"github.com/rahoney/heliopause/internal/inspection/sourcewire"
)

func TestProjectSourceBatchesKeepAllMembersWithinWorkerBudget(t *testing.T) {
	for _, test := range []struct {
		name        string
		files, size int
		batches     []int
	}{
		{"member limit", 2049, 1, []int{2048, 1}},
		{"byte limit", 3, 16 << 20, []int{2, 1}},
	} {
		t.Run(test.name, func(t *testing.T) {
			var batches []int
			var runs []string
			var members []string
			body := make([]byte, test.size)
			digest := sha256.Sum256(body)
			digestHex := hex.EncodeToString(digest[:])
			ctx := context.Background()
			src, err := domain.NewSourceID("go-proxy")
			if err != nil {
				t.Fatal(err)
			}
			subject, err := domain.NewSHA256Digest(digestHex)
			if err != nil {
				t.Fatal(err)
			}
			identity, err := domain.NewResolvedArtifactIdentity(src, "example.com/fixture", "v1.0.0", "module")
			if err != nil {
				t.Fatal(err)
			}
			artifact, err := domain.NewAcquiredArtifact(identity, subject, "fixture", uint64(len(body)))
			if err != nil {
				t.Fatal(err)
			}
			inspector := &Inspector{
				config: Profile{Language: "go", Worker: "go-test-profile", LimitationPrefix: "S04_GO_SOURCE"},
				inspectArchive: func(_ context.Context, _ domain.AcquiredArtifact, visit func(string, []byte) error) (domain.InspectionReport, error) {
					for index := range test.files {
						if err := visit(fmt.Sprintf("file-%04d.go", index), body); err != nil {
							return domain.InspectionReport{}, err
						}
					}
					return domain.InspectionReport{}, nil
				},
				scan: func(_ context.Context, input io.Reader) ([]byte, error) {
					var request struct{ Schema, Run string }
					if readTestFrame(t, input, &request) == 0 {
						t.Fatal("scanner request has no header")
					}
					if request.Schema != sourcewire.Schema || slices.Contains(runs, request.Run) {
						t.Fatalf("unexpected or reused batch header: %+v", request)
					}
					runs = append(runs, request.Run)
					report := sourcewire.Report{Schema: request.Schema, Run: request.Run, Profile: "go-test-profile"}
					for {
						var member struct {
							Subject, Member, Language string
							Size                      int
						}
						if readTestFrame(t, input, &member) == 0 {
							break
						}
						hash := sha256.New()
						if _, err := io.CopyN(hash, input, int64(member.Size)); err != nil {
							t.Fatal(err)
						}
						if member.Subject != subject.String() || member.Language != "go" || hex.EncodeToString(hash.Sum(nil)) != digestHex {
							t.Fatalf("incorrect scanner member or bytes: %+v", member)
						}
						members = append(members, member.Member)
						report.Members = append(report.Members, sourcewire.Result{
							Key:      sourcewire.MemberKey(report.Run, member.Subject, member.Member, member.Language, digestHex),
							Findings: []sourcewire.Finding{},
						})
					}
					batches = append(batches, len(report.Members))
					return json.Marshal(report)
				},
			}
			batch := batchScan{ctx: ctx, inspector: inspector}
			entry, err := inspector.inspectArtifact(ctx, artifact, &batch)
			if err != nil {
				t.Fatal(err)
			}
			batch.flush()
			if !slices.Equal(batches, test.batches) {
				t.Fatalf("scanner batch sizes = %v, want %v", batches, test.batches)
			}
			if entry.limit != "" || entry.count != test.files || len(members) != test.files {
				t.Fatalf("completed members = %d, selected = %d, limitation = %q", entry.count, len(members), entry.limit)
			}
			for index, name := range members {
				if want := fmt.Sprintf("file-%04d.go", index); name != want {
					t.Fatalf("member %d = %s, want %s", index, name, want)
				}
			}
		})
	}
}

func readTestFrame(t *testing.T, r io.Reader, value any) uint32 {
	t.Helper()
	var size uint32
	if err := binary.Read(r, binary.BigEndian, &size); err != nil {
		t.Fatal(err)
	}
	if size != 0 {
		if err := json.NewDecoder(io.LimitReader(r, int64(size))).Decode(value); err != nil {
			t.Fatal(err)
		}
	}
	return size
}
