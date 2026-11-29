package pypi

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
)

const sha256HexLen = 64

// fileDigest is one file entry of a JSON API document, down to its name and
// SHA-256.
type fileDigest struct {
	Filename string `json:"filename"`
	Digests  struct {
		SHA256 string `json:"sha256"`
	} `json:"digests"`
}

// fileDigests is the part of a JSON API document the files' digests are read
// from: every release's files, and the files of the release the document is
// for, which a version's document lists under urls alone.
type fileDigests struct {
	Releases map[string][]fileDigest `json:"releases"`
	URLs     []fileDigest            `json:"urls"`
}

// FileSHA256 returns the SHA-256 a JSON API document lists for the file
// named filename, as lowercase hex. It is empty when the document doesn't
// list the file or gives no usable SHA-256 for it.
func FileSHA256(body []byte, filename string) string {
	var metadata fileDigests
	// A value of another type than expected is skipped and the rest is
	// still decoded.
	var mismatch *json.UnmarshalTypeError
	if err := json.Unmarshal(body, &metadata); err != nil && !errors.As(err, &mismatch) {
		return ""
	}
	for _, files := range metadata.Releases {
		if sum, listed := listedSHA256(files, filename); listed {
			return sum
		}
	}
	sum, _ := listedSHA256(metadata.URLs, filename)
	return sum
}

func listedSHA256(files []fileDigest, filename string) (sum string, listed bool) {
	for _, file := range files {
		if file.Filename != filename {
			continue
		}
		sum = strings.ToLower(file.Digests.SHA256)
		if _, err := hex.DecodeString(sum); err != nil || len(sum) != sha256HexLen {
			return "", true
		}
		return sum, true
	}
	return "", false
}
