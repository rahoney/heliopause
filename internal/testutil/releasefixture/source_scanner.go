package releasefixture

import (
	"archive/tar"
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
)

// ScannerWorker is an ELF header and one file-backed program segment used as
// test data. It is not executed.
func ScannerWorker(marker byte) []byte {
	const entry = 0x400078
	body := make([]byte, 121)
	copy(body, "\x7fELF\x02\x01\x01")
	order := binary.LittleEndian
	order.PutUint16(body[16:18], 2)
	order.PutUint16(body[18:20], 62)
	order.PutUint32(body[20:24], 1)
	order.PutUint64(body[24:32], entry)
	order.PutUint64(body[32:40], 64)
	order.PutUint16(body[52:54], 64)
	order.PutUint16(body[54:56], 56)
	order.PutUint16(body[56:58], 1)
	order.PutUint32(body[64:68], 1)
	order.PutUint32(body[68:72], 5)
	order.PutUint64(body[72:80], 120)
	order.PutUint64(body[80:88], entry)
	order.PutUint64(body[96:104], 1)
	order.PutUint64(body[104:112], 1)
	body[120] = marker
	return body
}

// ScannerArchive prepares a small Docker-save fixture for release tests.
func ScannerArchive(worker []byte) ([]byte, error) {
	layer, err := scannerFixtureTar([]scannerFixtureEntry{{"haa-source-scanner", 0555, worker}})
	if err != nil {
		return nil, err
	}
	layerSHA := fmt.Sprintf("%x", sha256.Sum256(layer))
	config := []byte(fmt.Sprintf(`{"architecture":"amd64","config":{"Entrypoint":["/haa-source-scanner"],"Env":["LANG=C","LC_ALL=C"],"User":"1000:1000","WorkingDir":"/"},"history":[{"created_by":"Heliopause source scanner"}],"os":"linux","rootfs":{"diff_ids":["sha256:%s"],"type":"layers"}}`, layerSHA))
	configName := fmt.Sprintf("%x.json", sha256.Sum256(config))
	layerName := layerSHA + "/layer.tar"
	manifest := []byte(fmt.Sprintf(`[{"Config":%q,"Layers":[%q],"RepoTags":null}]`, configName, layerName))
	return scannerFixtureTar([]scannerFixtureEntry{{configName, 0644, config}, {layerName, 0644, layer}, {"manifest.json", 0644, manifest}})
}

type scannerFixtureEntry struct {
	name string
	mode int64
	body []byte
}

func scannerFixtureTar(entries []scannerFixtureEntry) ([]byte, error) {
	var output bytes.Buffer
	writer := tar.NewWriter(&output)
	for _, entry := range entries {
		if err := writer.WriteHeader(&tar.Header{Name: entry.name, Mode: entry.mode, Size: int64(len(entry.body)), Typeflag: tar.TypeReg, Format: tar.FormatUSTAR}); err != nil {
			return nil, err
		}
		if _, err := writer.Write(entry.body); err != nil {
			return nil, err
		}
	}
	if err := writer.Close(); err != nil {
		return nil, err
	}
	return output.Bytes(), nil
}
