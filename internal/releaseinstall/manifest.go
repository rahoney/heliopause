package releaseinstall

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/rahoney/heliopause/internal/runtimeidentity"

	"golang.org/x/mod/semver"
)

const maximumManifestBytes = 1 << 20

var (
	commitPattern         = regexp.MustCompile(`^[0-9a-f]{40}$`)
	releaseRunPattern     = regexp.MustCompile(`^https://github\.com/rahoney/heliopause/actions/runs/([1-9][0-9]{0,19})$`)
	runtimeReleasePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)
)

// ReleaseFile is an untrusted manifest declaration, never installation approval.
type ReleaseFile struct {
	Name, Platform, Role, SHA256 string
	Size                         int64
}

// ReleaseManifest is a bounded, structurally checked view. Authenticity and
// content inspection still belong to their existing providers and Policy.
type ReleaseManifest struct {
	value  manifest
	sha256 string
}

func (m ReleaseManifest) Version() string      { return m.value.Version }
func (m ReleaseManifest) SourceCommit() string { return m.value.SourceCommit }
func (m ReleaseManifest) SHA256() string       { return m.sha256 }
func (m ReleaseManifest) WorkflowRun() string {
	match := releaseRunPattern.FindStringSubmatch(m.value.WorkflowRun)
	if len(match) != 2 {
		return ""
	}
	return match[1]
}
func (m ReleaseManifest) RuntimeLockSHA256() string { return m.value.RuntimeLock.SHA256 }
func (m ReleaseManifest) GVisorRelease() string     { return m.value.RuntimeLock.GVisorRelease }
func (m ReleaseManifest) GVisorCommit() string      { return m.value.RuntimeLock.GVisorCommit }

func (m ReleaseManifest) Files() []ReleaseFile {
	if m.value.Schema != manifestSchema && !m.HasSourceScanner() {
		return nil
	}
	files := make([]ReleaseFile, 0, len(m.value.Assets)+2)
	for _, item := range m.value.Assets {
		files = append(files, ReleaseFile(item))
	}
	for _, item := range []record{m.value.SBOM, m.value.RuntimeImages} {
		files = append(files, ReleaseFile{Name: item.Name, Role: "release-metadata", SHA256: item.SHA256, Size: item.Size})
	}
	sort.Slice(files, func(i, j int) bool { return files[i].Name < files[j].Name })
	return files
}

// NativeUpdateFiles selects the complete approved Linux/amd64 native role set.
// Historical releases lacking any current native role or its notices fail closed.
func (m ReleaseManifest) NativeUpdateFiles() ([]ReleaseFile, error) {
	roles := nativeUpdateRoleSet()
	if m.HasSandboxResponder() {
		roles[runtimeidentity.SandboxResponderAssetName] = "sandbox-responder"
	}

	notices := map[string]bool{"pnpm-NOTICE.txt": false, "bun-NOTICE.txt": false}
	result := make([]ReleaseFile, 0, len(roles))
	for _, item := range m.Files() {
		if _, expected := notices[item.Name]; expected && item.Role == "release-metadata" && item.Platform == "linux/amd64" {
			notices[item.Name] = true
		}
		role, found := roles[item.Name]
		if found && item.Platform == "linux/amd64" && item.Role == role {
			result = append(result, item)
		}
	}
	if len(result) != len(roles) || !notices["pnpm-NOTICE.txt"] || !notices["bun-NOTICE.txt"] {
		return nil, errors.New("release does not contain the complete native update role set")
	}
	return result, nil
}

// Historical records remain readable for rollback. Current admission requires
// this component separately before accepting a new release.
func (m ReleaseManifest) HasSandboxResponder() bool {
	for _, file := range m.Files() {
		if file.Name == runtimeidentity.SandboxResponderAssetName && file.Platform == "linux/amd64" && file.Role == "sandbox-responder" {
			return true
		}
	}
	return false
}

func nativeUpdateRoleSet() map[string]string {
	return map[string]string{
		"helox-linux-amd64":                     "helox",
		"haa_gvisor_observer-linux-amd64":       "gvisor-observer",
		"haa-network-policy-helper-linux-amd64": "network-policy-helper",
		"haa-release-installer-linux-amd64":     "release-installer",
		"pnpm-linux-amd64":                      "pnpm",
		"bun-linux-amd64":                       "bun",
	}
}

// IsRuntimeData identifies the fixed nonexecutable transport role only.
// It grants neither inspection completion nor permission to execute ZIP contents.
func (f ReleaseFile) IsRuntimeData() bool {
	return f.Name == runtimeidentity.PipxRuntimeAssetName && f.Platform == "linux/amd64" && f.Role == "pipx-runtime"
}

// IsPassivePayload identifies files that retain read-only data modes.
func (f ReleaseFile) IsPassivePayload() bool {
	return f.Role == "release-metadata" || f.IsRuntimeData() ||
		(f.Name == runtimeidentity.SourceScannerAssetName && f.Platform == "linux/amd64" && f.Role == runtimeidentity.SourceScannerRole)
}

func (m ReleaseManifest) HasSourceScanner() bool {
	return m.value.hasSourceScanner()
}

func (m ReleaseManifest) SourceScannerArchive() (ReleaseFile, bool) {
	if m.HasSourceScanner() {
		for _, item := range m.value.Assets {
			if item.Name == runtimeidentity.SourceScannerAssetName {
				return ReleaseFile(item), true
			}
		}
	}
	return ReleaseFile{}, false
}

// SourceScannerImage measures the manifest-bound archive. Legacy v2 supplies
// are already validated against a fixed immutable image by the manifest.
func (m ReleaseManifest) SourceScannerImage(body []byte) (runtimeidentity.SourceScannerImage, error) {
	file, found := m.SourceScannerArchive()
	if !found {
		return runtimeidentity.SourceScannerImage{}, errors.New("release lacks the source scanner archive")
	}
	if m.value.Schema == runtimeidentity.SourceScannerReleaseSchema {
		if int64(len(body)) != file.Size || fmt.Sprintf("%x", sha256.Sum256(body)) != file.SHA256 {
			return runtimeidentity.SourceScannerImage{}, errors.New("source scanner archive differs from its fixed release supply")
		}
		return runtimeidentity.LegacySourceScannerImage(), nil
	}
	return runtimeidentity.MeasureSourceScannerImage(body, file.SHA256, file.Size)
}

func (m ReleaseManifest) HasPipxRuntime() bool {
	for _, file := range m.Files() {
		if file.IsRuntimeData() {
			return true
		}
	}
	return false
}

// NativeUpdatePayloads shares the existing complete native selection with all
// graph, proof, protected copy and recovery consumers. Legacy sets stay distinct.
func (m ReleaseManifest) NativeUpdatePayloads() ([]ReleaseFile, error) {
	native, err := m.NativeUpdateFiles()
	if err != nil {
		return nil, err
	}
	files := append([]ReleaseFile(nil), native...)
	for _, file := range m.Files() {
		if file.IsPassivePayload() {
			files = append(files, file)
		}
	}
	expected := 10
	if m.HasPipxRuntime() {
		expected = 12
	}
	if m.HasSandboxResponder() {
		expected++
	}
	if m.HasSourceScanner() {
		expected += 2
	}
	if len(files) != expected {
		return nil, errors.New("native update payload set is incomplete")
	}
	sort.Slice(files, func(i, j int) bool { return files[i].Name < files[j].Name })
	return files, nil
}

func parseManifest(body []byte) (manifest, error) {
	var value manifest
	if json.Unmarshal(body, &value) != nil || (value.Schema != manifestSchema && !value.hasSourceScanner()) || !versionPattern.MatchString(value.Version) || !commitPattern.MatchString(value.SourceCommit) || value.WorkflowRun == "" || len(value.Assets) == 0 {
		return manifest{}, errors.New("release manifest is invalid")
	}
	if !validRuntimeLock(value.RuntimeLock) || !validRecord(value.SBOM, sbomName) || !validRecord(value.RuntimeImages, runtimeImagesName) {
		return manifest{}, errors.New("release manifest binding is invalid")
	}
	return value, nil
}

// ParseReleaseManifest is the strict product reader of the existing release
// wire format. It never reads a path, executes a file or changes installation.
func ParseReleaseManifest(body []byte) (ReleaseManifest, error) {
	if len(body) == 0 || len(body) > maximumManifestBytes || !utf8.Valid(body) || !uniqueMetadataJSON(body, nil) {
		return ReleaseManifest{}, errors.New("release manifest JSON is invalid or excessive")
	}
	value, err := parseManifest(body)
	if err != nil {
		return ReleaseManifest{}, err
	}
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&value) != nil || decoder.Decode(&struct{}{}) != io.EOF || !semver.IsValid(value.Version) || !releaseRunPattern.MatchString(value.WorkflowRun) {
		return ReleaseManifest{}, errors.New("release manifest context or fields are invalid")
	}
	if value.SBOM.Size > 8<<20 || value.RuntimeImages.Size > 1<<20 || !runtimeReleasePattern.MatchString(value.RuntimeLock.GVisorRelease) {
		return ReleaseManifest{}, errors.New("release metadata binding exceeds supported bounds")
	}
	want := map[string]struct{ platform, role string }{
		"helox-linux-amd64":                       {"linux/amd64", "helox"},
		"helox-linux-arm64":                       {"linux/arm64", "helox"},
		"helox-darwin-amd64":                      {"darwin/amd64", "helox"},
		"helox-darwin-arm64":                      {"darwin/arm64", "helox"},
		"haa_gvisor_observer-linux-amd64":         {"linux/amd64", "gvisor-observer"},
		"haa-network-policy-helper-linux-amd64":   {"linux/amd64", "network-policy-helper"},
		"helox-linux-amd64.deb":                   {"linux/amd64", "os-package-deb"},
		"helox-linux-amd64.rpm":                   {"linux/amd64", "os-package-rpm"},
		"haa-release-installer-linux-amd64":       {"linux/amd64", "release-installer"},
		"pnpm-linux-amd64":                        {"linux/amd64", "pnpm"},
		"pnpm-NOTICE.txt":                         {"linux/amd64", "release-metadata"},
		"bun-linux-amd64":                         {"linux/amd64", "bun"},
		"bun-NOTICE.txt":                          {"linux/amd64", "release-metadata"},
		runtimeidentity.PipxRuntimeAssetName:      {"linux/amd64", "pipx-runtime"},
		"pipx-NOTICE.txt":                         {"linux/amd64", "release-metadata"},
		runtimeidentity.SandboxResponderAssetName: {"linux/amd64", "sandbox-responder"},
		runtimeidentity.SourceScannerAssetName:    {"linux/amd64", runtimeidentity.SourceScannerRole},
		runtimeidentity.SourceScannerNoticeName:   {"linux/amd64", "release-metadata"},
		runtimeidentity.SourceScannerRelinkName:   {"linux/amd64", runtimeidentity.SourceScannerRelinkRole},
	}
	scannerRelease := value.hasSourceScanner()
	assetCount := len(value.Assets)
	if !scannerRelease {
		delete(want, runtimeidentity.SourceScannerAssetName)
		delete(want, runtimeidentity.SourceScannerNoticeName)
		delete(want, runtimeidentity.SourceScannerRelinkName)
	}
	if scannerRelease && assetCount != len(want) || !scannerRelease && !slices.Contains([]int{8, 9, 11, 13, 14, 15, 16}, assetCount) {
		return ReleaseManifest{}, errors.New("release asset set is incomplete")
	}
	seen := make(map[string]bool, len(value.Assets))
	for _, item := range value.Assets {
		spec, found := want[item.Name]
		if !found || seen[item.Name] || spec.platform != item.Platform || spec.role != item.Role || !validRecord(record{item.Name, item.SHA256, item.Size}, item.Name) {
			return ReleaseManifest{}, errors.New("release asset binding is invalid or ambiguous")
		}
		if item.Name == "pnpm-NOTICE.txt" && item.Size > 64<<10 || item.Name == "pnpm-linux-amd64" && item.Size > 64<<20 {
			return ReleaseManifest{}, errors.New("pnpm native or notice size exceeds its fixed role")
		}
		if item.Name == "bun-NOTICE.txt" && item.Size > 64<<10 || item.Name == "bun-linux-amd64" && item.Size > 128<<20 {
			return ReleaseManifest{}, errors.New("bun native or notice size exceeds its fixed role")
		}
		if item.Name == runtimeidentity.PipxRuntimeAssetName && item.Size > 8<<20 || item.Name == "pipx-NOTICE.txt" && item.Size > 64<<10 {
			return ReleaseManifest{}, errors.New("pipx DATA or notices exceed their fixed role")
		}
		if item.Name == runtimeidentity.SandboxResponderAssetName && item.Size > runtimeidentity.SandboxResponderMaxBytes {
			return ReleaseManifest{}, errors.New("sandbox responder exceeds its fixed supply")
		}
		if value.Schema == runtimeidentity.SourceScannerReleaseSchema {
			if item.Name == runtimeidentity.SourceScannerAssetName && !runtimeidentity.MatchesSourceScannerArchive(item.SHA256, item.Size) {
				return ReleaseManifest{}, errors.New("source scanner differs from its fixed release supply")
			}
			if item.Name == runtimeidentity.SourceScannerNoticeName && !runtimeidentity.MatchesSourceScannerNotice(item.SHA256, item.Size) {
				return ReleaseManifest{}, errors.New("source scanner notice differs from its fixed release supply")
			}
		}
		if item.Name == runtimeidentity.SourceScannerAssetName && item.Size > runtimeidentity.SourceScannerArchiveMaxSize ||
			item.Name == runtimeidentity.SourceScannerNoticeName && item.Size > runtimeidentity.SourceScannerNoticeMaxSize {
			return ReleaseManifest{}, errors.New("source scanner archive or notice exceeds its size bound")
		}
		if item.Name == runtimeidentity.SourceScannerRelinkName && item.Size > runtimeidentity.SourceScannerRelinkMaxSize {
			return ReleaseManifest{}, errors.New("source scanner relink asset exceeds its size bound")
		}
		seen[item.Name] = true
	}
	if seen["pnpm-linux-amd64"] != seen["pnpm-NOTICE.txt"] || seen["pnpm-linux-amd64"] && !seen["haa-release-installer-linux-amd64"] {
		return ReleaseManifest{}, errors.New("native pnpm and passive notices require the complete current release set")
	}
	if seen["bun-linux-amd64"] != seen["bun-NOTICE.txt"] || seen["bun-linux-amd64"] && (!seen["pnpm-linux-amd64"] || !seen["haa-release-installer-linux-amd64"]) {
		return ReleaseManifest{}, errors.New("native bun and passive notices require the complete current release set")
	}
	if seen[runtimeidentity.PipxRuntimeAssetName] != seen["pipx-NOTICE.txt"] || seen[runtimeidentity.PipxRuntimeAssetName] && !seen["bun-linux-amd64"] {
		return ReleaseManifest{}, errors.New("pipx DATA and notices require the complete current release set")
	}
	if seen[runtimeidentity.SandboxResponderAssetName] && ((!scannerRelease && assetCount != 14 && assetCount != 16) || !seen["bun-linux-amd64"]) {
		return ReleaseManifest{}, errors.New("sandbox responder requires the complete current release set")
	}
	for name := range want {
		if name != "haa-release-installer-linux-amd64" && name != "pnpm-linux-amd64" && name != "pnpm-NOTICE.txt" && name != "bun-linux-amd64" && name != "bun-NOTICE.txt" && name != runtimeidentity.PipxRuntimeAssetName && name != "pipx-NOTICE.txt" && name != runtimeidentity.SandboxResponderAssetName && !seen[name] {
			return ReleaseManifest{}, errors.New("release asset set is incomplete")
		}
	}
	sum := sha256.Sum256(body)
	return ReleaseManifest{value: value, sha256: hex.EncodeToString(sum[:])}, nil
}

// The decoder's struct matching is case-insensitive; reject noncanonical and
// duplicate keys before decoding so no consumer can interpret another value.
func uniqueMetadataJSON(body []byte, canonicalKeys map[string]bool) bool {
	decoder := json.NewDecoder(bytes.NewReader(body))
	var value func(int) bool
	value = func(depth int) bool {
		if depth > 8 {
			return false
		}
		token, err := decoder.Token()
		if err != nil {
			return false
		}
		delimiter, compound := token.(json.Delim)
		if !compound {
			return true
		}
		switch delimiter {
		case '{':
			seen := map[string]bool{}
			for decoder.More() {
				key, err := decoder.Token()
				if err != nil {
					return false
				}
				name, ok := key.(string)
				canonical := strings.ToLower(name) == name
				if canonicalKeys != nil {
					canonical = canonicalKeys[name]
				}
				if !ok || seen[name] || !canonical {
					return false
				}
				seen[name] = true
				if !value(depth + 1) {
					return false
				}
			}
			end, err := decoder.Token()
			return err == nil && end == json.Delim('}')
		case '[':
			for decoder.More() {
				if !value(depth + 1) {
					return false
				}
			}
			end, err := decoder.Token()
			return err == nil && end == json.Delim(']')
		default:
			return false
		}
	}
	if !value(0) {
		return false
	}
	_, err := decoder.Token()
	return err == io.EOF
}
