package hex

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"errors"
	"testing"
	"time"
)

func newTestSigner(t *testing.T, curve elliptic.Curve) *Signer {
	t.Helper()
	key, err := ecdsa.GenerateKey(curve, rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	s, err := NewSigner(key)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func active(s *Signer) IssuerKey { return IssuerKey{Key: s.Key(KeyActive), Signer: s} }

func revoked(s *Signer) IssuerKey { return IssuerKey{Key: s.Key(KeyRevoked), RevokedAt: testNow} }

type testRepo struct {
	root, intermediate, signing, freshness *Signer
}

func newTestRepo(t *testing.T) testRepo {
	return testRepo{
		root:         newTestSigner(t, elliptic.P384()),
		intermediate: newTestSigner(t, elliptic.P256()),
		signing:      newTestSigner(t, elliptic.P256()),
		freshness:    newTestSigner(t, elliptic.P384()),
	}
}

func (r testRepo) config() IssuerConfig {
	return IssuerConfig{
		RootKeys:         []IssuerKey{active(r.root)},
		IntermediateKeys: []IssuerKey{active(r.intermediate)},
		SigningKeys:      []IssuerKey{active(r.signing)},
		FreshnessKeys:    []IssuerKey{active(r.freshness)},
	}
}

func mustIssuer(t *testing.T, cfg IssuerConfig) *Issuer {
	t.Helper()
	iss, err := NewIssuer(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return iss
}

func mustLists(t *testing.T, iss *Issuer, now time.Time) KeyLists {
	t.Helper()
	lists, err := iss.KeyLists(now)
	if err != nil {
		t.Fatal(err)
	}
	return lists
}

var testNow = time.Date(2026, 12, 12, 15, 30, 0, 0, time.UTC)

func TestParsePublicKeyRoundTrip(t *testing.T) {
	for _, curve := range []elliptic.Curve{elliptic.P256(), elliptic.P384()} {
		s := newTestSigner(t, curve)
		algorithm, pub, err := ParsePublicKey(s.publicKey)
		if err != nil {
			t.Fatalf("%s: %v", curve.Params().Name, err)
		}
		if algorithm != s.algorithm || !pub.Equal(&s.key.PublicKey) {
			t.Fatalf("%s: parsed key differs", curve.Params().Name)
		}
	}
	if _, _, err := ParsePublicKey([]byte("not a key")); err == nil {
		t.Fatal("accepted garbage")
	}
	key, _ := ecdsa.GenerateKey(elliptic.P521(), rand.Reader)
	if _, err := NewSigner(key); err == nil {
		t.Fatal("accepted a P-521 key")
	}
}

func TestHexpmTrustParses(t *testing.T) {
	trust := HexpmTrust()
	if len(trust.RootKeys) != 3 || trust.Threshold != 2 || trust.MinVersion != 3 {
		t.Fatalf("trust = %+v", trust)
	}
	for _, k := range trust.RootKeys {
		if k.Algorithm != KeyAlgorithmP384SHA384 {
			t.Fatalf("algorithm = %d", k.Algorithm)
		}
	}
}

func TestIssuedRepositoryVerifies(t *testing.T) {
	repo := newTestRepo(t)
	iss := mustIssuer(t, repo.config())
	lists := mustLists(t, iss, testNow)

	v, err := UpdateKeyLists(lists, nil, iss.Trust(), testNow)
	if err != nil {
		t.Fatalf("UpdateKeyLists: %v", err)
	}

	payload := []byte("package payload")
	file, err := iss.SignFile(ResourcePackage, payload)
	if err != nil {
		t.Fatal(err)
	}
	signed, err := Gunzip(file, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	f, err := v.VerifyFile(ResourcePackage, signed, testNow)
	if err != nil {
		t.Fatalf("VerifyFile: %v", err)
	}
	if !bytes.Equal(f.Payload, payload) {
		t.Fatalf("payload = %q", f.Payload)
	}

	// The prefix ties a signature to its resource.
	if _, err := v.VerifyFile(ResourceVersions, signed, testNow); !errors.Is(err, ErrUntrustedSignature) {
		t.Fatalf("package verified as versions: %v", err)
	}

	header, err := iss.Freshness(PayloadHash(payload), testNow)
	if err != nil {
		t.Fatal(err)
	}
	expires, err := v.CheckFreshness(header, PayloadHash(payload), testNow)
	if err != nil {
		t.Fatalf("CheckFreshness: %v", err)
	}
	if want := time.Date(2026, 12, 13, 15, 0, 0, 0, time.UTC); !expires.Equal(want) {
		t.Fatalf("expires = %s, want %s", expires, want)
	}
	if _, err := v.CheckFreshness(header, PayloadHash([]byte("other")), testNow); !errors.Is(err, ErrUntrustedFreshness) {
		t.Fatalf("freshness for another payload: %v", err)
	}
	if _, err := v.CheckFreshness("", PayloadHash(payload), testNow); !errors.Is(err, ErrUntrustedFreshness) {
		t.Fatalf("missing header: %v", err)
	}
	if _, err := v.CheckFreshness(header, PayloadHash(payload), testNow.Add(25*time.Hour)); !errors.Is(err, ErrFreshnessExpired) {
		t.Fatalf("expired header: %v", err)
	}
}

func TestIssuerIsDeterministic(t *testing.T) {
	repo := newTestRepo(t)
	a := mustIssuer(t, repo.config())
	b := mustIssuer(t, repo.config())
	la, lb := mustLists(t, a, testNow), mustLists(t, b, testNow)
	if !bytes.Equal(la.Intermediate, lb.Intermediate) || !bytes.Equal(la.Signing, lb.Signing) {
		t.Fatal("two issuers with the same keys signed different key lists")
	}
	fa, _ := a.SignFile(ResourceNames, []byte("x"))
	fb, _ := b.SignFile(ResourceNames, []byte("x"))
	if !bytes.Equal(fa, fb) {
		t.Fatal("two issuers with the same keys signed different files")
	}
}

func TestTamperedFileIsRejected(t *testing.T) {
	repo := newTestRepo(t)
	iss := mustIssuer(t, repo.config())
	v, err := UpdateKeyLists(mustLists(t, iss, testNow), nil, iss.Trust(), testNow)
	if err != nil {
		t.Fatal(err)
	}
	file, _ := iss.SignFile(ResourcePackage, []byte("releases"))
	signed, _ := Gunzip(file, 1<<20)
	f, _ := DecodeSigned(signed)

	tampered := append([]byte(nil), f.Payload...)
	tampered[0] ^= 1
	var b []byte
	b = append(b, signed[:2]...) // tag and length of the payload
	b = append(b, tampered...)
	b = append(b, signed[2+len(f.Payload):]...)
	if _, err := v.VerifyFile(ResourcePackage, b, testNow); !errors.Is(err, ErrUntrustedSignature) {
		t.Fatalf("tampered payload: %v", err)
	}

	// A file signed by a key the signing key list doesn't have.
	other := newTestSigner(t, elliptic.P256())
	forged, _ := EncodeSigned(ResourcePackage, []byte("releases"), []*Signer{other})
	if _, err := v.VerifyFile(ResourcePackage, forged, testNow); !errors.Is(err, ErrUntrustedSignature) {
		t.Fatalf("forged file: %v", err)
	}
}

func TestKeyListsFromAnotherRootAreRejected(t *testing.T) {
	repo := newTestRepo(t)
	other := newTestRepo(t)
	lists := mustLists(t, mustIssuer(t, other.config()), testNow)
	trust := mustIssuer(t, repo.config()).Trust()
	if _, err := UpdateKeyLists(lists, nil, trust, testNow); !errors.Is(err, ErrUntrustedKeyList) {
		t.Fatalf("lists of another root: %v", err)
	}
}

func TestRootThreshold(t *testing.T) {
	repo := newTestRepo(t)
	second := newTestSigner(t, elliptic.P384())
	cfg := repo.config()
	trust := Trust{RootKeys: []Key{repo.root.Key(KeyActive), second.Key(KeyActive)}, Threshold: 2}

	lists := mustLists(t, mustIssuer(t, cfg), testNow)
	if _, err := UpdateKeyLists(lists, nil, trust, testNow); !errors.Is(err, ErrUntrustedKeyList) {
		t.Fatalf("one of two root signatures: %v", err)
	}
	cfg.RootKeys = append(cfg.RootKeys, active(second))
	lists = mustLists(t, mustIssuer(t, cfg), testNow)
	if _, err := UpdateKeyLists(lists, nil, trust, testNow); err != nil {
		t.Fatalf("two root signatures: %v", err)
	}
}

func TestKeyListVersionsGoUp(t *testing.T) {
	repo := newTestRepo(t)
	iss := mustIssuer(t, repo.config())
	first := mustLists(t, iss, testNow)
	later := testNow.Add(signingPeriod)
	second := mustLists(t, iss, later)
	if bytes.Equal(first.Signing, second.Signing) {
		t.Fatal("signing key list not signed again in the next period")
	}

	if _, err := UpdateKeyLists(second, &first, iss.Trust(), later); err != nil {
		t.Fatalf("newer list after older: %v", err)
	}
	if _, err := UpdateKeyLists(first, &second, iss.Trust(), later); !errors.Is(err, ErrKeyListRollback) {
		t.Fatalf("older list after newer: %v", err)
	}
	if _, err := UpdateKeyLists(first, &first, iss.Trust(), testNow); err != nil {
		t.Fatalf("same list again: %v", err)
	}
}

func TestChangedKeysNeedNewGeneration(t *testing.T) {
	repo := newTestRepo(t)
	stored := mustLists(t, mustIssuer(t, repo.config()), testNow)

	// A new signing key in the same period with the same generation is a
	// conflict for a client that stored the old list.
	cfg := repo.config()
	cfg.SigningKeys = append(cfg.SigningKeys, active(newTestSigner(t, elliptic.P256())))
	iss := mustIssuer(t, cfg)
	if _, err := UpdateKeyLists(mustLists(t, iss, testNow), &stored, iss.Trust(), testNow); !errors.Is(err, ErrKeyListConflict) {
		t.Fatalf("changed keys, same generation: %v", err)
	}
	cfg.Generation = 1
	iss = mustIssuer(t, cfg)
	if _, err := UpdateKeyLists(mustLists(t, iss, testNow), &stored, iss.Trust(), testNow); err != nil {
		t.Fatalf("changed keys, next generation: %v", err)
	}
}

func TestSigningKeyRotation(t *testing.T) {
	repo := newTestRepo(t)
	oldKey, newKey := repo.signing, newTestSigner(t, elliptic.P256())
	cfg := repo.config()
	stored := mustLists(t, mustIssuer(t, cfg), testNow)
	v, _ := UpdateKeyLists(stored, nil, mustIssuer(t, cfg).Trust(), testNow)
	oldFile, _ := mustIssuer(t, cfg).SignFile(ResourceNames, []byte("names"))
	oldSigned, _ := Gunzip(oldFile, 1<<20)

	// Step 1 and 2: both keys active, files signed with both.
	cfg.SigningKeys = []IssuerKey{active(oldKey), active(newKey)}
	cfg.Generation = 1
	iss := mustIssuer(t, cfg)
	both, err := UpdateKeyLists(mustLists(t, iss, testNow), &stored, iss.Trust(), testNow)
	if err != nil {
		t.Fatal(err)
	}
	file, _ := iss.SignFile(ResourceNames, []byte("names"))
	signed, _ := Gunzip(file, 1<<20)
	if f, _ := DecodeSigned(signed); len(f.Signatures) != 2 {
		t.Fatalf("signatures = %d, want 2", len(f.Signatures))
	}
	// A client with the old list accepts the new files.
	if _, err := v.VerifyFile(ResourceNames, signed, testNow); err != nil {
		t.Fatalf("old list, new file: %v", err)
	}

	// Step 3: the old key revoked.
	cfg.SigningKeys = []IssuerKey{revoked(oldKey), active(newKey)}
	cfg.Generation = 2
	iss = mustIssuer(t, cfg)
	revokedLists, err := UpdateKeyLists(mustLists(t, iss, testNow), &both.Files, iss.Trust(), testNow)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := revokedLists.VerifyFile(ResourceNames, oldSigned, testNow); !errors.Is(err, ErrUntrustedSignature) {
		t.Fatalf("file signed only by the revoked key: %v", err)
	}
	file, _ = iss.SignFile(ResourceNames, []byte("names"))
	signed, _ = Gunzip(file, 1<<20)
	if _, err := revokedLists.VerifyFile(ResourceNames, signed, testNow); err != nil {
		t.Fatalf("file of the new key: %v", err)
	}
}

func TestRevokedIntermediateKeySetsMinSigningVersion(t *testing.T) {
	repo := newTestRepo(t)
	second := newTestSigner(t, elliptic.P256())
	cfg := repo.config()
	cfg.IntermediateKeys = []IssuerKey{revoked(repo.intermediate), active(second)}
	iss := mustIssuer(t, cfg)
	v, err := UpdateKeyLists(mustLists(t, iss, testNow), nil, iss.Trust(), testNow)
	if err != nil {
		t.Fatal(err)
	}
	if v.Intermediate.MinSigningKeysVersion == 0 || v.Intermediate.MinSigningKeysVersion > v.Signing.Version {
		t.Fatalf("min_signing_keys_version = %d, signing version %d", v.Intermediate.MinSigningKeysVersion, v.Signing.Version)
	}

	// A signing key list the revoked intermediate key signs is rejected.
	old := mustLists(t, mustIssuer(t, repo.config()), testNow)
	forged := KeyLists{Intermediate: v.Files.Intermediate, Signing: old.Signing}
	if _, err := UpdateKeyLists(forged, nil, iss.Trust(), testNow); !errors.Is(err, ErrUntrustedKeyList) {
		t.Fatalf("list of the revoked intermediate key: %v", err)
	}
}

func TestRevokedRootKeyStaysRevoked(t *testing.T) {
	repo := newTestRepo(t)
	second := newTestSigner(t, elliptic.P384())
	trust := Trust{RootKeys: []Key{repo.root.Key(KeyActive), second.Key(KeyActive)}, Threshold: 1}

	cfg := repo.config()
	cfg.RootKeys = []IssuerKey{revoked(repo.root), active(second)}
	cfg.Generation = 1
	stored := mustLists(t, mustIssuer(t, cfg), testNow)
	if _, err := UpdateKeyLists(stored, nil, trust, testNow); err != nil {
		t.Fatal(err)
	}

	// A later list the revoked root key signs, without the revocation.
	forgedCfg := repo.config()
	forgedCfg.Generation = 2
	forged := mustLists(t, mustIssuer(t, forgedCfg), testNow)
	if _, err := UpdateKeyLists(forged, &stored, trust, testNow); !errors.Is(err, ErrUntrustedKeyList) {
		t.Fatalf("list of a revoked root key: %v", err)
	}
}

func TestKeyListExpiry(t *testing.T) {
	repo := newTestRepo(t)
	iss := mustIssuer(t, repo.config())
	lists := mustLists(t, iss, testNow)
	if _, err := UpdateKeyLists(lists, nil, iss.Trust(), testNow.Add(signingValidity)); !errors.Is(err, ErrKeyListExpired) {
		t.Fatalf("expired signing key list: %v", err)
	}
	v, _ := UpdateKeyLists(lists, nil, iss.Trust(), testNow)
	if !v.Expired(testNow.Add(signingValidity)) {
		t.Fatal("verified lists not expired after the signing key list's validity")
	}
	file, _ := iss.SignFile(ResourceNames, []byte("x"))
	signed, _ := Gunzip(file, 1<<20)
	if _, err := v.VerifyFile(ResourceNames, signed, testNow.Add(signingValidity)); !errors.Is(err, ErrUntrustedSignature) {
		t.Fatalf("file verified with an expired signing key list: %v", err)
	}
	// A list that expires too far ahead, as seen by a client whose clock is
	// behind.
	if _, err := UpdateKeyLists(lists, nil, iss.Trust(), testNow.Add(-maxSigningKeysValidity)); !errors.Is(err, ErrKeyListExpiryTooFar) {
		t.Fatalf("list expiring too far ahead: %v", err)
	}
}

func TestMinVersion(t *testing.T) {
	repo := newTestRepo(t)
	iss := mustIssuer(t, repo.config())
	trust := iss.Trust()
	trust.MinVersion = 1 << 62
	if _, err := UpdateKeyLists(mustLists(t, iss, testNow), nil, trust, testNow); !errors.Is(err, ErrKeyListRollback) {
		t.Fatalf("list below min version: %v", err)
	}
}

func TestWithoutFreshnessKeysTheCheckIsOff(t *testing.T) {
	repo := newTestRepo(t)
	cfg := repo.config()
	cfg.FreshnessKeys = nil
	iss := mustIssuer(t, cfg)
	v, err := UpdateKeyLists(mustLists(t, iss, testNow), nil, iss.Trust(), testNow)
	if err != nil {
		t.Fatal(err)
	}
	header, _ := iss.Freshness(PayloadHash([]byte("x")), testNow)
	if header != "" {
		t.Fatalf("header = %q", header)
	}
	if expires, err := v.CheckFreshness("", PayloadHash([]byte("x")), testNow); err != nil || !expires.IsZero() {
		t.Fatalf("CheckFreshness = %s, %v", expires, err)
	}
}

func TestParseFreshness(t *testing.T) {
	repo := newTestRepo(t)
	iss := mustIssuer(t, repo.config())
	v, _ := UpdateKeyLists(mustLists(t, iss, testNow), nil, iss.Trust(), testNow)
	hash := PayloadHash([]byte("x"))
	header, _ := iss.Freshness(hash, testNow)

	// Whitespace around separators and another entry that doesn't parse
	// are allowed.
	spaced := "junk=1, \t" + header
	if _, err := v.CheckFreshness(spaced, hash, testNow); err != nil {
		t.Fatalf("spaced header: %v", err)
	}
	for _, bad := range []string{
		header + "; expires=1", // a parameter twice
		"expires=+1; key=00; sig=AA==",
	} {
		if _, err := v.CheckFreshness(bad, hash, testNow); !errors.Is(err, ErrUntrustedFreshness) {
			t.Fatalf("%q: %v", bad, err)
		}
	}
	many := header
	for range maxSignatures {
		many += ", x=1"
	}
	if _, err := v.CheckFreshness(many, hash, testNow); !errors.Is(err, ErrUntrustedFreshness) {
		t.Fatalf("more than %d entries: %v", maxSignatures, err)
	}
}

func TestTooManySignatures(t *testing.T) {
	s := newTestSigner(t, elliptic.P256())
	signers := make([]*Signer, maxSignatures+1)
	for i := range signers {
		signers[i] = s
	}
	b, _ := EncodeSigned(ResourceNames, []byte("x"), signers)
	if _, err := DecodeSigned(b); err == nil {
		t.Fatal("decoded a message with too many signatures")
	}
}

// The floor is the signing key list published at the revocation, so a list
// published between the start of the intermediate period and the
// revocation, signed by an intermediate key that stays active, is rejected
// too. It stays put while later signing lists are published.
func TestMinSigningVersionIsTheListAtRevocation(t *testing.T) {
	repo := newTestRepo(t)
	second := newTestSigner(t, elliptic.P256())
	before := repo.config()
	before.IntermediateKeys = []IssuerKey{active(repo.intermediate), active(second)}
	earlier := testNow.Add(-2 * signingPeriod)
	old := mustLists(t, mustIssuer(t, before), earlier)

	after := repo.config()
	revokedKey := revoked(repo.intermediate)
	revokedKey.RevokedAt = testNow
	after.IntermediateKeys = []IssuerKey{revokedKey, active(second)}
	after.Generation = 1
	iss := mustIssuer(t, after)
	v, err := UpdateKeyLists(mustLists(t, iss, testNow), nil, iss.Trust(), testNow)
	if err != nil {
		t.Fatal(err)
	}
	if v.Intermediate.MinSigningKeysVersion != v.Signing.Version {
		t.Fatalf("min_signing_keys_version = %d, want the signing list published at the revocation, %d", v.Intermediate.MinSigningKeysVersion, v.Signing.Version)
	}
	forged := KeyLists{Intermediate: v.Files.Intermediate, Signing: old.Signing}
	if _, err := UpdateKeyLists(forged, nil, iss.Trust(), testNow); !errors.Is(err, ErrKeyListRollback) {
		t.Fatalf("earlier list of the intermediate key still active: %v", err)
	}

	later := testNow.Add(2 * signingPeriod)
	if periodIndex(later, intermediatePeriod) == periodIndex(testNow, intermediatePeriod) {
		next, err := iss.KeyLists(later)
		if err != nil {
			t.Fatal(err)
		}
		if string(next.Intermediate) != string(v.Files.Intermediate) {
			t.Fatal("intermediate key list changed within its period")
		}
	}

	missing := after
	missing.IntermediateKeys = []IssuerKey{{Key: repo.intermediate.Key(KeyRevoked)}, active(second)}
	if _, err := NewIssuer(missing); err == nil {
		t.Fatal("accepted a revoked intermediate key without its revocation time")
	}
}

func TestNewIssuerRejectsUnusableTiers(t *testing.T) {
	repo := newTestRepo(t)
	cfg := repo.config()
	cfg.FreshnessKeys = []IssuerKey{revoked(repo.freshness)}
	if _, err := NewIssuer(cfg); err == nil {
		t.Error("accepted freshness keys of which none signs")
	}
	cfg.FreshnessKeys = nil
	if _, err := NewIssuer(cfg); err != nil {
		t.Errorf("no freshness keys: %v", err)
	}

	cfg = repo.config()
	cfg.SigningKeys = nil
	for range maxSignatures + 1 {
		cfg.SigningKeys = append(cfg.SigningKeys, active(newTestSigner(t, elliptic.P256())))
	}
	if _, err := NewIssuer(cfg); err == nil {
		t.Error("accepted more usable signing keys than signatures clients read")
	}
	cfg.SigningKeys = cfg.SigningKeys[:maxSignatures]
	if _, err := NewIssuer(cfg); err != nil {
		t.Errorf("%d signing keys: %v", maxSignatures, err)
	}
}
