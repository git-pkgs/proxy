package hex

import (
	"bytes"
	"errors"
	"fmt"
	"time"

	"google.golang.org/protobuf/encoding/protowire"
)

const (
	// maxSigningKeysValidity and maxIntermediateKeysValidity bound how far
	// ahead a key list can expire when a client checks it.
	maxSigningKeysValidity      = 60 * 24 * time.Hour
	maxIntermediateKeysValidity = 400 * 24 * time.Hour
	// maxFreshnessValidity bounds a freshness entry: a freshness key is
	// named by a signing key list, and none is valid for longer.
	maxFreshnessValidity = maxSigningKeysValidity
)

// Errors of the key list checks, as the specification names them.
var (
	ErrUntrustedKeyList     = errors.New("untrusted_key_list")
	ErrKeyListRollback      = errors.New("key_list_rollback")
	ErrKeyListConflict      = errors.New("key_list_conflict")
	ErrKeyListExpired       = errors.New("key_list_expired")
	ErrKeyListExpiryTooFar  = errors.New("key_list_expiry_too_far")
	ErrUntrustedSignature   = errors.New("untrusted_signature")
	ErrUntrustedFreshness   = errors.New("untrusted_freshness")
	ErrFreshnessExpired     = errors.New("freshness_expired")
	errKeyListNotDecodable  = fmt.Errorf("%w: key list can't be decoded", ErrUntrustedKeyList)
	errTooFewRootSignatures = fmt.Errorf("%w: not signed by enough trusted root keys", ErrUntrustedKeyList)
)

// IntermediateKeys is the payload of the keys/intermediate file.
type IntermediateKeys struct {
	Version               uint64
	ExpiresAt             int64
	IntermediateKeys      []Key
	RootKeys              []Key
	MinSigningKeysVersion uint64
}

// SigningKeys is the payload of the keys/signing file.
type SigningKeys struct {
	Version       uint64
	ExpiresAt     int64
	SigningKeys   []Key
	FreshnessKeys []Key
}

// Encode returns the IntermediateKeys message.
func (l IntermediateKeys) Encode() []byte {
	b := protowire.AppendTag(nil, fieldListVersion, protowire.VarintType)
	b = protowire.AppendVarint(b, l.Version)
	b = protowire.AppendTag(b, fieldListExpiresAt, protowire.VarintType)
	b = protowire.AppendVarint(b, uint64(l.ExpiresAt))
	for _, k := range l.IntermediateKeys {
		b = encodeKey(b, fieldListKeys, k)
	}
	for _, k := range l.RootKeys {
		b = encodeKey(b, fieldListOtherKeys, k)
	}
	if l.MinSigningKeysVersion != 0 {
		b = protowire.AppendTag(b, fieldListMinSigningKeysVersion, protowire.VarintType)
		b = protowire.AppendVarint(b, l.MinSigningKeysVersion)
	}
	return b
}

// Encode returns the SigningKeys message.
func (l SigningKeys) Encode() []byte {
	b := protowire.AppendTag(nil, fieldListVersion, protowire.VarintType)
	b = protowire.AppendVarint(b, l.Version)
	b = protowire.AppendTag(b, fieldListExpiresAt, protowire.VarintType)
	b = protowire.AppendVarint(b, uint64(l.ExpiresAt))
	for _, k := range l.SigningKeys {
		b = encodeKey(b, fieldListKeys, k)
	}
	for _, k := range l.FreshnessKeys {
		b = encodeKey(b, fieldListOtherKeys, k)
	}
	return b
}

func decodeIntermediateKeys(b []byte) (IntermediateKeys, error) {
	var l IntermediateKeys
	var haveVersion, haveExpiry bool
	err := eachField(b, func(num protowire.Number, typ protowire.Type, v []byte, n uint64) error {
		switch {
		case num == fieldListVersion && typ == protowire.VarintType:
			l.Version, haveVersion = n, true
		case num == fieldListExpiresAt && typ == protowire.VarintType:
			l.ExpiresAt, haveExpiry = int64(n), true
		case (num == fieldListKeys || num == fieldListOtherKeys) && typ == protowire.BytesType:
			k, err := decodeKey(v)
			if err != nil {
				return err
			}
			if num == fieldListKeys {
				l.IntermediateKeys = append(l.IntermediateKeys, k)
			} else {
				l.RootKeys = append(l.RootKeys, k)
			}
		case num == fieldListMinSigningKeysVersion && typ == protowire.VarintType:
			l.MinSigningKeysVersion = n
		}
		return nil
	})
	if err == nil && (!haveVersion || !haveExpiry) {
		err = errors.New("key list without version or expires_at")
	}
	return l, err
}

func decodeSigningKeys(b []byte) (SigningKeys, error) {
	var l SigningKeys
	var haveVersion, haveExpiry bool
	err := eachField(b, func(num protowire.Number, typ protowire.Type, v []byte, n uint64) error {
		switch {
		case num == fieldListVersion && typ == protowire.VarintType:
			l.Version, haveVersion = n, true
		case num == fieldListExpiresAt && typ == protowire.VarintType:
			l.ExpiresAt, haveExpiry = int64(n), true
		case (num == fieldListKeys || num == fieldListOtherKeys) && typ == protowire.BytesType:
			k, err := decodeKey(v)
			if err != nil {
				return err
			}
			if num == fieldListKeys {
				l.SigningKeys = append(l.SigningKeys, k)
			} else {
				l.FreshnessKeys = append(l.FreshnessKeys, k)
			}
		}
		return nil
	})
	if err == nil && (!haveVersion || !haveExpiry) {
		err = errors.New("key list without version or expires_at")
	}
	return l, err
}

// signedKeys is a decoded SignedKeys message.
type signedKeys struct {
	payload    []byte
	signatures []Signature
}

func decodeSignedKeys(b []byte) (signedKeys, error) {
	var s signedKeys
	havePayload := false
	err := eachField(b, func(num protowire.Number, typ protowire.Type, v []byte, _ uint64) error {
		switch {
		case num == fieldSignedKeysPayload && typ == protowire.BytesType:
			s.payload, havePayload = v, true
		case num == fieldSignedKeysSignatures && typ == protowire.BytesType:
			if len(s.signatures) == maxSignatures {
				return errors.New("too many signatures")
			}
			sig, err := decodeSignature(v)
			if err != nil {
				return err
			}
			s.signatures = append(s.signatures, sig)
		}
		return nil
	})
	if err == nil && !havePayload {
		err = errors.New("signed keys without payload")
	}
	return s, err
}

// encodeSignedKeys returns a gzipped SignedKeys message with payload and
// the signatures of signers.
func encodeSignedKeys(prefix string, payload []byte, signers []*Signer) ([]byte, error) {
	sigs, err := signAll(prefix, payload, signers)
	if err != nil {
		return nil, err
	}
	b := protowire.AppendTag(nil, fieldSignedKeysPayload, protowire.BytesType)
	b = protowire.AppendBytes(b, payload)
	for _, sig := range sigs {
		b = protowire.AppendTag(b, fieldSignedKeysSignatures, protowire.BytesType)
		b = protowire.AppendBytes(b, encodeSignature(sig))
	}
	return Gzip(b)
}

// KeyLists holds the files keys/intermediate and keys/signing as a
// repository serves them, gzipped.
type KeyLists struct {
	Intermediate []byte
	Signing      []byte
}

// Trust is what a client is configured with for a repository signed with
// root keys.
type Trust struct {
	RootKeys []Key
	// Threshold is how many different trusted root keys have to sign the
	// intermediate key list, at least 1.
	Threshold int
	// MinVersion is the lowest version of the intermediate key list
	// accepted.
	MinVersion uint64
}

// The root threshold and lowest intermediate key list version of hex.pm, as
// hex_core v0.22.0 configures them.
const (
	hexpmRootThreshold     = 2
	hexpmMinKeyListVersion = 3
)

// HexpmTrust returns the trust of the hexpm repository at repo.hex.pm.
func HexpmTrust() Trust {
	return Trust{RootKeys: hexpmRootKeys(), Threshold: hexpmRootThreshold, MinVersion: hexpmMinKeyListVersion}
}

type decodedIntermediate struct {
	signed signedKeys
	list   IntermediateKeys
}

type decodedSigning struct {
	signed signedKeys
	list   SigningKeys
}

func decodeIntermediateFile(file []byte) (decodedIntermediate, error) {
	signed, err := decodeKeyListFile(file)
	if err != nil {
		return decodedIntermediate{}, err
	}
	list, err := decodeIntermediateKeys(signed.payload)
	if err != nil {
		return decodedIntermediate{}, errKeyListNotDecodable
	}
	// A root key in another encoding wouldn't match the configured key that
	// its status is for.
	for _, k := range list.RootKeys {
		if k.Algorithm != KeyAlgorithmP256SHA256 && k.Algorithm != KeyAlgorithmP384SHA384 {
			continue
		}
		if algorithm, _, err := ParsePublicKey(k.PublicKey); err != nil || algorithm != k.Algorithm {
			return decodedIntermediate{}, errKeyListNotDecodable
		}
	}
	return decodedIntermediate{signed: signed, list: list}, nil
}

func decodeSigningFile(file []byte) (decodedSigning, error) {
	signed, err := decodeKeyListFile(file)
	if err != nil {
		return decodedSigning{}, err
	}
	list, err := decodeSigningKeys(signed.payload)
	if err != nil {
		return decodedSigning{}, errKeyListNotDecodable
	}
	return decodedSigning{signed: signed, list: list}, nil
}

// decodeKeyListFile reads a gzipped SignedKeys message, of at most
// MaxKeyListSize bytes uncompressed.
func decodeKeyListFile(file []byte) (signedKeys, error) {
	raw, err := Gunzip(file, MaxKeyListSize)
	if err != nil {
		return signedKeys{}, errKeyListNotDecodable
	}
	signed, err := decodeSignedKeys(raw)
	if err != nil {
		return signedKeys{}, errKeyListNotDecodable
	}
	return signed, nil
}

// VerifiedKeys are key lists that passed the checks of a key list update.
type VerifiedKeys struct {
	Files        KeyLists
	Intermediate IntermediateKeys
	Signing      SigningKeys
}

// UpdateKeyLists checks fetched key lists against trust and the lists the
// client stored before, which may be nil, as the key list update of the
// specification does, and returns them verified. A caller stores
// fetched.Files only when this succeeds.
func UpdateKeyLists(fetched KeyLists, stored *KeyLists, trust Trust, now time.Time) (VerifiedKeys, error) {
	if trust.Threshold < 1 {
		return VerifiedKeys{}, errors.New("root threshold below 1")
	}
	var storedIntermediate *decodedIntermediate
	var storedSigning *decodedSigning
	if stored != nil {
		if d, err := decodeIntermediateFile(stored.Intermediate); err == nil {
			storedIntermediate = &d
			if s, err := decodeSigningFile(stored.Signing); err == nil {
				storedSigning = &s
			}
		}
	}
	// Stored lists below MinVersion are outdated: their versions aren't
	// compared, but the root keys they revoke stay revoked.
	current := storedIntermediate != nil && storedIntermediate.list.Version >= trust.MinVersion

	intermediate, err := decodeIntermediateFile(fetched.Intermediate)
	if err != nil {
		return VerifiedKeys{}, err
	}
	var storedRoots []Key
	if storedIntermediate != nil {
		storedRoots = storedIntermediate.list.RootKeys
	}
	trusted := withoutRevoked(withoutRevoked(trust.RootKeys, storedRoots), intermediate.list.RootKeys)
	if signers(prefixIntermediateKeys, intermediate.signed.payload, intermediate.signed.signatures, trusted) < trust.Threshold {
		return VerifiedKeys{}, errTooFewRootSignatures
	}
	switch {
	case current:
		storedVersion := storedIntermediate.list.Version
		if intermediate.list.Version < storedVersion {
			return VerifiedKeys{}, ErrKeyListRollback
		}
		if intermediate.list.Version == storedVersion && !bytes.Equal(intermediate.signed.payload, storedIntermediate.signed.payload) {
			return VerifiedKeys{}, ErrKeyListConflict
		}
	case intermediate.list.Version < trust.MinVersion:
		return VerifiedKeys{}, ErrKeyListRollback
	}
	if !keepsRevokedRootKeys(trust.RootKeys, storedRoots, intermediate.list.RootKeys) {
		return VerifiedKeys{}, fmt.Errorf("%w: a revoked root key is no longer revoked", ErrUntrustedKeyList)
	}
	if err := checkExpiry(intermediate.list.ExpiresAt, now, maxIntermediateKeysValidity); err != nil {
		return VerifiedKeys{}, err
	}

	signing, err := decodeSigningFile(fetched.Signing)
	if err != nil {
		return VerifiedKeys{}, err
	}
	intermediateKeys := usableKeys(intermediate.list.IntermediateKeys, false)
	if !signedBy(prefixSigningKeys, signing.signed.payload, signing.signed.signatures, intermediateKeys) {
		return VerifiedKeys{}, fmt.Errorf("%w: signing key list not signed by an intermediate key", ErrUntrustedKeyList)
	}
	if signing.list.Version < intermediate.list.MinSigningKeysVersion {
		return VerifiedKeys{}, ErrKeyListRollback
	}
	// A stored signing key list counts only when a usable intermediate key
	// of the new intermediate key list signed it.
	if current && storedSigning != nil &&
		signedBy(prefixSigningKeys, storedSigning.signed.payload, storedSigning.signed.signatures, intermediateKeys) {
		if signing.list.Version < storedSigning.list.Version {
			return VerifiedKeys{}, ErrKeyListRollback
		}
		if signing.list.Version == storedSigning.list.Version && !bytes.Equal(signing.signed.payload, storedSigning.signed.payload) {
			return VerifiedKeys{}, ErrKeyListConflict
		}
	}
	if err := checkExpiry(signing.list.ExpiresAt, now, maxSigningKeysValidity); err != nil {
		return VerifiedKeys{}, err
	}
	return VerifiedKeys{Files: fetched, Intermediate: intermediate.list, Signing: signing.list}, nil
}

func checkExpiry(expiresAt int64, now time.Time, maxValidity time.Duration) error {
	if expiresAt <= now.Unix() {
		return fmt.Errorf("%w at %s", ErrKeyListExpired, time.Unix(expiresAt, 0).UTC().Format(time.RFC3339))
	}
	if expiresAt > now.Add(maxValidity).Unix() {
		return fmt.Errorf("%w: %s", ErrKeyListExpiryTooFar, time.Unix(expiresAt, 0).UTC().Format(time.RFC3339))
	}
	return nil
}

// Expired reports whether one of the lists has expired at now.
func (v VerifiedKeys) Expired(now time.Time) bool {
	return v.Intermediate.ExpiresAt <= now.Unix() || v.Signing.ExpiresAt <= now.Unix()
}

// withoutRevoked returns the keys of configured that list doesn't have with
// a status other than active or retiring.
func withoutRevoked(configured, list []Key) []Key {
	var revoked [][]byte
	for _, k := range list {
		if !k.usable(true) {
			revoked = append(revoked, k.PublicKey)
		}
	}
	out := make([]Key, 0, len(configured))
	for _, k := range configured {
		if !containsBytes(revoked, k.PublicKey) {
			out = append(out, k)
		}
	}
	return out
}

// keepsRevokedRootKeys reports whether list still has every configured root
// key that stored has as not usable with such a status.
func keepsRevokedRootKeys(configured, stored, list []Key) bool {
	revokedIn := func(keys []Key) [][]byte {
		var out [][]byte
		for _, k := range keys {
			if k.usable(true) {
				continue
			}
			for _, c := range configured {
				if bytes.Equal(c.PublicKey, k.PublicKey) {
					out = append(out, k.PublicKey)
					break
				}
			}
		}
		return out
	}
	now := revokedIn(list)
	for _, k := range revokedIn(stored) {
		if !containsBytes(now, k) {
			return false
		}
	}
	return true
}

func usableKeys(keys []Key, root bool) []Key {
	out := make([]Key, 0, len(keys))
	for _, k := range keys {
		if k.usable(root) {
			out = append(out, k)
		}
	}
	return out
}

// VerifyFile checks that a decompressed Signed message of resource is
// signed by a usable signing key of v, and returns it decoded.
func (v VerifiedKeys) VerifyFile(resource Resource, signed []byte, now time.Time) (SignedFile, error) {
	if v.Signing.ExpiresAt <= now.Unix() {
		return SignedFile{}, fmt.Errorf("%w: signing key list expired", ErrUntrustedSignature)
	}
	f, err := DecodeSigned(signed)
	if err != nil {
		return SignedFile{}, fmt.Errorf("%w: %v", ErrUntrustedSignature, err)
	}
	if !signedBy(resource.prefix(), f.Payload, f.Signatures, usableKeys(v.Signing.SigningKeys, false)) {
		return SignedFile{}, ErrUntrustedSignature
	}
	return f, nil
}
