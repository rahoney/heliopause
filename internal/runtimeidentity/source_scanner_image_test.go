package runtimeidentity_test

import (
	"crypto/sha256"
	"fmt"
	"strings"
	"testing"

	"github.com/rahoney/heliopause/internal/runtimeidentity"
	"github.com/rahoney/heliopause/internal/testutil/releasefixture"
)

func TestMeasureSourceScannerImageBindsArchiveAndBothDockerIDs(t *testing.T) {
	makeArchive := func(worker []byte) []byte {
		t.Helper()
		archive, err := releasefixture.ScannerArchive(worker)
		if err != nil {
			t.Fatal(err)
		}
		return archive
	}
	measure := func(archive []byte) (runtimeidentity.SourceScannerImage, error) {
		return runtimeidentity.MeasureSourceScannerImage(archive, fmt.Sprintf("%x", sha256.Sum256(archive)), int64(len(archive)))
	}
	first := makeArchive(releasefixture.ScannerWorker(1))
	second := makeArchive(releasefixture.ScannerWorker(2))
	a, err := measure(first)
	if err != nil || !a.Valid() {
		t.Fatal("failed to measure a valid scanner", err)
	}
	b, err := measure(second)
	if err != nil || !b.Valid() || a.ArchiveSHA256 == b.ArchiveSHA256 || a.ConfigSHA256 == b.ConfigSHA256 ||
		a.ManifestSHA256 == b.ManifestSHA256 || a.LayerSHA256 == b.LayerSHA256 {
		t.Fatal("distinct scanner workers reused an identity", err)
	}
	if _, err := runtimeidentity.MeasureSourceScannerImage(second, a.ArchiveSHA256, int64(len(first))); err == nil {
		t.Fatal("a different archive matched the first release binding")
	}
	if _, err := runtimeidentity.MeasureSourceScannerImage(first, a.ArchiveSHA256, int64(len(first))-1); err == nil {
		t.Fatal("misdeclared size passed")
	}
	badWorker := releasefixture.ScannerWorker(3)
	badWorker[18] = 183 // a different platform
	for name, archive := range map[string][]byte{
		"worker":    makeArchive([]byte("not an ELF")),
		"platform":  makeArchive(badWorker),
		"truncated": first[:len(first)-1],
		"trailing":  append(append([]byte(nil), first...), []byte(strings.Repeat("x", 512))...),
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := measure(archive); err == nil {
				t.Fatal("invalid archive measured as a scanner")
			}
		})
	}
}
