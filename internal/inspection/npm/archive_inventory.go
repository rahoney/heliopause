package npm

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"os"
	"path/filepath"
	"strings"

	artifactnpm "github.com/rahoney/heliopause/internal/artifact/npm"
	"github.com/rahoney/heliopause/internal/core/domain"
)

// InspectArchive reuses static inspection and additionally measures every file
// and the complete compressed source. A structural finding or error yields no
// inventory. A configured content check can also report findings on that inventory.
func (i *Inspector) InspectArchive(ctx context.Context, artifact domain.AcquiredArtifact) (artifactnpm.ArchiveInventory, domain.InspectionReport, error) {
	inventory, report, err := i.measureArchive(ctx, artifact)
	if err != nil || i.source == nil {
		return inventory, report, err
	}
	report, err = i.includeSourceContent(ctx, artifact, inventory, report)
	if err != nil {
		return artifactnpm.ArchiveInventory{}, report, err
	}
	return inventory, report, nil
}

func (i *Inspector) measureArchive(ctx context.Context, artifact domain.AcquiredArtifact) (artifactnpm.ArchiveInventory, domain.InspectionReport, error) {
	capture := &archiveCapture{}
	report, err := i.inspect(ctx, artifact, capture)
	if err != nil {
		return artifactnpm.ArchiveInventory{}, report, err
	}
	if len(report.Findings()) != 0 {
		capture.inventory = artifactnpm.ArchiveInventory{}
	}
	return capture.inventory, report, nil
}

// ReadArchiveMembers returns selected regular member bytes after one complete
// verification of the original archive and inventory. The caller supplies its
// aggregate retention budget within the existing archive bound.
func (i *Inspector) ReadArchiveMembers(ctx context.Context, inventory artifactnpm.ArchiveInventory, paths []string, maxBytes int64) (map[string][]byte, error) {
	if ctx == nil || !inventory.Valid() || len(paths) == 0 || len(paths) > entryLimit || maxBytes < 0 || maxBytes > decodedLimit {
		return nil, errors.New("npm member read requires an exact inventory and bounded selection")
	}
	if err := ctx.Err(); err != nil {
		return nil, errors.Join(err, context.Cause(ctx))
	}
	selected := make(map[string]archiveSelection, len(paths))
	for _, path := range paths {
		if _, exists := selected[path]; exists {
			return nil, errors.New("npm member selection contains duplicates")
		}
		selected[path] = archiveSelection{}
	}
	matched := 0
	for _, entry := range inventory.Entries() {
		if _, wanted := selected[entry.Path]; !wanted {
			continue
		}
		if entry.Directory || entry.Size > maxBytes {
			return nil, errors.New("npm member is not regular or exceeds the selection budget")
		}
		maxBytes -= entry.Size
		selected[entry.Path] = archiveSelection{size: entry.Size}
		matched++
	}
	if matched != len(selected) {
		return nil, errors.New("npm member does not exist in the selected inventory")
	}

	capture := &archiveCapture{selected: selected}
	report, err := i.inspect(ctx, inventory.Artifact(), capture)
	if err != nil {
		return nil, errors.Join(err, context.Cause(ctx))
	}
	if len(report.Findings()) != 0 || !inventory.Equal(capture.inventory) {
		return nil, errors.New("npm member source or complete inventory differs from its selection")
	}
	if err := ctx.Err(); err != nil {
		return nil, errors.Join(err, context.Cause(ctx))
	}
	result := make(map[string][]byte, len(selected))
	for path, member := range selected {
		result[path] = member.body
	}
	return result, nil
}

type archiveSelection struct {
	size int64
	body []byte
}

type archiveCapture struct {
	compressed *io.LimitedReader
	buffered   *bufio.Reader
	decoded    *io.LimitedReader
	digest     hash.Hash
	entries    []artifactnpm.ArchiveEntry
	manifest   []byte
	inventory  artifactnpm.ArchiveInventory
	selected   map[string]archiveSelection
	visit      func(artifactnpm.ArchiveEntry, []byte) error
}

func (i *Inspector) openInventorySource(name string) (*os.File, error) {
	root, err := os.OpenRoot(i.intakeRoot)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	relative, err := filepath.Rel(i.intakeRoot, name)
	if err != nil {
		return nil, err
	}
	before, err := root.Lstat(relative)
	if err != nil || !before.Mode().IsRegular() {
		return nil, errors.New("npm inventory source is not a controlled regular file")
	}
	file, err := root.Open(relative)
	if err != nil {
		return nil, err
	}
	after, err := file.Stat()
	if err != nil || !os.SameFile(before, after) {
		return nil, errors.Join(errors.New("npm inventory source identity changed while opening"), err, file.Close())
	}
	return file, nil
}

func (c *archiveCapture) input(file *os.File, artifact domain.AcquiredArtifact) (io.Reader, error) {
	info, err := file.Stat()
	if err != nil {
		return nil, fmt.Errorf("stat npm inventory source: %w", err)
	}
	if !info.Mode().IsRegular() || info.Size() <= 0 || uint64(info.Size()) != artifact.SizeBytes() || artifact.SizeBytes() > decodedLimit {
		return nil, errors.New("npm inventory source size or type differs from its acquired subject")
	}
	c.compressed = &io.LimitedReader{R: file, N: int64(artifact.SizeBytes()) + 1}
	c.digest = sha256.New()
	c.buffered = bufio.NewReader(io.TeeReader(c.compressed, c.digest))
	return c.buffered, nil
}

func (c *archiveCapture) contents(reader *gzip.Reader) io.Reader {
	reader.Multistream(false)
	c.decoded = &io.LimitedReader{R: reader, N: decodedLimit + 1}
	return c.decoded
}

func (c *archiveCapture) entry(ctx context.Context, header *tar.Header, name string, reader io.Reader, manifest []byte) error {
	item := artifactnpm.ArchiveEntry{Path: strings.TrimPrefix(name, "package/"), Directory: header.Typeflag == tar.TypeDir, Size: header.Size, Mode: header.Mode}
	selection, selected := c.selected[item.Path]
	if selected && (item.Directory || item.Size != selection.size) {
		return errors.New("npm selected member type or size changed")
	}
	if !item.Directory {
		digest := sha256.New()
		if manifest != nil {
			_, _ = digest.Write(manifest) // hash.Hash.Write never fails.
			c.manifest = append([]byte(nil), manifest...)
			if selected {
				selection.body = bytes.Clone(manifest)
			}
		} else {
			var payload bytes.Buffer
			var writer io.Writer = digest
			if selected {
				payload.Grow(int(item.Size))
				writer = io.MultiWriter(digest, &payload)
			}
			if err := copyArchivePayload(ctx, writer, reader, header.Size); err != nil {
				return err
			}
			if selected {
				selection.body = payload.Bytes()
			}
		}
		var err error
		item.Digest, err = domain.NewSHA256Digest(hex.EncodeToString(digest.Sum(nil)))
		if err != nil {
			return err
		}
	}
	if selected {
		if c.visit != nil {
			if err := c.visit(item, selection.body); err != nil {
				return err
			}
		} else {
			c.selected[item.Path] = selection
		}
	}
	c.entries = append(c.entries, item)
	return nil
}

func copyArchivePayload(ctx context.Context, writer io.Writer, reader io.Reader, size int64) error {
	buffer := make([]byte, 32<<10)
	remaining := size
	for remaining > 0 {
		if err := ctx.Err(); err != nil {
			return err
		}
		n, err := io.ReadFull(reader, buffer[:min(int64(len(buffer)), remaining)])
		if err != nil {
			return err
		}
		if written, err := writer.Write(buffer[:n]); err != nil {
			return err
		} else if written != n {
			return io.ErrShortWrite
		}
		remaining -= int64(n)
	}
	return ctx.Err()
}

func (c *archiveCapture) finish(ctx context.Context, artifact domain.AcquiredArtifact) error {
	buffer := make([]byte, 32<<10)
	zero := make([]byte, len(buffer))
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		n, err := c.decoded.Read(buffer)
		if !bytes.Equal(buffer[:n], zero[:n]) || c.decoded.N == 0 {
			return errors.New("npm inventory archive has excess or nonzero trailing decoded content")
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return fmt.Errorf("finish npm inventory gzip stream: %w", err)
		}
	}
	if _, err := c.buffered.Peek(1); err != io.EOF {
		return errors.New("npm inventory archive has trailing compressed content or an incomplete source read")
	}
	if c.compressed.N != 1 || hex.EncodeToString(c.digest.Sum(nil)) != artifact.Digest().String() {
		return errors.New("npm inventory source bytes differ from their acquired subject")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	inventory, err := artifactnpm.NewArchiveInventory(artifact, c.entries, c.manifest)
	if err != nil {
		return err
	}
	c.inventory = inventory
	return nil
}
