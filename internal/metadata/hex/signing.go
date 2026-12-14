package hex

import (
	"bytes"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/sha256"
	"crypto/sha512"
	"errors"
	"fmt"

	"google.golang.org/protobuf/encoding/protowire"
)

// Registry signing with root keys, as hexpm/specifications
// registry-signing-keys.md describes it: root keys sign the intermediate key
// list, intermediate keys sign the signing key list, and the signing keys it
// lists sign the registry files. Freshness keys, listed next to the signing
// keys, sign the x-hex-freshness response header.
//
// Every signature is over a prefix that names what is signed, followed by
// the payload.

// Field numbers of the messages in the specification's signed.proto.
const (
	fieldSignedPayload    protowire.Number = 1
	fieldSignedSignature  protowire.Number = 2
	fieldSignedSignatures protowire.Number = 3

	fieldSignatureKeyID protowire.Number = 1
	fieldSignatureValue protowire.Number = 2

	fieldSignedKeysPayload    protowire.Number = 1
	fieldSignedKeysSignatures protowire.Number = 2

	fieldKeyAlgorithm protowire.Number = 1
	fieldKeyPublicKey protowire.Number = 2
	fieldKeyStatus    protowire.Number = 3
	fieldKeyRetiresAt protowire.Number = 4

	// The key lists: IntermediateKeys has intermediate_keys and
	// root_keys, SigningKeys signing_keys and freshness_keys.
	fieldListVersion               protowire.Number = 1
	fieldListExpiresAt             protowire.Number = 2
	fieldListKeys                  protowire.Number = 3
	fieldListOtherKeys             protowire.Number = 4
	fieldListMinSigningKeysVersion protowire.Number = 5
)

// Resource is a kind of registry file, each signed with a prefix of its own.
type Resource string

// The registry files the proxy serves.
const (
	ResourceNames    Resource = "names"
	ResourceVersions Resource = "versions"
	ResourcePackage  Resource = "package"
)

func (r Resource) prefix() string { return "hex-registry-" + string(r) + "\n" }

const (
	prefixIntermediateKeys = "hex-registry-intermediate-keys\n"
	prefixSigningKeys      = "hex-registry-signing-keys\n"
	prefixFreshness        = "hex-registry-freshness\n"

	// maxSignatures is how many signature entries, or freshness header
	// entries, a client verifies. A message with more is signed by nothing.
	maxSignatures = 16
	// MaxKeyListSize is the largest uncompressed key list file a client
	// reads.
	MaxKeyListSize = 64 * 1024
)

// KeyAlgorithm is the algorithm of a key in a key list.
type KeyAlgorithm int32

// The key algorithms of the specification.
const (
	KeyAlgorithmUnspecified KeyAlgorithm = 0
	KeyAlgorithmP256SHA256  KeyAlgorithm = 1
	KeyAlgorithmP384SHA384  KeyAlgorithm = 2
)

// KeyStatus is the status of a key in a key list.
type KeyStatus int32

// The key statuses of the specification. A client treats an absent or
// unknown status as revoked.
const (
	KeyStatusUnspecified KeyStatus = 0
	KeyActive            KeyStatus = 1
	// KeyRetiring is for root keys only.
	KeyRetiring KeyStatus = 2
	KeyRevoked  KeyStatus = 3
)

// The DER-encoded SubjectPublicKeyInfo of a P-256 or P-384 key up to the
// coordinates of its uncompressed point, whose first byte, 0x04, ends it. A key is accepted in this encoding
// only, so that keys compare by their bytes.
var (
	p256SPKIPrefix = []byte{
		0x30, 0x59, 0x30, 0x13, 0x06, 0x07, 0x2A, 0x86, 0x48, 0xCE, 0x3D, 0x02, 0x01,
		0x06, 0x08, 0x2A, 0x86, 0x48, 0xCE, 0x3D, 0x03, 0x01, 0x07, 0x03, 0x42, 0x00, 0x04,
	}
	p384SPKIPrefix = []byte{
		0x30, 0x76, 0x30, 0x10, 0x06, 0x07, 0x2A, 0x86, 0x48, 0xCE, 0x3D, 0x02, 0x01,
		0x06, 0x05, 0x2B, 0x81, 0x04, 0x00, 0x22, 0x03, 0x62, 0x00, 0x04,
	}
)

// Key is a key in a key list, or a root key a client is configured with.
type Key struct {
	Algorithm KeyAlgorithm
	// PublicKey is the DER-encoded SubjectPublicKeyInfo.
	PublicKey []byte
	Status    KeyStatus
	// RetiresAt is the Unix time a retiring root key stops signing, 0 when
	// not set.
	RetiresAt int64
}

// KeyID returns the SHA-256 of a DER-encoded SubjectPublicKeyInfo, which
// names a key in signatures and freshness entries.
func KeyID(publicKey []byte) []byte {
	sum := sha256.Sum256(publicKey)
	return sum[:]
}

// usable reports whether a key verifies: an active key, or for root keys
// also a retiring one.
func (k Key) usable(root bool) bool {
	return k.Status == KeyActive || root && k.Status == KeyRetiring
}

// ecdsaKey returns the public key of k when its algorithm is one the proxy
// implements and its public key is a key of that algorithm in the accepted
// encoding.
func (k Key) ecdsaKey() (*ecdsa.PublicKey, bool) {
	algorithm, pub, err := ParsePublicKey(k.PublicKey)
	if err != nil || algorithm != k.Algorithm {
		return nil, false
	}
	return pub, true
}

// ParsePublicKey reads a DER-encoded SubjectPublicKeyInfo of a P-256 or
// P-384 key with a named curve and an uncompressed point, the only encoding
// the specification accepts, and returns its algorithm.
func ParsePublicKey(der []byte) (KeyAlgorithm, *ecdsa.PublicKey, error) {
	var (
		algorithm KeyAlgorithm
		curve     elliptic.Curve
		point     []byte
	)
	switch {
	case len(der) == len(p256SPKIPrefix)+64 && bytes.HasPrefix(der, p256SPKIPrefix):
		algorithm, curve = KeyAlgorithmP256SHA256, elliptic.P256()
		point = der[len(p256SPKIPrefix)-1:]
	case len(der) == len(p384SPKIPrefix)+96 && bytes.HasPrefix(der, p384SPKIPrefix):
		algorithm, curve = KeyAlgorithmP384SHA384, elliptic.P384()
		point = der[len(p384SPKIPrefix)-1:]
	default:
		return KeyAlgorithmUnspecified, nil, errors.New("not a P-256 or P-384 SubjectPublicKeyInfo with an uncompressed point")
	}
	pub, err := ecdsa.ParseUncompressedPublicKey(curve, point)
	if err != nil {
		return KeyAlgorithmUnspecified, nil, err
	}
	return algorithm, pub, nil
}

// MarshalPublicKey returns the DER-encoded SubjectPublicKeyInfo of a P-256
// or P-384 key in the encoding the specification accepts.
func MarshalPublicKey(pub *ecdsa.PublicKey) (KeyAlgorithm, []byte, error) {
	point, err := pub.Bytes()
	if err != nil {
		return KeyAlgorithmUnspecified, nil, err
	}
	switch pub.Curve {
	case elliptic.P256():
		return KeyAlgorithmP256SHA256, append(bytes.Clone(p256SPKIPrefix[:len(p256SPKIPrefix)-1]), point...), nil
	case elliptic.P384():
		return KeyAlgorithmP384SHA384, append(bytes.Clone(p384SPKIPrefix[:len(p384SPKIPrefix)-1]), point...), nil
	}
	return KeyAlgorithmUnspecified, nil, errors.New("only P-256 and P-384 keys can sign a Hex registry")
}

func digest(algorithm KeyAlgorithm, message []byte) ([]byte, crypto.Hash) {
	if algorithm == KeyAlgorithmP384SHA384 {
		sum := sha512.Sum384(message)
		return sum[:], crypto.SHA384
	}
	sum := sha256.Sum256(message)
	return sum[:], crypto.SHA256
}

// Signer signs registry files, key lists or freshness headers.
type Signer struct {
	key       *ecdsa.PrivateKey
	algorithm KeyAlgorithm
	publicKey []byte
	keyID     []byte
}

// NewSigner returns a Signer for a P-256 or P-384 private key.
func NewSigner(key *ecdsa.PrivateKey) (*Signer, error) {
	algorithm, publicKey, err := MarshalPublicKey(&key.PublicKey)
	if err != nil {
		return nil, err
	}
	return &Signer{key: key, algorithm: algorithm, publicKey: publicKey, keyID: KeyID(publicKey)}, nil
}

// Key returns the signer's public key with the given status.
func (s *Signer) Key(status KeyStatus) Key {
	return Key{Algorithm: s.algorithm, PublicKey: s.publicKey, Status: status}
}

// sign returns the signature of prefix || payload. The signature is
// deterministic (RFC 6979), so replicas sharing a key serve the same bytes.
func (s *Signer) sign(prefix string, payload []byte) (Signature, error) {
	sum, hash := digest(s.algorithm, append([]byte(prefix), payload...))
	sig, err := s.key.Sign(nil, sum, hash)
	if err != nil {
		return Signature{}, err
	}
	return Signature{KeyID: s.keyID, Signature: sig}, nil
}

func signAll(prefix string, payload []byte, signers []*Signer) ([]Signature, error) {
	sigs := make([]Signature, 0, len(signers))
	for _, s := range signers {
		sig, err := s.sign(prefix, payload)
		if err != nil {
			return nil, err
		}
		sigs = append(sigs, sig)
	}
	return sigs, nil
}

// Signature is a signature entry of a Signed or SignedKeys message.
type Signature struct {
	KeyID     []byte
	Signature []byte
}

// validFor reports whether s is a valid signature of message by key.
func (s Signature) validFor(message []byte, key Key) bool {
	pub, ok := key.ecdsaKey()
	if !ok || !bytes.Equal(s.KeyID, KeyID(key.PublicKey)) {
		return false
	}
	sum, _ := digest(key.Algorithm, message)
	return ecdsa.VerifyASN1(pub, sum, s.Signature)
}

// signedBy reports whether one of sigs is a valid signature of
// prefix || payload by one of keys. More than maxSignatures entries are
// signed by nothing.
func signedBy(prefix string, payload []byte, sigs []Signature, keys []Key) bool {
	return signers(prefix, payload, sigs, keys) > 0
}

// signers counts the different keys of keys with a valid signature among
// sigs.
func signers(prefix string, payload []byte, sigs []Signature, keys []Key) int {
	if len(sigs) > maxSignatures {
		return 0
	}
	message := append([]byte(prefix), payload...)
	var counted [][]byte
	for _, key := range keys {
		if containsBytes(counted, key.PublicKey) {
			continue
		}
		for _, sig := range sigs {
			if sig.validFor(message, key) {
				counted = append(counted, key.PublicKey)
				break
			}
		}
	}
	return len(counted)
}

func containsBytes(list [][]byte, b []byte) bool {
	for _, x := range list {
		if bytes.Equal(x, b) {
			return true
		}
	}
	return false
}

// SignedFile is a decoded Signed message.
type SignedFile struct {
	Payload []byte
	// Signature is the single-key RSA signature, which root key clients
	// don't read.
	Signature  []byte
	Signatures []Signature
}

// DecodeSigned reads a decompressed Signed message. A message with more
// than maxSignatures entries isn't decoded.
func DecodeSigned(b []byte) (SignedFile, error) {
	var f SignedFile
	havePayload := false
	err := eachField(b, func(num protowire.Number, typ protowire.Type, v []byte, _ uint64) error {
		switch {
		case num == fieldSignedPayload && typ == protowire.BytesType:
			f.Payload, havePayload = v, true
		case num == fieldSignedSignature && typ == protowire.BytesType:
			f.Signature = v
		case num == fieldSignedSignatures && typ == protowire.BytesType:
			if len(f.Signatures) == maxSignatures {
				return errors.New("too many signatures")
			}
			sig, err := decodeSignature(v)
			if err != nil {
				return err
			}
			f.Signatures = append(f.Signatures, sig)
		}
		return nil
	})
	if err == nil && !havePayload {
		err = errors.New("signed message without payload")
	}
	return f, err
}

// EncodeSigned returns a Signed message with payload and the signatures
// of the given signers, with the prefix of resource.
func EncodeSigned(resource Resource, payload []byte, signers []*Signer) ([]byte, error) {
	sigs, err := signAll(resource.prefix(), payload, signers)
	if err != nil {
		return nil, err
	}
	b := protowire.AppendTag(nil, fieldSignedPayload, protowire.BytesType)
	b = protowire.AppendBytes(b, payload)
	for _, sig := range sigs {
		b = protowire.AppendTag(b, fieldSignedSignatures, protowire.BytesType)
		b = protowire.AppendBytes(b, encodeSignature(sig))
	}
	return b, nil
}

func encodeSignature(s Signature) []byte {
	b := protowire.AppendTag(nil, fieldSignatureKeyID, protowire.BytesType)
	b = protowire.AppendBytes(b, s.KeyID)
	b = protowire.AppendTag(b, fieldSignatureValue, protowire.BytesType)
	return protowire.AppendBytes(b, s.Signature)
}

func decodeSignature(b []byte) (Signature, error) {
	var s Signature
	var haveID, haveSig bool
	err := eachField(b, func(num protowire.Number, typ protowire.Type, v []byte, _ uint64) error {
		switch {
		case num == fieldSignatureKeyID && typ == protowire.BytesType:
			s.KeyID, haveID = v, true
		case num == fieldSignatureValue && typ == protowire.BytesType:
			s.Signature, haveSig = v, true
		}
		return nil
	})
	if err == nil && (!haveID || !haveSig) {
		err = errors.New("signature without key_id or signature")
	}
	return s, err
}

func encodeKey(b []byte, num protowire.Number, k Key) []byte {
	var m []byte
	if k.Algorithm != KeyAlgorithmUnspecified {
		m = protowire.AppendTag(m, fieldKeyAlgorithm, protowire.VarintType)
		m = protowire.AppendVarint(m, uint64(k.Algorithm))
	}
	m = protowire.AppendTag(m, fieldKeyPublicKey, protowire.BytesType)
	m = protowire.AppendBytes(m, k.PublicKey)
	if k.Status != KeyStatusUnspecified {
		m = protowire.AppendTag(m, fieldKeyStatus, protowire.VarintType)
		m = protowire.AppendVarint(m, uint64(k.Status))
	}
	if k.RetiresAt != 0 {
		m = protowire.AppendTag(m, fieldKeyRetiresAt, protowire.VarintType)
		m = protowire.AppendVarint(m, uint64(k.RetiresAt))
	}
	b = protowire.AppendTag(b, num, protowire.BytesType)
	return protowire.AppendBytes(b, m)
}

func decodeKey(b []byte) (Key, error) {
	var k Key
	havePublicKey := false
	err := eachField(b, func(num protowire.Number, typ protowire.Type, v []byte, n uint64) error {
		switch {
		case num == fieldKeyAlgorithm && typ == protowire.VarintType:
			k.Algorithm = KeyAlgorithm(int32(n))
		case num == fieldKeyPublicKey && typ == protowire.BytesType:
			k.PublicKey, havePublicKey = v, true
		case num == fieldKeyStatus && typ == protowire.VarintType:
			k.Status = KeyStatus(int32(n))
		case num == fieldKeyRetiresAt && typ == protowire.VarintType:
			k.RetiresAt = int64(n)
		}
		return nil
	})
	if err == nil && !havePublicKey {
		err = errors.New("key without public_key")
	}
	return k, err
}

// eachField calls visit with each top-level field of a protobuf message:
// the bytes of a length-delimited field, the value of a varint.
func eachField(b []byte, visit func(num protowire.Number, typ protowire.Type, v []byte, n uint64) error) error {
	for len(b) > 0 {
		num, typ, n := protowire.ConsumeTag(b)
		if n < 0 {
			return protowire.ParseError(n)
		}
		b = b[n:]
		var (
			v    []byte
			x    uint64
			size int
		)
		switch typ {
		case protowire.BytesType:
			v, size = protowire.ConsumeBytes(b)
		case protowire.VarintType:
			x, size = protowire.ConsumeVarint(b)
		default:
			size = protowire.ConsumeFieldValue(num, typ, b)
		}
		if size < 0 {
			return fmt.Errorf("field %d: %w", num, protowire.ParseError(size))
		}
		b = b[size:]
		if err := visit(num, typ, v, x); err != nil {
			return err
		}
	}
	return nil
}
