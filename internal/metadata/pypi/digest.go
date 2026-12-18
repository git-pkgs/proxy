package pypi

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/url"
	"path"
	"strings"

	"golang.org/x/net/html"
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

// SimpleFileSHA256 reads the archive or sidecar digest for a matching file URL.
func SimpleFileSHA256(body []byte, filename, target, pageURL string) string {
	var doc struct {
		Files []struct {
			Filename string
			URL      string
			Hashes   json.RawMessage
			Core     json.RawMessage `json:"core-metadata"`
			Dist     json.RawMessage `json:"dist-info-metadata"`
		}
	}
	base, err := url.Parse(pageURL)
	if err != nil || json.Unmarshal(body, &doc) != nil {
		return ""
	}
	archive := strings.TrimSuffix(filename, MetadataSuffix)
	for _, file := range doc.Files {
		if file.Filename != archive {
			continue
		}
		u, err := base.Parse(file.URL)
		if err != nil || file.URL == "" {
			continue
		}
		hashes := file.Hashes
		if filename != archive {
			u.Path += MetadataSuffix
			hashes = file.Core
			if len(hashes) == 0 {
				hashes = file.Dist
			}
		}
		// target carries a decoded path, so %2B in the page's URL matches +.
		if u.User != nil || u.RawQuery != "" || u.Scheme+"://"+u.Host+u.Path != target {
			continue
		}
		var digest struct{ SHA256 string }
		if json.Unmarshal(hashes, &digest) == nil && len(digest.SHA256) == sha256HexLen {
			if _, err := hex.DecodeString(digest.SHA256); err == nil {
				return strings.ToLower(digest.SHA256)
			}
		}
	}
	return ""
}

// SimpleHTMLFileSHA256 reads the archive or sidecar digest from a PEP 503 page
// for a file link that resolves to target, as SimpleFileSHA256 does for the
// JSON API. Archives take the digest from the link's #sha256= fragment and
// sidecars from data-core-metadata or data-dist-info-metadata, so an HTML-only
// upstream such as an Artifactory repository is still checked.
func SimpleHTMLFileSHA256(body []byte, filename, target, pageURL string) string {
	base, err := url.Parse(pageURL)
	if err != nil {
		return ""
	}
	archive := strings.TrimSuffix(filename, MetadataSuffix)
	z := html.NewTokenizer(bytes.NewReader(body))
	for {
		switch z.Next() {
		case html.ErrorToken:
			return ""
		case html.StartTagToken, html.SelfClosingTagToken:
		default:
			continue
		}
		tok := z.Token()
		if tok.Data != "a" {
			continue
		}
		var href, meta string
		for _, attr := range tok.Attr {
			switch attr.Key {
			case "href":
				href = attr.Val
			case "data-core-metadata", "data-dist-info-metadata":
				if meta == "" {
					meta = attr.Val
				}
			}
		}
		ref, err := url.Parse(href)
		if err != nil {
			continue
		}
		u := base.ResolveReference(ref)
		if u.User != nil || u.RawQuery != "" {
			continue
		}
		if path.Base(u.Path) != archive {
			continue
		}
		sidecar := filename != archive
		if sidecar {
			u.Path += MetadataSuffix
		}
		if u.Scheme+"://"+u.Host+u.Path != target {
			continue
		}
		sum := ""
		if sidecar {
			sum, _ = strings.CutPrefix(meta, "sha256=")
		} else {
			sum, _ = strings.CutPrefix(u.Fragment, "sha256=")
		}
		if _, err := hex.DecodeString(sum); err == nil && len(sum) == sha256HexLen {
			return strings.ToLower(sum)
		}
	}
}
