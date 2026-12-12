package pypi

import (
	"archive/zip"
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"slices"

	"github.com/rahoney/heliopause/internal/core/domain"
)

const (
	pythonSourceMaxFileBytes = 20 << 20
	pythonSourceMaxFiles     = 10_000
)

// PythonSourceMaxInputBytes caps the raw source bytes per archive request.
const PythonSourceMaxInputBytes = 200 << 20

// PythonSourceFile contains owned archive-member bytes and their measured hash.
type PythonSourceFile struct {
	Path   string
	SHA256 string
	Body   []byte
}

// ReadPythonSourceInput returns the selected raw .py members only after the
// entire archive and the previously measured source inventory agree.
func ReadPythonSourceInput(ctx context.Context, reader io.ReaderAt, artifact domain.AcquiredArtifact, filename string, target WheelTarget, limits WheelLimits, expected PythonSourceInventory, maxBytes int64) ([]PythonSourceFile, error) {
	return ReadPythonContent(ctx, reader, artifact, filename, target, limits, expected, maxBytes, nil)
}

// ExtensionInspector measures one verified wheel member synchronously and
// returns the SHA-256 of the bytes it consumed. Results are provisional
// until ReadPythonContent has authenticated the entire selection.
type ExtensionInspector func(context.Context, io.ReaderAt, int64, string, uint32) (string, error)

func ReadPythonContent(ctx context.Context, reader io.ReaderAt, artifact domain.AcquiredArtifact, filename string, target WheelTarget, limits WheelLimits, expected PythonSourceInventory, maxBytes int64, inspect ExtensionInspector) ([]PythonSourceFile, error) {
	if ctx == nil || reader == nil || maxBytes < 0 || maxBytes > PythonSourceMaxInputBytes || expected.MemberCount < 0 ||
		expected.MemberCount > pythonSourceMaxFiles || !validSHA256(expected.ManifestSHA256) {
		return nil, errors.New("python source input requires a verified inventory and bounded selection")
	}
	id := artifact.Identity()
	declared, ok := artifact.DeclaredIntegrity()
	if _, supported := ProfileForSource(id.Source()); !supported || !ok || declared != "sha256:"+artifact.Digest().String() ||
		!validSHA256(artifact.Digest().String()) || artifact.SizeBytes() == 0 || artifact.SizeBytes() > 1<<63-2 {
		return nil, errors.New("python source input requires exact acquired artifact integrity")
	}
	reader = pythonSourceReaderAt{ctx, reader}
	size := int64(artifact.SizeBytes())
	capture := pythonSourceCapture{ctx: ctx, remaining: maxBytes, limit: expected.MemberCount, inspect: inspect}
	var project, version string
	var observed PythonSourceInventory
	switch id.Variant() {
	case "wheel", "derived-wheel":
		info, err := inspectWheel(reader, size, filename, artifact.Digest().String(), target, limits, IsPyTorchSource(id.Source()), &capture)
		if err != nil {
			return nil, err
		}
		project, version, observed = info.Project, info.Version, info.PythonSourceInventory()
	case "sdist":
		section := &io.LimitedReader{R: io.NewSectionReader(reader, 0, size), N: size}
		info, err := inspectSdist(section, filename, artifact.Digest().String(), DefaultSdistLimits(), &capture)
		if err != nil {
			return nil, err
		}
		if section.N != 0 {
			return nil, errors.New("python sdist differs from the acquired artifact size")
		}
		project, version, observed = info.Project, info.Version, info.PythonSourceInventory
	default:
		return nil, errors.New("python source input variant is unsupported")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if project != id.Name() || version != id.Version() || observed != expected || len(capture.files) != expected.MemberCount {
		return nil, errors.New("python source input differs from the acquired artifact or measured inventory")
	}
	slices.SortFunc(capture.files, func(a, b PythonSourceFile) int { return cmp.Compare(a.Path, b.Path) })
	return capture.files, nil
}

type pythonSourceCapture struct {
	inspect   ExtensionInspector
	ctx       context.Context
	files     []PythonSourceFile
	remaining int64
	limit     int
}

func (c *pythonSourceCapture) read(name string, size int64, reader io.Reader) (pythonSourceMember, error) {
	if err := c.ctx.Err(); err != nil {
		return pythonSourceMember{}, err
	}
	if size < 0 || size > pythonSourceMaxFileBytes || size > c.remaining || len(c.files) >= c.limit {
		return pythonSourceMember{}, errors.New("python source input exceeds the selected budget")
	}
	body, err := io.ReadAll(io.LimitReader(reader, size+1))
	if err != nil || int64(len(body)) != size {
		return pythonSourceMember{}, errors.New("python source member size or integrity is invalid")
	}
	digest := sha256.Sum256(body)
	encoded := hex.EncodeToString(digest[:])
	c.files = append(c.files, PythonSourceFile{Path: name, SHA256: encoded, Body: body})
	c.remaining -= size
	return pythonSourceMember{name, size, encoded}, nil
}

func (c *pythonSourceCapture) readWheel(info WheelInspection, entries map[string]*zip.File) error {
	if c.inspect != nil {
		for _, member := range info.Surface.InstalledFiles {
			if member.Role != RuntimeRolePythonExtension {
				continue
			}
			if err := c.ctx.Err(); err != nil {
				return err
			}
			entry := entries[member.ArchivePath]
			body, err := readZipEntry(entry, member.Size)
			if err != nil || int64(len(body)) != member.Size {
				return errors.New("cannot read verified wheel extension")
			}
			digest, err := c.inspect(c.ctx, bytes.NewReader(body), member.Size, member.ArchivePath, uint32(entry.Mode().Perm()))
			if err != nil || digest != member.SHA256 {
				return errors.New("wheel extension inspection differs from verified RECORD")
			}
		}
	}
	for _, file := range info.Files {
		if !isPythonSourceMember(file.Path) {
			continue
		}
		entry := entries[file.Path]
		if entry == nil {
			return errors.New("verified Python wheel member is missing")
		}
		reader, err := entry.Open()
		if err != nil {
			return errors.New("open verified Python wheel member")
		}
		member, readErr := c.read(file.Path, file.Size, reader)
		if err := errors.Join(readErr, reader.Close()); err != nil {
			return err
		}
		if member.digest != file.SHA256 {
			return errors.New("python wheel member differs from its verified RECORD")
		}
	}
	return nil
}

type pythonSourceReaderAt struct {
	ctx    context.Context
	reader io.ReaderAt
}

func (r pythonSourceReaderAt) ReadAt(body []byte, offset int64) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.reader.ReadAt(body, offset)
}
