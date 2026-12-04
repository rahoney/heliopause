package runtimeidentity

import "testing"

func TestScannerDistributionManifestMatchesRecordedDockerEncoding(t *testing.T) {
	// The rc.10 image inspected on Docker 29.9.2 used a 318-byte config
	// and a 4,997,120-byte uncompressed layer.
	got := scannerDistributionManifestSHA256(SourceScannerConfigSHA256, 318, SourceScannerLayerSHA256, 4997120)
	if got != SourceScannerManifestSHA256 {
		t.Fatalf("Docker manifest encoding drifted: %s", got)
	}
}
