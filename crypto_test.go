package semcache

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type cryptoVectorFile struct {
	Version int                `json:"version"`
	Cases   []cryptoVectorCase `json:"cases"`
}

type cryptoVectorCase struct {
	Name          string `json:"name"`
	KeyBase64     string `json:"key_base64"`
	KeyIDHex      string `json:"key_id_hex"`
	CacheID       string `json:"cache_id"`
	BundleID      string `json:"bundle_id"`
	BundleVersion string `json:"bundle_version"`
	Question      string `json:"question"`
	Plaintext     string `json:"plaintext"`
	SaltHex       string `json:"salt_hex"`
	NonceHex      string `json:"nonce_hex"`
	DigestHex     string `json:"digest_hex"`
	PayloadBase64 string `json:"envelope_base64"`
}

func loadCryptoVectors(t *testing.T) cryptoVectorFile {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "crypto_v1.json"))
	if err != nil {
		t.Fatalf("read test vectors: %v", err)
	}
	var vf cryptoVectorFile
	if err := json.Unmarshal(raw, &vf); err != nil {
		t.Fatalf("unmarshal test vectors: %v", err)
	}
	if len(vf.Cases) != 5 {
		t.Fatalf("expected 5 crypto test vectors, got %d", len(vf.Cases))
	}
	return vf
}

func mustDecodeHex(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatalf("decode hex %q: %v", s, err)
	}
	return b
}

func TestShouldMatchAllVendoredCryptoVectorsByteForByte(t *testing.T) {
	vf := loadCryptoVectors(t)

	for _, tc := range vf.Cases {
		t.Run(tc.Name, func(t *testing.T) {
			kr, err := NewKeyringFromBase64(tc.KeyBase64)
			if err != nil {
				t.Fatalf("NewKeyringFromBase64: %v", err)
			}

			keyBytes, err := base64.StdEncoding.DecodeString(tc.KeyBase64)
			if err != nil {
				t.Fatalf("decode key_base64: %v", err)
			}
			derivedID, err := DeriveKeyID(keyBytes)
			if err != nil {
				t.Fatalf("DeriveKeyID: %v", err)
			}
			if got := hex.EncodeToString(derivedID); got != tc.KeyIDHex {
				t.Fatalf("DeriveKeyID = %s, want %s", got, tc.KeyIDHex)
			}
			if got := hex.EncodeToString(kr.CurrentKeyID()); got != tc.KeyIDHex {
				t.Fatalf("CurrentKeyID = %s, want %s", got, tc.KeyIDHex)
			}

			binding := AnswerBinding{
				CacheID:       tc.CacheID,
				BundleID:      tc.BundleID,
				BundleVersion: tc.BundleVersion,
				Question:      tc.Question,
			}
			salt := mustDecodeHex(t, tc.SaltHex)
			nonce := mustDecodeHex(t, tc.NonceHex)

			gotPayload, err := encryptAnswerWithRandom(kr, binding, tc.Plaintext, salt, nonce)
			if err != nil {
				t.Fatalf("encryptAnswerWithRandom: %v", err)
			}

			wantPayload, err := base64.StdEncoding.DecodeString(tc.PayloadBase64)
			if err != nil {
				t.Fatalf("decode expected base64 payload: %v", err)
			}
			if !bytes.Equal(gotPayload, wantPayload) {
				t.Fatalf("encrypted payload mismatch:\ngot:  %s\nwant: %s",
					base64.StdEncoding.EncodeToString(gotPayload),
					tc.PayloadBase64,
				)
			}

			digestStart := 1 + KeyIDSize + saltSize + nonceSize
			gotDigestHex := hex.EncodeToString(gotPayload[digestStart : digestStart+digestSize])
			if gotDigestHex != tc.DigestHex {
				t.Fatalf("digest = %s, want %s", gotDigestHex, tc.DigestHex)
			}

			decrypted, err := DecryptAnswer(kr, binding, wantPayload)
			if err != nil {
				t.Fatalf("DecryptAnswer: %v", err)
			}
			if decrypted != tc.Plaintext {
				t.Fatalf("DecryptAnswer = %q, want %q", decrypted, tc.Plaintext)
			}
		})
	}
}

func TestShouldRoundTripRandomEncryptionAndSupportKeyRotation(t *testing.T) {
	oldKey, err := GenerateKey()
	if err != nil {
		t.Fatalf("GenerateKey(old): %v", err)
	}
	newKey, err := GenerateKey()
	if err != nil {
		t.Fatalf("GenerateKey(new): %v", err)
	}
	if len(oldKey) != KeySize || len(newKey) != KeySize {
		t.Fatalf("unexpected key sizes: %d, %d", len(oldKey), len(newKey))
	}
	if bytes.Equal(oldKey, newKey) {
		t.Fatal("two generated keys must not be equal")
	}

	b64Key, err := GenerateKeyBase64()
	if err != nil {
		t.Fatalf("GenerateKeyBase64: %v", err)
	}
	if _, err := NewKeyringFromBase64(b64Key); err != nil {
		t.Fatalf("NewKeyringFromBase64(GenerateKeyBase64): %v", err)
	}

	oldRing, err := NewKeyring(oldKey)
	if err != nil {
		t.Fatalf("NewKeyring(old): %v", err)
	}
	rotatedRing, err := NewKeyring(newKey, oldKey)
	if err != nil {
		t.Fatalf("NewKeyring(rotated): %v", err)
	}

	// Mutating caller slices after NewKeyring must not affect stored keys.
	oldKey[0] ^= 0xff
	newKey[0] ^= 0xff

	binding := AnswerBinding{
		CacheID:       "01960000-0000-7000-8000-000000000001",
		BundleID:      "docs/q1-2026.pdf",
		BundleVersion: "v1",
		Question:      "What was Q1 revenue?",
	}

	p1, err := EncryptAnswer(oldRing, binding, "$42.5M GAAP")
	if err != nil {
		t.Fatalf("EncryptAnswer(old): %v", err)
	}
	p2, err := EncryptAnswer(oldRing, binding, "$42.5M GAAP")
	if err != nil {
		t.Fatalf("EncryptAnswer(old #2): %v", err)
	}
	if bytes.Equal(p1, p2) {
		t.Fatal("random encryption must produce distinct ciphertexts")
	}

	// Rotated ring decrypts payload encrypted under previous key.
	gotOld, err := DecryptAnswer(rotatedRing, binding, p1)
	if err != nil {
		t.Fatalf("DecryptAnswer(old payload with rotated ring): %v", err)
	}
	if gotOld != "$42.5M GAAP" {
		t.Fatalf("got %q, want %q", gotOld, "$42.5M GAAP")
	}

	// Rotated ring encrypts with new active key ID.
	pNew, err := EncryptAnswer(rotatedRing, binding, "$45.0M GAAP")
	if err != nil {
		t.Fatalf("EncryptAnswer(rotated): %v", err)
	}
	if !bytes.Equal(pNew[1:1+KeyIDSize], rotatedRing.CurrentKeyID()) {
		t.Fatal("rotated ring must encrypt with active key ID")
	}
	gotNew, err := DecryptAnswer(rotatedRing, binding, pNew)
	if err != nil {
		t.Fatalf("DecryptAnswer(new payload): %v", err)
	}
	if gotNew != "$45.0M GAAP" {
		t.Fatalf("got %q, want %q", gotNew, "$45.0M GAAP")
	}

	// Old ring without newKey must fail to decrypt pNew.
	if _, err := DecryptAnswer(oldRing, binding, pNew); err == nil {
		t.Fatal("expected old ring to reject payload encrypted with unknown key")
	}
}

func TestShouldRejectWrongBindingAndTamperedPayloads(t *testing.T) {
	vf := loadCryptoVectors(t)
	tc := vf.Cases[0]
	kr, err := NewKeyringFromBase64(tc.KeyBase64)
	if err != nil {
		t.Fatalf("NewKeyringFromBase64: %v", err)
	}
	payload, err := base64.StdEncoding.DecodeString(tc.PayloadBase64)
	if err != nil {
		t.Fatalf("decode payload: %v", err)
	}
	baseBinding := AnswerBinding{
		CacheID:       tc.CacheID,
		BundleID:      tc.BundleID,
		BundleVersion: tc.BundleVersion,
		Question:      tc.Question,
	}

	wrongBindings := []struct {
		name    string
		binding AnswerBinding
	}{
		{"wrong_cache_id", AnswerBinding{"01960000-0000-7000-8000-000000000099", tc.BundleID, tc.BundleVersion, tc.Question}},
		{"wrong_bundle_id", AnswerBinding{tc.CacheID, "docs/other.pdf", tc.BundleVersion, tc.Question}},
		{"wrong_bundle_version", AnswerBinding{tc.CacheID, tc.BundleID, "sha256:bbb222", tc.Question}},
		{"wrong_question", AnswerBinding{tc.CacheID, tc.BundleID, tc.BundleVersion, "What was Q2 revenue?"}},
		{"invalid_uuid", AnswerBinding{"not-a-uuid", tc.BundleID, tc.BundleVersion, tc.Question}},
	}
	for _, wb := range wrongBindings {
		t.Run(wb.name, func(t *testing.T) {
			if _, err := DecryptAnswer(kr, wb.binding, payload); err == nil {
				t.Fatalf("expected error for %s", wb.name)
			}
		})
	}

	// Tamper every section of the wire payload: version, key_id, salt, nonce, digest, ciphertext, tag.
	tamperIndices := []struct {
		name string
		idx  int
	}{
		{"version", 0},
		{"key_id", 1},
		{"salt", 1 + KeyIDSize},
		{"nonce", 1 + KeyIDSize + saltSize},
		{"digest", 1 + KeyIDSize + saltSize + nonceSize},
		{"ciphertext", headerSize},
		{"tag", len(payload) - 1},
	}
	for _, ti := range tamperIndices {
		t.Run("tamper_"+ti.name, func(t *testing.T) {
			mut := append([]byte(nil), payload...)
			mut[ti.idx] ^= 0x01
			if _, err := DecryptAnswer(kr, baseBinding, mut); err == nil {
				t.Fatalf("expected error when tampering %s at index %d", ti.name, ti.idx)
			}
		})
	}

	t.Run("truncated_payload", func(t *testing.T) {
		if _, err := DecryptAnswer(kr, baseBinding, payload[:minPayloadSize-1]); err == nil {
			t.Fatal("expected error for truncated payload")
		}
	})

	t.Run("nil_keyring", func(t *testing.T) {
		if _, err := EncryptAnswer(nil, baseBinding, "hello"); err == nil {
			t.Fatal("expected error for nil keyring on encrypt")
		}
		if _, err := DecryptAnswer(nil, baseBinding, payload); err == nil {
			t.Fatal("expected error for nil keyring on decrypt")
		}
	})

	t.Run("invalid_utf8_plaintext", func(t *testing.T) {
		// Construct a valid GCM+digest payload whose plaintext is invalid UTF-8.
		keyBytes, _ := base64.StdEncoding.DecodeString(tc.KeyBase64)
		cacheUUID, _ := parseUUIDBytes(tc.CacheID)
		salt := bytes.Repeat([]byte{0x11}, saltSize)
		nonce := bytes.Repeat([]byte{0x22}, nonceSize)
		badUTF8 := []byte{0xff, 0xfe, 0xfd}

		encKey, err := hkdf.Key(sha256.New, keyBytes, salt, answerKeyInfo, KeySize)
		if err != nil {
			t.Fatalf("hkdf: %v", err)
		}
		digest, err := computeAnswerDigest(keyBytes, cacheUUID, badUTF8)
		if err != nil {
			t.Fatalf("digest: %v", err)
		}
		aad, err := buildAnswerAAD(payloadVersion, kr.currentID, cacheUUID, baseBinding, digest)
		if err != nil {
			t.Fatalf("aad: %v", err)
		}
		block, _ := aes.NewCipher(encKey)
		gcm, _ := cipher.NewGCM(block)
		ct := gcm.Seal(nil, nonce, badUTF8, aad)
		var forged []byte
		forged = append(forged, payloadVersion)
		forged = append(forged, kr.currentID[:]...)
		forged = append(forged, salt...)
		forged = append(forged, nonce...)
		forged = append(forged, digest...)
		forged = append(forged, ct...)

		if _, err := DecryptAnswer(kr, baseBinding, forged); err == nil {
			t.Fatal("expected error for invalid UTF-8 decrypted bytes")
		}
	})
}

func TestShouldValidateKeyringAndDeriveKeyIDInputs(t *testing.T) {
	if _, err := DeriveKeyID([]byte("short")); err == nil {
		t.Fatal("expected error for short key in DeriveKeyID")
	}
	if _, err := NewKeyring([]byte("short")); err == nil {
		t.Fatal("expected error for short current key")
	}
	goodKey := bytes.Repeat([]byte{0x42}, KeySize)
	if _, err := NewKeyring(goodKey, []byte("short")); err == nil {
		t.Fatal("expected error for short previous key")
	}
	if _, err := NewKeyringFromBase64("!!!not-base64!!!"); err == nil {
		t.Fatal("expected error for invalid base64 current key")
	}
	if _, err := NewKeyringFromBase64(base64.StdEncoding.EncodeToString([]byte("short"))); err == nil {
		t.Fatal("expected error for decoded key shorter than 32 bytes")
	}
	if _, err := NewKeyringFromBase64(base64.StdEncoding.EncodeToString(goodKey), "bad"); err == nil {
		t.Fatal("expected error for invalid base64 previous key")
	}
}

func TestShouldComputeDeterministicOrderIndependentBundleVersion(t *testing.T) {
	partsBA := []BundlePart{
		{Name: "b.txt", Content: []byte("beta")},
		{Name: "a.txt", Content: []byte("alpha")},
	}
	partsAB := []BundlePart{
		{Name: "a.txt", Content: []byte("alpha")},
		{Name: "b.txt", Content: []byte("beta")},
	}

	gotBA := BundleVersion(partsBA)
	gotAB := BundleVersion(partsAB)

	if gotBA != gotAB {
		t.Fatalf("BundleVersion must be order-independent: BA=%s, AB=%s", gotBA, gotAB)
	}
	if !strings.HasPrefix(gotBA, "sha256:") || len(gotBA) != len("sha256:")+64 {
		t.Fatalf("unexpected BundleVersion format: %q", gotBA)
	}
	// Caller slice must not be mutated.
	if partsBA[0].Name != "b.txt" || partsBA[1].Name != "a.txt" {
		t.Fatalf("BundleVersion mutated caller input slice: %+v", partsBA)
	}

	// Independently verify exact wire hash formula.
	wantHash := sha256.New()
	wantHash.Write([]byte("semcache.bundle_version.v1\x00"))
	wantHash.Write([]byte{0, 0, 0, 0, 0, 0, 0, 5})
	wantHash.Write([]byte("a.txt"))
	wantHash.Write([]byte{0, 0, 0, 0, 0, 0, 0, 5})
	wantHash.Write([]byte("alpha"))
	wantHash.Write([]byte{0, 0, 0, 0, 0, 0, 0, 5})
	wantHash.Write([]byte("b.txt"))
	wantHash.Write([]byte{0, 0, 0, 0, 0, 0, 0, 4})
	wantHash.Write([]byte("beta"))
	want := "sha256:" + hex.EncodeToString(wantHash.Sum(nil))
	if gotBA != want {
		t.Fatalf("BundleVersion = %s, want %s", gotBA, want)
	}

	// Changing content or name must change the hash.
	changed := BundleVersion([]BundlePart{
		{Name: "a.txt", Content: []byte("alpha!")},
		{Name: "b.txt", Content: []byte("beta")},
	})
	if changed == gotBA {
		t.Fatal("BundleVersion must change when part content changes")
	}

	// Duplicate names with different content must also be order-independent.
	dup1 := BundleVersion([]BundlePart{
		{Name: "same.txt", Content: []byte("second")},
		{Name: "same.txt", Content: []byte("first")},
	})
	dup2 := BundleVersion([]BundlePart{
		{Name: "same.txt", Content: []byte("first")},
		{Name: "same.txt", Content: []byte("second")},
	})
	if dup1 != dup2 {
		t.Fatalf("BundleVersion with duplicate names must be order-independent: %s vs %s", dup1, dup2)
	}

	t.Logf("Cross-SDK BundleVersion([b.txt:beta, a.txt:alpha]) = %s", gotBA)
}

func TestShouldComputeDeterministicOrderIndependentBundleVersionFromManifest(t *testing.T) {
	docA := DocumentManifestEntry{
		DocID:     "refund-doc",
		Filename:  "refunds.pdf",
		Hash:      "sha256:aaa111",
		SizeBytes: 2048,
	}
	docB := DocumentManifestEntry{
		Filename:  "addendum.pdf",
		Hash:      "sha256:bbb222",
		SizeBytes: 512,
	}

	inputAB := []DocumentManifestEntry{docA, docB}
	inputBA := []DocumentManifestEntry{docB, docA}

	vAB, err := BundleVersionFromManifest(inputAB)
	if err != nil {
		t.Fatalf("BundleVersionFromManifest(AB): %v", err)
	}
	vBA, err := BundleVersionFromManifest(inputBA)
	if err != nil {
		t.Fatalf("BundleVersionFromManifest(BA): %v", err)
	}
	if vAB != vBA {
		t.Fatalf("BundleVersionFromManifest must be order-independent: AB=%s, BA=%s", vAB, vBA)
	}
	if !strings.HasPrefix(vAB, "sha256:") || len(vAB) != len("sha256:")+64 {
		t.Fatalf("unexpected BundleVersionFromManifest format: %q", vAB)
	}
	// Caller slice must not be mutated.
	if inputBA[0].Filename != "addendum.pdf" || inputBA[1].DocID != "refund-doc" {
		t.Fatalf("BundleVersionFromManifest mutated caller slice: %+v", inputBA)
	}

	// Independently verify exact cross-SDK SHA-256 wire formula.
	wantHash := sha256.New()
	wantHash.Write([]byte("semcache.bundle_manifest_version.v1\x00"))
	for _, pair := range [][2]string{
		{"addendum.pdf", "sha256:bbb222"},
		{"refund-doc", "sha256:aaa111"},
	} {
		var lenBuf [8]byte
		lenBuf[7] = byte(len(pair[0]))
		wantHash.Write(lenBuf[:])
		wantHash.Write([]byte(pair[0]))
		lenBuf[7] = byte(len(pair[1]))
		wantHash.Write(lenBuf[:])
		wantHash.Write([]byte(pair[1]))
	}
	want := "sha256:" + hex.EncodeToString(wantHash.Sum(nil))
	if vAB != want {
		t.Fatalf("BundleVersionFromManifest = %s, want %s", vAB, want)
	}

	// Whitespace-only DocID falls back to trimmed Filename; Hash is trimmed.
	trimmed, err := BundleVersionFromManifest([]DocumentManifestEntry{
		{DocID: "   ", Filename: "  addendum.pdf  ", Hash: "  sha256:bbb222  ", SizeBytes: 512},
		{DocID: "  refund-doc  ", Filename: "ignored.pdf", Hash: " sha256:aaa111 ", SizeBytes: 2048},
	})
	if err != nil {
		t.Fatalf("BundleVersionFromManifest(trimmed): %v", err)
	}
	if trimmed != vAB {
		t.Fatalf("trimmed manifest hash %s != %s", trimmed, vAB)
	}

	// Changing a document hash changes the version fingerprint.
	changed, err := BundleVersionFromManifest([]DocumentManifestEntry{
		docA,
		{Filename: "addendum.pdf", Hash: "sha256:ccc333", SizeBytes: 512},
	})
	if err != nil {
		t.Fatalf("BundleVersionFromManifest(changed): %v", err)
	}
	if changed == vAB {
		t.Fatal("BundleVersionFromManifest must change when a document hash changes")
	}

	// Duplicate keys with different hashes must sort deterministically by hash.
	dup1, err := BundleVersionFromManifest([]DocumentManifestEntry{
		{DocID: "same", Filename: "f", Hash: "sha256:222"},
		{DocID: "same", Filename: "f", Hash: "sha256:111"},
	})
	if err != nil {
		t.Fatalf("dup1: %v", err)
	}
	dup2, err := BundleVersionFromManifest([]DocumentManifestEntry{
		{DocID: "same", Filename: "f", Hash: "sha256:111"},
		{DocID: "same", Filename: "f", Hash: "sha256:222"},
	})
	if err != nil {
		t.Fatalf("dup2: %v", err)
	}
	if dup1 != dup2 {
		t.Fatalf("duplicate keys must be order-independent: %s vs %s", dup1, dup2)
	}

	// Multibyte UTF-8 keys and hashes work deterministically.
	utf8A, err := BundleVersionFromManifest([]DocumentManifestEntry{
		{DocID: "合同/café", Filename: "a.pdf", Hash: "sha256:αβ"},
		{Filename: "policy.pdf", Hash: "sha256:00"},
	})
	if err != nil {
		t.Fatalf("utf8A: %v", err)
	}
	utf8B, err := BundleVersionFromManifest([]DocumentManifestEntry{
		{Filename: "policy.pdf", Hash: "sha256:00"},
		{DocID: "合同/café", Filename: "a.pdf", Hash: "sha256:αβ"},
	})
	if err != nil {
		t.Fatalf("utf8B: %v", err)
	}
	if utf8A != utf8B {
		t.Fatalf("multibyte UTF-8 manifest hash must be order-independent: %s vs %s", utf8A, utf8B)
	}

	// Empty manifest slice hashes prefix deterministically (matches Rust/TS/Python).
	emptyVer, err := BundleVersionFromManifest(nil)
	if err != nil {
		t.Fatalf("empty manifest: %v", err)
	}
	emptyWantHash := sha256.Sum256([]byte("semcache.bundle_manifest_version.v1\x00"))
	if emptyVer != "sha256:"+hex.EncodeToString(emptyWantHash[:]) {
		t.Fatalf("empty manifest hash = %s", emptyVer)
	}

	// Cross-SDK canonical ASCII-only whitespace trimming vector (preserves U+FEFF, U+0085, U+001F).
	canonVer, err := BundleVersionFromManifest([]DocumentManifestEntry{
		{Filename: " \t\ufeffa.pdf\u0085\r\n ", Hash: " \x1fsha256:123\v\f "},
	})
	if err != nil {
		t.Fatalf("canonical ASCII trim vector: %v", err)
	}
	const wantCanon = "sha256:a7857e1343569aaf98c90b9c4f51778f5906d23794cf014b5731fc80e97331be"
	if canonVer != wantCanon {
		t.Fatalf("canonical ASCII trim hash = %s, want %s", canonVer, wantCanon)
	}

	// Validation errors.
	badUTF8 := string([]byte{0xff, 0xfe})
	invalidCases := []struct {
		name string
		docs []DocumentManifestEntry
	}{
		{"empty_key", []DocumentManifestEntry{{DocID: "  ", Filename: " ", Hash: "sha256:111"}}},
		{"empty_hash", []DocumentManifestEntry{{Filename: "a.pdf", Hash: "  "}}},
		{"bad_utf8_doc_id", []DocumentManifestEntry{{DocID: badUTF8, Filename: "a.pdf", Hash: "sha256:111"}}},
		{"bad_utf8_filename", []DocumentManifestEntry{{Filename: badUTF8, Hash: "sha256:111"}}},
		{"bad_utf8_hash", []DocumentManifestEntry{{Filename: "a.pdf", Hash: badUTF8}}},
	}
	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := BundleVersionFromManifest(tc.docs); err == nil {
				t.Fatalf("expected error for %s", tc.name)
			}
		})
	}
}

func TestShouldRejectZeroValueOrUninitializedKeyring(t *testing.T) {
	var zero Keyring
	binding := AnswerBinding{
		CacheID:       "01960000-0000-7000-8000-000000000001",
		BundleID:      "b1",
		BundleVersion: "v1",
		Question:      "Q?",
	}

	if _, err := EncryptAnswer(&zero, binding, "secret"); err == nil {
		t.Fatal("EncryptAnswer must reject zero-value Keyring")
	}
	if _, err := DecryptAnswer(&zero, binding, make([]byte, minPayloadSize)); err == nil {
		t.Fatal("DecryptAnswer must reject zero-value Keyring")
	}
	if _, err := NewClient(WithKeyring(&zero)); err == nil {
		t.Fatal("NewClient must reject zero-value Keyring")
	}

	c, err := NewClient(WithEndpoint("http://localhost:8080"))
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	if _, err := c.Cache("01960000-0000-7000-8000-000000000001", WithCacheKeyring(&zero)); err == nil {
		t.Fatal("Client.Cache must reject zero-value Keyring")
	}
}
