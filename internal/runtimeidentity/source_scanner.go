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
	SourceScannerNoticeName    = "source-scanner-NOTICE.txt"
	SourceScannerNoticeSHA256  = "f28bd9f791e1ef55fcfe6476f8b729041497c48769463fed5be889957bc178f4"
	SourceScannerNoticeSize    = 352066
	SourceScannerRelinkName    = "source-scanner-relink-linux-amd64.tar.gz"
	SourceScannerRelinkRole    = "source-scanner-relink"
	SourceScannerRelinkMaxSize = 64 << 20
)

func MatchesSourceScannerArchive(sha256 string, size int64) bool {
	return sha256 == SourceScannerArchiveSHA256 && size == SourceScannerArchiveSize
}

func MatchesSourceScannerNotice(sha256 string, size int64) bool {
	return sha256 == SourceScannerNoticeSHA256 && size == SourceScannerNoticeSize
}
