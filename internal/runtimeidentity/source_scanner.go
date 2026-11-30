package runtimeidentity

// The source scanner archive is fixed DATA that can be carried by a release.
// Its bytes identify the reviewed worker, image config and single root layer.
const (
	SourceScannerReleaseSchema = "helox.release-manifest/v2"
	SourceScannerAssetName     = "source-scanner-v3-linux-amd64.tar"
	SourceScannerRole          = "source-scanner-image"
	SourceScannerComponent     = "haa-source-scanner"
	SourceScannerVersion       = "0.1.0"
	SourceScannerArchiveSHA256 = "54199f9f9f7a76e00260c4b1ae11de875c2c3385c57b9db20a5c4b051b349745"
	SourceScannerArchiveSize   = 5007360
	SourceScannerConfigSHA256  = "f3a02bc6a2fb0b137243a266033f2152589827436361c95271e49a27b878c79e"
	SourceScannerLayerSHA256   = "14d14b070f29be8958731580e89d4488a927585d4a644da904291b5b16977b09"
	// The containerd store uses the Docker schema 2 manifest from loading the
	// fixed archive. That manifest binds the same config and uncompressed layer.
	SourceScannerManifestSHA256 = "a7cd25ce0b0b66f9e18dc5e34326dfac9e9f04d1a32428ed2c064711dbe3c5d3"
	SourceScannerNoticeName     = "source-scanner-NOTICE.txt"
	SourceScannerNoticeSHA256   = "f28bd9f791e1ef55fcfe6476f8b729041497c48769463fed5be889957bc178f4"
	SourceScannerNoticeSize     = 352066
	SourceScannerRelinkName     = "source-scanner-relink-linux-amd64.tar.gz"
	SourceScannerRelinkRole     = "source-scanner-relink"
	SourceScannerRelinkMaxSize  = 64 << 20
)

func MatchesSourceScannerArchive(sha256 string, size int64) bool {
	return sha256 == SourceScannerArchiveSHA256 && size == SourceScannerArchiveSize
}

func MatchesSourceScannerNotice(sha256 string, size int64) bool {
	return sha256 == SourceScannerNoticeSHA256 && size == SourceScannerNoticeSize
}
