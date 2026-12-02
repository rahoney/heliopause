package runtimeidentity

import (
	"archive/tar"
	"bytes"
	"crypto/sha256"
	"debug/elf"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
)

const (
	ReleaseBoundSourceScannerSchema = "helox.release-manifest/v3"
	SourceScannerWorkerMaxSize      = 16 << 20
	SourceScannerArchiveMaxSize     = SourceScannerWorkerMaxSize + (64 << 10)
	SourceScannerNoticeMaxSize      = 1 << 20
)

// SourceScannerImage describes the exact archive and its two supported Docker
// image identifiers. It is an identity measurement, not release attestation.
type SourceScannerImage struct {
	ArchiveSHA256  string
	ConfigSHA256   string
	ManifestSHA256 string
	LayerSHA256    string
}

func (i SourceScannerImage) Valid() bool {
	for _, digest := range [...]string{i.ArchiveSHA256, i.ConfigSHA256, i.ManifestSHA256, i.LayerSHA256} {
		if len(digest) != 64 {
			return false
		}
		for _, ch := range digest {
			if !(ch >= '0' && ch <= '9' || ch >= 'a' && ch <= 'f') {
				return false
			}
		}
	}
	return true
}

func LegacySourceScannerImage() SourceScannerImage {
	return SourceScannerImage{SourceScannerArchiveSHA256, SourceScannerConfigSHA256, SourceScannerManifestSHA256, SourceScannerLayerSHA256}
}

// ReadSourceScannerFile is the bounded reader for release build and bundle files. Installed reads go through the protected file owner.
func ReadSourceScannerFile(path string, limit int64) ([]byte, error) {
	if limit <= 0 || limit > SourceScannerArchiveMaxSize {
		return nil, errors.New("source scanner file limit is invalid")
	}
	before, err := os.Lstat(path)
	if err != nil || !before.Mode().IsRegular() || before.Size() <= 0 || before.Size() > limit {
		return nil, errors.New("source scanner build input must be a bounded regular file")
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	opened, err := file.Stat()
	if err != nil || !os.SameFile(before, opened) {
		return nil, errors.New("source scanner build input changed while opening")
	}
	body, err := io.ReadAll(io.LimitReader(file, limit+1))
	after, statErr := os.Lstat(path)
	if err != nil || statErr != nil || !os.SameFile(opened, after) || int64(len(body)) != before.Size() {
		return nil, errors.New("source scanner build input changed while reading")
	}
	return body, nil
}

// MeasureSourceScannerImage validates the single-worker Docker-save format
// emitted by build-image.py and measures the exact selected archive. Callers
// still require the established release-provenance and installed-owner checks.
func MeasureSourceScannerImage(body []byte, digest string, size int64) (SourceScannerImage, error) {
	if size <= 0 || size > SourceScannerArchiveMaxSize || int64(len(body)) != size || sourceScannerSHA256(body) != digest {
		return SourceScannerImage{}, errors.New("source scanner archive differs from its release record")
	}
	input := bytes.NewReader(body)
	archive := tar.NewReader(input)
	configName, config, err := readScannerTarMember(archive, 0644, 1024)
	if err != nil {
		return SourceScannerImage{}, err
	}
	layerName, layer, err := readScannerTarMember(archive, 0644, SourceScannerArchiveMaxSize)
	if err != nil {
		return SourceScannerImage{}, err
	}
	manifestName, manifest, err := readScannerTarMember(archive, 0644, 1024)
	if err != nil {
		return SourceScannerImage{}, err
	}
	if err := scannerTarEnd(body[len(body)-input.Len():], int64(len(manifest))); err != nil {
		return SourceScannerImage{}, err
	}
	configHash, layerHash := sourceScannerSHA256(config), sourceScannerSHA256(layer)
	if configName != configHash+".json" || layerName != layerHash+"/layer.tar" ||
		manifestName != "manifest.json" || string(manifest) != fmt.Sprintf(`[{"Config":%q,"Layers":[%q],"RepoTags":null}]`, configName, layerName) {
		return SourceScannerImage{}, errors.New("source scanner archive member identity is invalid")
	}
	if string(config) != fmt.Sprintf(`{"architecture":"amd64","config":{"Entrypoint":["/haa-source-scanner"],"Env":["LANG=C","LC_ALL=C"],"User":"1000:1000","WorkingDir":"/"},"history":[{"created_by":"Heliopause source scanner"}],"os":"linux","rootfs":{"diff_ids":["sha256:%s"],"type":"layers"}}`, layerHash) {
		return SourceScannerImage{}, errors.New("source scanner image config differs from its fixed execution contract")
	}
	layerInput := bytes.NewReader(layer)
	root := tar.NewReader(layerInput)
	worker, err := root.Next()
	if err != nil || !scannerTarMember(worker, 0555, SourceScannerWorkerMaxSize) || worker.Name != "haa-source-scanner" {
		return SourceScannerImage{}, errors.New("source scanner image must contain a single regular worker")
	}
	workerOffset := len(layer) - layerInput.Len()
	if int64(layerInput.Len()) < worker.Size {
		return SourceScannerImage{}, errors.New("source scanner image worker is truncated")
	}
	workerEnd := workerOffset + int(worker.Size)
	if err := validateScannerWorker(layer[workerOffset:workerEnd]); err != nil {
		return SourceScannerImage{}, err
	}
	if err := scannerTarEnd(layer[workerEnd:], worker.Size); err != nil {
		return SourceScannerImage{}, err
	}
	manifestHash := scannerDistributionManifestSHA256(configHash, len(config), layerHash, len(layer))
	return SourceScannerImage{digest, configHash, manifestHash, layerHash}, nil
}

func scannerTarMember(header *tar.Header, mode, limit int64) bool {
	return header.Format == tar.FormatUSTAR && header.Typeflag == tar.TypeReg &&
		header.Size > 0 && header.Size <= limit && header.Mode == mode &&
		header.Uid == 0 && header.Gid == 0 && header.Linkname == ""
}

func readScannerTarMember(archive *tar.Reader, mode, limit int64) (string, []byte, error) {
	header, err := archive.Next()
	if err != nil || !scannerTarMember(header, mode, limit) {
		return "", nil, errors.New("source scanner archive member is invalid")
	}
	body, err := io.ReadAll(io.LimitReader(archive, header.Size))
	if err != nil || int64(len(body)) != header.Size {
		return "", nil, errors.New("source scanner archive member is truncated")
	}
	return header.Name, body, nil
}

func scannerTarEnd(tail []byte, lastSize int64) error {
	// The remaining bytes must consist of member padding, both tar
	// terminators and optional zero padding from the archive writer.
	const block = 512
	memberPadding := int((block - lastSize%block) % block)
	if len(tail) < memberPadding+2*block || len(bytes.Trim(tail, "\x00")) != 0 {
		return errors.New("source scanner archive has unexpected trailing bytes or lacks tar terminators")
	}
	return nil
}

// Match build-image.py's static Linux/amd64 worker contract without opening
// executable code or using ELF section offsets supplied by the worker.
func validateScannerWorker(body []byte) error {
	invalid := errors.New("source scanner worker is not a static Linux amd64 executable")
	if len(body) < 64 || !bytes.Equal(body[:7], []byte("\x7fELF\x02\x01\x01")) {
		return invalid
	}
	order := binary.LittleEndian
	if kind := elf.Type(order.Uint16(body[16:18])); (kind != elf.ET_EXEC && kind != elf.ET_DYN) ||
		elf.Machine(order.Uint16(body[18:20])) != elf.EM_X86_64 || order.Uint32(body[20:24]) != 1 {
		return invalid
	}
	entry, offset := order.Uint64(body[24:32]), order.Uint64(body[32:40])
	width, count := order.Uint16(body[54:56]), uint64(order.Uint16(body[56:58]))
	size := uint64(len(body))
	if entry == 0 || offset < 64 || offset > size || width != 56 || count == 0 || count > 128 || count*56 > size-offset {
		return invalid
	}
	executableEntry := false
	for program := range count {
		header := body[offset+program*56:][:56]
		kind, flags := elf.ProgType(order.Uint32(header[:4])), elf.ProgFlag(order.Uint32(header[4:8]))
		position, address, length := order.Uint64(header[8:16]), order.Uint64(header[16:24]), order.Uint64(header[32:40])
		switch kind {
		case elf.PT_INTERP:
			return invalid
		case elf.PT_LOAD, elf.PT_DYNAMIC:
			if position > size || length > size-position {
				return invalid
			}
		}
		if kind == elf.PT_LOAD && flags&elf.PF_X != 0 && entry >= address && entry-address < length {
			executableEntry = true
		}
		if kind == elf.PT_DYNAMIC && !scannerDynamicTableIsStatic(body[position:position+length]) {
			return invalid
		}
	}
	if !executableEntry {
		return invalid
	}
	return nil
}

func scannerDynamicTableIsStatic(table []byte) bool {
	if len(table)%16 != 0 {
		return false
	}
	for offset := 0; offset < len(table); offset += 16 {
		switch elf.DynTag(binary.LittleEndian.Uint64(table[offset : offset+8])) {
		case elf.DT_NEEDED:
			return false
		case elf.DT_NULL:
			return true
		}
	}
	return false
}

func scannerDistributionManifestSHA256(config string, configSize int, layer string, layerSize int) string {
	// Docker's containerd store exposes this schema 2 descriptor for the
	// canonical uncompressed Docker-save layout.
	manifest := fmt.Sprintf(`{"schemaVersion":2,"mediaType":"application/vnd.docker.distribution.manifest.v2+json","config":{"mediaType":"application/vnd.docker.container.image.v1+json","digest":"sha256:%s","size":%d},"layers":[{"mediaType":"application/vnd.docker.image.rootfs.diff.tar","digest":"sha256:%s","size":%d}]}`, config, configSize, layer, layerSize)
	return sourceScannerSHA256([]byte(manifest))
}

func sourceScannerSHA256(body []byte) string {
	digest := sha256.Sum256(body)
	return hex.EncodeToString(digest[:])
}
