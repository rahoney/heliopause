// Package githubrelease performs bounded, non-executing inspection of a
// GitHub Release asset held only in controlled intake.
package githubrelease

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/rahoney/heliopause/internal/core/domain"
	"github.com/rahoney/heliopause/internal/inspection/content"
)

const (
	archiveEntryLimit = 10000
	archiveFileLimit  = 64 << 20
	archiveTotalLimit = 200 << 20
)

// StaticInspector never executes or extracts the acquired asset.
type StaticInspector struct {
	intakeRoot string
	binary     bool
}

func NewStaticInspector(intakeRoot string) (*StaticInspector, error) {
	if !filepath.IsAbs(intakeRoot) {
		return nil, errors.New("GitHub Release static inspector intake root must be absolute")
	}
	return &StaticInspector{intakeRoot: filepath.Clean(intakeRoot)}, nil
}

// NewBinaryStaticInspector enables the ELF inventory for standalone release assets.
func NewBinaryStaticInspector(intakeRoot string) (*StaticInspector, error) {
	inspector, err := NewStaticInspector(intakeRoot)
	if err != nil {
		return nil, err
	}
	inspector.binary = true
	return inspector, nil
}

func (i *StaticInspector) Inspect(ctx context.Context, artifact domain.AcquiredArtifact) (domain.InspectionReport, error) {
	if ctx == nil || ctx.Err() != nil || i == nil || artifact.Identity().Source().String() != "github-release" {
		return domain.InspectionReport{}, errors.New("GitHub Release static inspection request is invalid")
	}
	file, err := i.openAsset(artifact)
	if err != nil {
		return domain.InspectionReport{}, err
	}
	defer file.Close()
	if !i.binary {
		return i.inspectAsset(ctx, file, artifact, nil)
	}
	before, err := file.Stat()
	if err != nil {
		return domain.InspectionReport{}, err
	}
	inventory := content.NewReleaseELFInventory(artifact)
	static, err := i.inspectAsset(ctx, file, artifact, inventory)
	if err != nil {
		return static, err
	}
	if err := ctx.Err(); err != nil {
		return domain.InspectionReport{}, err
	}
	verified := len(static.Findings()) == 0
	if verified {
		digest := sha256.New()
		measured, err := io.Copy(digest, releaseRead{ctx, io.NewSectionReader(file, 0, before.Size())})
		if err != nil {
			return domain.InspectionReport{}, err
		}
		after, err := file.Stat()
		if err != nil || !os.SameFile(before, after) || before.Mode() != after.Mode() || before.Size() != after.Size() || !before.ModTime().Equal(after.ModTime()) || measured != before.Size() || hex.EncodeToString(digest.Sum(nil)) != artifact.Digest().String() {
			static, err = i.finding(artifact, "M6_ASSET_INTEGRITY_MISMATCH", "GitHub Release static input differs from the acquired asset.")
			if err != nil {
				return domain.InspectionReport{}, err
			}
			verified = false
		}
	}
	binary, err := inventory.Report(verified)
	if err != nil {
		return domain.InspectionReport{}, err
	}
	return domain.NewCompositeInspectionReport([]domain.InspectionReport{static, binary})
}

func (i *StaticInspector) inspectAsset(ctx context.Context, file *os.File, artifact domain.AcquiredArtifact, inventory *content.ReleaseELFInventory) (domain.InspectionReport, error) {
	header := make([]byte, 64)
	n, _ := io.ReadFull(file, header)
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return domain.InspectionReport{}, err
	}
	filename := artifact.Identity().Variant()
	switch {
	case n >= 4 && bytes.Equal(header[:4], []byte{0x7f, 'E', 'L', 'F'}):
		if strings.HasSuffix(filename, ".zip") || strings.HasSuffix(filename, ".tar.gz") {
			return i.finding(artifact, "M6_FORMAT_NAME_MISMATCH", "GitHub Release asset filename does not match ELF bytes.")
		}
		if err := inspectELF(header[:n], artifact.SizeBytes()); err != nil {
			return i.finding(artifact, "M6_ELF_PLATFORM_UNSUPPORTED", "GitHub Release ELF is not a supported Linux amd64 candidate.")
		}
		if inventory != nil {
			digest, err := inventory.Inspect(ctx, file, int64(artifact.SizeBytes()), filename, 0)
			if err != nil {
				return domain.InspectionReport{}, err
			}
			if digest != artifact.Digest().String() {
				return i.finding(artifact, "M6_ASSET_INTEGRITY_MISMATCH", "GitHub Release ELF differs from the acquired asset.")
			}
		}
		return i.complete(artifact, "github-release-elf-static", "GitHub Release Linux amd64 ELF static header inspection completed.")
	case n >= 4 && (bytes.Equal(header[:4], []byte{'P', 'K', 3, 4}) || bytes.Equal(header[:4], []byte{'P', 'K', 5, 6})):
		if !strings.HasSuffix(filename, ".zip") {
			return i.finding(artifact, "M6_FORMAT_NAME_MISMATCH", "GitHub Release asset filename does not match ZIP bytes.")
		}
		if err := inspectZIP(ctx, file, int64(artifact.SizeBytes()), inventory); err != nil {
			return i.finding(artifact, "M6_ARCHIVE_INVALID", "GitHub Release ZIP archive is unsafe or exceeds bounds.")
		}
		return i.complete(artifact, "github-release-zip-static", "GitHub Release ZIP static archive inspection completed.")
	case n >= 2 && header[0] == 0x1f && header[1] == 0x8b:
		if !strings.HasSuffix(filename, ".tar.gz") {
			return i.finding(artifact, "M6_FORMAT_NAME_MISMATCH", "GitHub Release asset filename does not match tar.gz bytes.")
		}
		if err := inspectTarGZ(ctx, file, inventory); err != nil {
			return i.finding(artifact, "M6_ARCHIVE_INVALID", "GitHub Release tar.gz archive is unsafe or exceeds bounds.")
		}
		return i.complete(artifact, "github-release-targz-static", "GitHub Release tar.gz static archive inspection completed.")
	default:
		return i.finding(artifact, "M6_FORMAT_UNSUPPORTED", "GitHub Release asset format is unsupported.")
	}
}

func (i *StaticInspector) openAsset(artifact domain.AcquiredArtifact) (*os.File, error) {
	parts := strings.Split(artifact.ContentHandle(), ":")
	if len(parts) != 3 || parts[0] != "intake" || parts[2] != "github-release" {
		return nil, errors.New("GitHub Release intake handle is invalid")
	}
	runID, err := domain.ParseRunID(parts[1])
	if err != nil {
		return nil, errors.New("GitHub Release intake handle is invalid")
	}
	if !i.binary {
		assetPath := filepath.Join(i.intakeRoot, runID.String(), "asset")
		info, err := os.Lstat(assetPath)
		if err != nil || !info.Mode().IsRegular() || uint64(info.Size()) != artifact.SizeBytes() {
			return nil, errors.New("GitHub Release intake asset is invalid")
		}
		return os.Open(assetPath)
	}
	root, err := os.OpenRoot(i.intakeRoot)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	runInfo, err := root.Lstat(runID.String())
	if err != nil || !runInfo.IsDir() {
		return nil, errors.New("GitHub Release intake run is invalid")
	}
	held, err := root.OpenRoot(runID.String())
	if err != nil {
		return nil, err
	}
	defer held.Close()
	opened, err := held.Stat(".")
	if err != nil || !os.SameFile(runInfo, opened) {
		return nil, errors.New("GitHub Release intake run changed while opening")
	}
	info, err := held.Lstat("asset")
	if err != nil || !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 || uint64(info.Size()) != artifact.SizeBytes() {
		return nil, errors.New("GitHub Release intake asset is invalid")
	}
	file, err := held.OpenFile("asset", os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	current, err := file.Stat()
	if err != nil || !os.SameFile(info, current) || !current.Mode().IsRegular() || uint64(current.Size()) != artifact.SizeBytes() {
		return nil, errors.Join(errors.New("GitHub Release intake asset changed while opening"), err, file.Close())
	}
	return file, nil
}

func inspectELF(header []byte, size uint64) error {
	if len(header) < 64 || header[4] != 2 || header[5] != 1 || header[6] != 1 || binary.LittleEndian.Uint16(header[18:20]) != 62 || binary.LittleEndian.Uint16(header[52:54]) != 64 {
		return errors.New("unsupported ELF")
	}
	phoff, phents, phnum := binary.LittleEndian.Uint64(header[32:40]), binary.LittleEndian.Uint16(header[54:56]), binary.LittleEndian.Uint16(header[56:58])
	if phents != 56 || phnum > 128 || phoff > size || uint64(phnum)*56 > size-phoff {
		return errors.New("invalid ELF program headers")
	}
	return nil
}

func inspectZIP(ctx context.Context, file *os.File, size int64, inventory *content.ReleaseELFInventory) error {
	reader, err := zip.NewReader(file, size)
	if err != nil || len(reader.File) > archiveEntryLimit {
		return errors.New("invalid ZIP")
	}
	var total uint64
	seen := map[string]bool{}
	for _, entry := range reader.File {
		mode := entry.Mode()
		if !safeArchivePath(entry.Name) || seen[entry.Name] || entry.UncompressedSize64 > archiveFileLimit || (mode&os.ModeSymlink != 0) || (!entry.FileInfo().IsDir() && !mode.IsRegular()) {
			return errors.New("unsafe ZIP entry")
		}
		seen[entry.Name] = true
		total += entry.UncompressedSize64
		if total > archiveTotalLimit {
			return errors.New("ZIP exceeds bounds")
		}
		if inventory != nil {
			if entry.FileInfo().IsDir() {
				if entry.UncompressedSize64 != 0 {
					return errors.New("ZIP directory has payload")
				}
				continue
			}
			stream, err := entry.Open()
			if err != nil {
				return err
			}
			readErr := inspectArchiveMember(ctx, stream, inventory, entry.Name, int64(entry.UncompressedSize64), uint32(mode.Perm()))
			if err := errors.Join(readErr, stream.Close()); err != nil {
				return err
			}
		}
	}
	return nil
}

func inspectTarGZ(ctx context.Context, file *os.File, inventory *content.ReleaseELFInventory) error {
	gzipReader, err := gzip.NewReader(releaseRead{ctx, file})
	if err != nil {
		return err
	}
	defer gzipReader.Close()
	decoded := &io.LimitedReader{R: gzipReader, N: archiveTotalLimit + 1}
	reader := tar.NewReader(decoded)
	seen := map[string]bool{}
	entries := 0
	var total int64
	for {
		header, err := reader.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		entries++
		if header.Size < 0 || header.Size > archiveFileLimit || total > archiveTotalLimit-header.Size {
			return errors.New("unsafe tar entry")
		}
		total += header.Size
		if entries > archiveEntryLimit || total > archiveTotalLimit || !safeArchivePath(header.Name) || seen[header.Name] || (header.Typeflag != tar.TypeReg && header.Typeflag != tar.TypeDir) {
			return errors.New("unsafe tar entry")
		}
		seen[header.Name] = true
		if inventory != nil {
			if header.Typeflag == tar.TypeDir {
				if header.Size != 0 {
					return errors.New("tar directory has payload")
				}
			} else if err := inspectArchiveMember(ctx, reader, inventory, header.Name, header.Size, uint32(header.Mode)); err != nil {
				return err
			}
		}
	}
	if inventory == nil {
		return nil
	}
	var buffer [32 << 10]byte
	for {
		n, err := decoded.Read(buffer[:])
		if decoded.N <= 0 || len(bytes.Trim(buffer[:n], "\x00")) != 0 {
			return errors.New("tar has uninspected decoded data or exceeds bounds")
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
	}
	return ctx.Err()
}

type releaseRead struct {
	ctx context.Context
	io.Reader
}

func (r releaseRead) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.Reader.Read(p)
}

func inspectArchiveMember(ctx context.Context, raw io.Reader, inventory *content.ReleaseELFInventory, name string, size int64, mode uint32) error {
	reader := releaseRead{ctx, raw}
	var prefix [4]byte
	prefixSize := min(int64(len(prefix)), size)
	if _, err := io.ReadFull(reader, prefix[:prefixSize]); err != nil {
		return err
	}
	var body bytes.Buffer
	var destination io.Writer = io.Discard
	elf := bytes.Equal(prefix[:prefixSize], []byte{0x7f, 'E', 'L', 'F'})
	if elf {
		body.Grow(int(size))
		_, _ = body.Write(prefix[:prefixSize])
		destination = &body
	}
	measured, err := io.Copy(destination, io.LimitReader(reader, size-prefixSize+1))
	if err != nil || measured+prefixSize != size {
		return errors.Join(errors.New("archive member size or integrity differs"), err)
	}
	if elf {
		_, err = inventory.Inspect(ctx, bytes.NewReader(body.Bytes()), size, name, mode)
	}
	return errors.Join(err, ctx.Err())
}

func safeArchivePath(value string) bool {
	return value != "" && !strings.HasPrefix(value, "/") && path.Clean(value) == value && !strings.HasPrefix(value, "../") && value != "."
}

func (i *StaticInspector) complete(artifact domain.AcquiredArtifact, kind, summary string) (domain.InspectionReport, error) {
	return i.report(artifact, kind, summary, "")
}
func (i *StaticInspector) finding(artifact domain.AcquiredArtifact, code, summary string) (domain.InspectionReport, error) {
	return i.report(artifact, "github-release-static", summary, code)
}
func (i *StaticInspector) report(artifact domain.AcquiredArtifact, kind, summary, code string) (domain.InspectionReport, error) {
	checkID, _ := domain.NewCheckID("github-release-static")
	profile, _ := domain.CheckProfileDigest("github-release-static-v1", "")
	check, _ := domain.NewCheckExecution(checkID, domain.CheckInspection, true, domain.CapabilitySupported, domain.ExecutionCompleted, "", profile)
	evidenceID, _ := domain.NewEvidenceID("github-release-static-result")
	evidence, err := domain.NewEvidence(evidenceID, checkID, artifact.Identity(), artifact.Digest(), kind, summary)
	if err != nil {
		return domain.InspectionReport{}, err
	}
	if code == "" {
		return domain.NewInspectionReport(check, nil, []domain.Evidence{evidence})
	}
	finding, _ := domain.NewFinding(code, []domain.EvidenceID{evidenceID})
	return domain.NewInspectionReport(check, []domain.Finding{finding}, []domain.Evidence{evidence})
}

func (i *StaticInspector) ExpectedChecks(ctx context.Context, a domain.AcquiredArtifact, kind domain.CheckKind) ([]domain.CheckRequirement, error) {
	if i == nil || ctx == nil || ctx.Err() != nil || kind != domain.CheckInspection || a.Identity().Source().String() != "github-release" {
		return nil, errors.New("github release static declaration is invalid")
	}
	id, _ := domain.NewCheckID("github-release-static")
	profile, _ := domain.CheckProfileDigest("github-release-static-v1", "")
	requirement, err := domain.NewCheckRequirement(id, kind, true, profile)
	result := []domain.CheckRequirement{requirement}
	if err != nil || !i.binary {
		return result, err
	}
	checks, err := content.ReleaseELFChecks()
	return append(result, checks...), err
}
