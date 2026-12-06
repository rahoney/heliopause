package pypi

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"strings"
)

// PythonSourceInventory binds the set of regular .py members by archive path,
// size and SHA-256. It records archive membership, independent of install roles.
type PythonSourceInventory struct {
	MemberCount    int
	ManifestSHA256 string
}

type pythonSourceMember struct {
	path   string
	size   int64
	digest string
}

func isPythonSourceMember(name string) bool {
	return strings.HasSuffix(name, ".py")
}

// PythonSourceInventory uses the paths and hashes verified against wheel RECORD.
func (inspection WheelInspection) PythonSourceInventory() PythonSourceInventory {
	var members []pythonSourceMember
	for _, file := range inspection.Files {
		if isPythonSourceMember(file.Path) {
			members = append(members, pythonSourceMember{file.Path, file.Size, file.SHA256})
		}
	}
	return summarizePythonSourceMembers(members)
}

func summarizePythonSourceMembers(members []pythonSourceMember) PythonSourceInventory {
	slices.SortFunc(members, func(a, b pythonSourceMember) int {
		return cmp.Compare(a.path, b.path)
	})
	digest := sha256.New()
	_, _ = digest.Write([]byte("helox.python-source-members/v1\n"))
	for _, member := range members {
		// Quoting preserves the exact path bytes and escapes record separators.
		_, _ = fmt.Fprintf(digest, "%q\t%d\t%s\n", member.path, member.size, member.digest)
	}
	return PythonSourceInventory{MemberCount: len(members), ManifestSHA256: hex.EncodeToString(digest.Sum(nil))}
}
