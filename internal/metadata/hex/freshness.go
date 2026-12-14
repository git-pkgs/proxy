package hex

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"
)

// FreshnessHeader is the response header in which a repository states until
// when a registry file is the current one.
const FreshnessHeader = "X-Hex-Freshness"

// PayloadHash returns the SHA-256 of the payload of a Signed message, which
// freshness entries sign.
func PayloadHash(payload []byte) [32]byte { return sha256.Sum256(payload) }

func freshnessMessage(expires int64, payloadHash [32]byte) []byte {
	b := binary.BigEndian.AppendUint64(nil, uint64(expires))
	return append(b, payloadHash[:]...)
}

// BuildFreshness returns the x-hex-freshness header value for a payload
// hash, with one entry for each signer.
func BuildFreshness(payloadHash [32]byte, expires time.Time, signers []*Signer) (string, error) {
	sigs, err := signAll(prefixFreshness, freshnessMessage(expires.Unix(), payloadHash), signers)
	if err != nil {
		return "", err
	}
	entries := make([]string, 0, len(sigs))
	for _, sig := range sigs {
		entries = append(entries, fmt.Sprintf("expires=%d; key=%s; sig=%s",
			expires.Unix(), hex.EncodeToString(sig.KeyID), base64.StdEncoding.EncodeToString(sig.Signature)))
	}
	return strings.Join(entries, ", "), nil
}

type freshnessEntry struct {
	expires int64
	sig     Signature
}

// parseFreshness reads the entries of an x-hex-freshness header, skipping
// those that don't parse. A header with more than maxSignatures entries has
// none.
func parseFreshness(header string) []freshnessEntry {
	parts := strings.Split(header, ",")
	if len(parts) > maxSignatures {
		return nil
	}
	var entries []freshnessEntry
	for _, part := range parts {
		if e, ok := parseFreshnessEntry(part); ok {
			entries = append(entries, e)
		}
	}
	return entries
}

func parseFreshnessEntry(entry string) (freshnessEntry, bool) {
	values := map[string]string{}
	seen := map[string]int{}
	for _, param := range strings.Split(entry, ";") {
		name, value, _ := strings.Cut(param, "=")
		name = strings.Trim(name, " \t")
		seen[name]++
		values[name] = strings.Trim(value, " \t")
	}
	for _, name := range []string{"expires", "key", "sig"} {
		if seen[name] != 1 {
			return freshnessEntry{}, false
		}
	}
	expires := values["expires"]
	if expires == "" || strings.Trim(expires, "0123456789") != "" {
		return freshnessEntry{}, false
	}
	n, err := strconv.ParseInt(expires, 10, 64)
	if err != nil {
		return freshnessEntry{}, false
	}
	key := values["key"]
	if len(key) != 64 || strings.ToLower(key) != key {
		return freshnessEntry{}, false
	}
	keyID, err := hex.DecodeString(key)
	if err != nil {
		return freshnessEntry{}, false
	}
	sig, err := base64.StdEncoding.Strict().DecodeString(values["sig"])
	if err != nil || base64.StdEncoding.EncodeToString(sig) != values["sig"] {
		return freshnessEntry{}, false
	}
	return freshnessEntry{expires: n, sig: Signature{KeyID: keyID, Signature: sig}}, true
}

// CheckFreshness checks an x-hex-freshness header, empty when the response
// had none, for a payload hash against the freshness keys of v, and returns
// the latest expiry of its valid entries. Without freshness keys the check
// is off and the zero time is returned.
func (v VerifiedKeys) CheckFreshness(header string, payloadHash [32]byte, now time.Time) (time.Time, error) {
	keys := usableKeys(v.Signing.FreshnessKeys, false)
	if len(v.Signing.FreshnessKeys) == 0 {
		return time.Time{}, nil
	}
	latest := int64(-1)
	for _, e := range parseFreshness(header) {
		if e.expires > now.Add(maxFreshnessValidity).Unix() {
			continue
		}
		if !signedBy(prefixFreshness, freshnessMessage(e.expires, payloadHash), []Signature{e.sig}, keys) {
			continue
		}
		latest = max(latest, e.expires)
	}
	switch {
	case latest < 0:
		return time.Time{}, ErrUntrustedFreshness
	case latest <= now.Unix():
		return time.Time{}, fmt.Errorf("%w at %s", ErrFreshnessExpired, time.Unix(latest, 0).UTC().Format(time.RFC3339))
	}
	return time.Unix(latest, 0), nil
}

// Gzip compresses b as the registry serves its files. The output depends on
// b only, so replicas serve the same bytes.
func Gzip(b []byte) ([]byte, error) {
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	if _, err := gw.Write(b); err != nil {
		return nil, err
	}
	if err := gw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// Gunzip decompresses a registry file, failing when it is larger than max
// bytes uncompressed.
func Gunzip(b []byte, max int64) ([]byte, error) {
	gr, err := gzip.NewReader(bytes.NewReader(b))
	if err != nil {
		return nil, err
	}
	out, err := io.ReadAll(io.LimitReader(gr, max+1))
	if err != nil {
		return nil, err
	}
	if int64(len(out)) > max {
		return nil, errors.New("registry file too large")
	}
	return out, gr.Close()
}
