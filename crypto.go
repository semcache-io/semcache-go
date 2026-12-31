package semcache

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"sort"
	"strings"
	"unicode/utf8"
)

const (
	// KeySize is the required length in bytes of an AES-256 customer encryption key.
	KeySize = 32
	// KeyIDSize is the length in bytes of a derived key identifier.
	KeyIDSize = 8

	payloadVersion byte = 1
	saltSize            = 32
	nonceSize           = 12
	digestSize          = 32
	tagSize             = 16
	headerSize          = 1 + KeyIDSize + saltSize + nonceSize + digestSize // 85
	minPayloadSize      = headerSize + tagSize                              // 101

	kidPrefix                   = "semcache.kid.v1\x00"
	answerKeyInfo               = "semcache.answer.v1"
	digestKeyInfo               = "semcache.digest.v1"
	bundleVersionPrefix         = "semcache.bundle_version.v1\x00"
	bundleManifestVersionPrefix = "semcache.bundle_manifest_version.v1\x00"
)

// AnswerBinding identifies the cache context authenticated alongside an
// encrypted answer payload. Any mismatch in CacheID, BundleID, BundleVersion,
// or Question causes decryption to fail.
type AnswerBinding struct {
	CacheID       string
	BundleID      string
	BundleVersion string
	Question      string
}

// Keyring holds one active 32-byte AES-256 key used for new encryptions and
// zero or more rotated previous keys used to decrypt existing answers.
// A Keyring is immutable and safe for concurrent use.
type Keyring struct {
	current   []byte
	currentID [KeyIDSize]byte
	byID      map[[KeyIDSize]byte][]byte
}

// String redacts raw key material when formatting a Keyring.
func (k Keyring) String() string {
	prev := len(k.byID)
	if prev > 0 {
		prev--
	}
	return fmt.Sprintf("Keyring{currentKeyID:%s, previousKeys:%d}", hex.EncodeToString(k.currentID[:]), prev)
}

// GoString redacts raw key material for %#v formatting.
func (k Keyring) GoString() string {
	return k.String()
}

// LogValue redacts raw key material when logging a Keyring with log/slog.
func (k Keyring) LogValue() slog.Value {
	prev := len(k.byID)
	if prev > 0 {
		prev--
	}
	return slog.GroupValue(
		slog.String("current_key_id", hex.EncodeToString(k.currentID[:])),
		slog.Int("previous_keys", prev),
	)
}

// GenerateKey generates a cryptographically random 32-byte AES-256 key.
func GenerateKey() ([]byte, error) {
	key := make([]byte, KeySize)
	if _, err := io.ReadFull(rand.Reader, key); err != nil {
		return nil, fmt.Errorf("semcache: generate key: %w", err)
	}
	return key, nil
}

// GenerateKeyBase64 generates a cryptographically random 32-byte AES-256 key
// encoded with standard base64.
func GenerateKeyBase64() (string, error) {
	key, err := GenerateKey()
	if err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(key), nil
}

// DeriveKeyID computes the 8-byte key identifier for a 32-byte encryption key.
func DeriveKeyID(key []byte) ([]byte, error) {
	if len(key) != KeySize {
		return nil, fmt.Errorf("semcache: encryption key must be exactly %d bytes (got %d)", KeySize, len(key))
	}
	h := sha256.New()
	h.Write([]byte(kidPrefix))
	h.Write(key)
	sum := h.Sum(nil)
	out := make([]byte, KeyIDSize)
	copy(out, sum[:KeyIDSize])
	return out, nil
}

func deriveKeyIDArray(key []byte) ([KeyIDSize]byte, error) {
	idSlice, err := DeriveKeyID(key)
	if err != nil {
		return [KeyIDSize]byte{}, err
	}
	var id [KeyIDSize]byte
	copy(id[:], idSlice)
	return id, nil
}

// NewKeyring constructs a Keyring from raw 32-byte keys.
// The current key is used for encryption; current and previous keys are all
// eligible for decryption by key ID.
func NewKeyring(current []byte, previous ...[]byte) (*Keyring, error) {
	if len(current) != KeySize {
		return nil, fmt.Errorf("semcache: current encryption key must be exactly %d bytes (got %d)", KeySize, len(current))
	}
	curCopy := make([]byte, KeySize)
	copy(curCopy, current)
	curID, err := deriveKeyIDArray(curCopy)
	if err != nil {
		return nil, err
	}

	byID := make(map[[KeyIDSize]byte][]byte, 1+len(previous))
	byID[curID] = curCopy

	for i, prev := range previous {
		if len(prev) != KeySize {
			return nil, fmt.Errorf("semcache: previous encryption key %d must be exactly %d bytes (got %d)", i, KeySize, len(prev))
		}
		prevCopy := make([]byte, KeySize)
		copy(prevCopy, prev)
		pid, err := deriveKeyIDArray(prevCopy)
		if err != nil {
			return nil, err
		}
		if _, exists := byID[pid]; !exists {
			byID[pid] = prevCopy
		}
	}

	return &Keyring{
		current:   curCopy,
		currentID: curID,
		byID:      byID,
	}, nil
}

// NewKeyringFromBase64 constructs a Keyring from standard base64-encoded
// 32-byte AES-256 keys.
func NewKeyringFromBase64(current string, previous ...string) (*Keyring, error) {
	curBytes, err := decodeBase64Key(current)
	if err != nil {
		return nil, fmt.Errorf("semcache: invalid current base64 key: %w", err)
	}
	prevBytes := make([][]byte, 0, len(previous))
	for i, p := range previous {
		decoded, err := decodeBase64Key(p)
		if err != nil {
			return nil, fmt.Errorf("semcache: invalid previous base64 key %d: %w", i, err)
		}
		prevBytes = append(prevBytes, decoded)
	}
	return NewKeyring(curBytes, prevBytes...)
}

func decodeBase64Key(raw string) ([]byte, error) {
	trimmed := strings.TrimSpace(raw)
	decoded, err := base64.StdEncoding.DecodeString(trimmed)
	if err != nil {
		return nil, err
	}
	if len(decoded) != KeySize {
		return nil, fmt.Errorf("encryption key must be exactly %d bytes (got %d)", KeySize, len(decoded))
	}
	return decoded, nil
}

func (k *Keyring) validate() error {
	if k == nil {
		return errors.New("semcache: keyring must not be nil")
	}
	if len(k.current) != KeySize {
		return fmt.Errorf("semcache: keyring is not initialized (current key must be %d bytes, got %d; construct with NewKeyring or NewKeyringFromBase64)", KeySize, len(k.current))
	}
	if len(k.byID) == 0 {
		return errors.New("semcache: keyring is not initialized (construct with NewKeyring or NewKeyringFromBase64)")
	}
	for _, key := range k.byID {
		if len(key) != KeySize {
			return fmt.Errorf("semcache: keyring contains invalid key length (%d bytes, expected %d)", len(key), KeySize)
		}
	}
	return nil
}

// CurrentKeyID returns a copy of the 8-byte key identifier for the active key.
func (k *Keyring) CurrentKeyID() []byte {
	if k == nil {
		return nil
	}
	out := make([]byte, KeyIDSize)
	copy(out, k.currentID[:])
	return out
}

func (k *Keyring) find(keyID [KeyIDSize]byte) ([]byte, bool) {
	if k == nil {
		return nil, false
	}
	key, ok := k.byID[keyID]
	return key, ok
}

func parseUUIDBytes(raw string) ([16]byte, error) {
	var out [16]byte
	trimmed := strings.TrimSpace(raw)
	var clean string
	switch len(trimmed) {
	case 36:
		if trimmed[8] != '-' || trimmed[13] != '-' || trimmed[18] != '-' || trimmed[23] != '-' {
			return out, fmt.Errorf("semcache: invalid cache_id UUID %q", raw)
		}
		clean = trimmed[0:8] + trimmed[9:13] + trimmed[14:18] + trimmed[19:23] + trimmed[24:36]
	case 32:
		clean = trimmed
	default:
		return out, fmt.Errorf("semcache: invalid cache_id UUID %q", raw)
	}
	decoded, err := hex.DecodeString(clean)
	if err != nil || len(decoded) != 16 {
		return out, fmt.Errorf("semcache: invalid cache_id UUID %q", raw)
	}
	copy(out[:], decoded)
	return out, nil
}

func computeAnswerDigest(key []byte, cacheUUID [16]byte, plaintext []byte) ([]byte, error) {
	digestKey, err := hkdf.Key(sha256.New, key, cacheUUID[:], digestKeyInfo, KeySize)
	if err != nil {
		return nil, err
	}
	mac := hmac.New(sha256.New, digestKey)
	mac.Write(plaintext)
	return mac.Sum(nil), nil
}

func appendLP32(dst []byte, s string) ([]byte, error) {
	if uint64(len(s)) > math.MaxUint32 {
		return nil, errors.New("semcache: binding field exceeds maximum length")
	}
	dst = binary.BigEndian.AppendUint32(dst, uint32(len(s)))
	dst = append(dst, s...)
	return dst, nil
}

func buildAnswerAAD(version byte, keyID [KeyIDSize]byte, cacheUUID [16]byte, binding AnswerBinding, digest []byte) ([]byte, error) {
	total := 1 + KeyIDSize + len(cacheUUID) + 4 + len(binding.BundleID) + 4 + len(binding.BundleVersion) + 4 + len(binding.Question) + len(digest)
	aad := make([]byte, 0, total)
	aad = append(aad, version)
	aad = append(aad, keyID[:]...)
	aad = append(aad, cacheUUID[:]...)
	var err error
	if aad, err = appendLP32(aad, binding.BundleID); err != nil {
		return nil, err
	}
	if aad, err = appendLP32(aad, binding.BundleVersion); err != nil {
		return nil, err
	}
	if aad, err = appendLP32(aad, binding.Question); err != nil {
		return nil, err
	}
	aad = append(aad, digest...)
	return aad, nil
}

// EncryptAnswer encrypts plaintext with client-side AES-256-GCM bound to the
// cache, bundle, bundle version, and question in binding.
func EncryptAnswer(keyring *Keyring, binding AnswerBinding, plaintext string) ([]byte, error) {
	if err := keyring.validate(); err != nil {
		return nil, err
	}
	salt := make([]byte, saltSize)
	if _, err := io.ReadFull(rand.Reader, salt); err != nil {
		return nil, fmt.Errorf("semcache: generate salt: %w", err)
	}
	nonce := make([]byte, nonceSize)
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return nil, fmt.Errorf("semcache: generate nonce: %w", err)
	}
	return encryptAnswerWithRandom(keyring, binding, plaintext, salt, nonce)
}

func encryptAnswerWithRandom(keyring *Keyring, binding AnswerBinding, plaintext string, salt, nonce []byte) ([]byte, error) {
	if err := keyring.validate(); err != nil {
		return nil, err
	}
	if len(salt) != saltSize {
		return nil, fmt.Errorf("semcache: salt must be %d bytes (got %d)", saltSize, len(salt))
	}
	if len(nonce) != nonceSize {
		return nil, fmt.Errorf("semcache: nonce must be %d bytes (got %d)", nonceSize, len(nonce))
	}
	if !utf8.ValidString(plaintext) {
		return nil, errors.New("semcache: plaintext answer must be valid UTF-8")
	}
	if !utf8.ValidString(binding.BundleID) {
		return nil, errors.New("semcache: bundle_id must be valid UTF-8")
	}
	if !utf8.ValidString(binding.BundleVersion) {
		return nil, errors.New("semcache: bundle_version must be valid UTF-8")
	}
	if !utf8.ValidString(binding.Question) {
		return nil, errors.New("semcache: question must be valid UTF-8")
	}
	cacheUUID, err := parseUUIDBytes(binding.CacheID)
	if err != nil {
		return nil, err
	}

	plaintextBytes := []byte(plaintext)
	encKey, err := hkdf.Key(sha256.New, keyring.current, salt, answerKeyInfo, KeySize)
	if err != nil {
		return nil, fmt.Errorf("semcache: derive encryption key: %w", err)
	}
	digest, err := computeAnswerDigest(keyring.current, cacheUUID, plaintextBytes)
	if err != nil {
		return nil, fmt.Errorf("semcache: compute answer digest: %w", err)
	}
	aad, err := buildAnswerAAD(payloadVersion, keyring.currentID, cacheUUID, binding, digest)
	if err != nil {
		return nil, err
	}

	block, err := aes.NewCipher(encKey)
	if err != nil {
		return nil, fmt.Errorf("semcache: init cipher: %w", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("semcache: init gcm: %w", err)
	}
	ciphertext := gcm.Seal(nil, nonce, plaintextBytes, aad)

	out := make([]byte, 0, headerSize+len(ciphertext))
	out = append(out, payloadVersion)
	out = append(out, keyring.currentID[:]...)
	out = append(out, salt...)
	out = append(out, nonce...)
	out = append(out, digest...)
	out = append(out, ciphertext...)
	return out, nil
}

// DecryptAnswer decrypts a client-side AES-256-GCM encrypted answer payload,
// verifying the key ID, authenticated binding, GCM tag, digest, and UTF-8
// validity.
func DecryptAnswer(keyring *Keyring, binding AnswerBinding, payload []byte) (string, error) {
	if err := keyring.validate(); err != nil {
		return "", err
	}
	if len(payload) < minPayloadSize {
		return "", fmt.Errorf("semcache: encrypted answer payload too short (%d bytes)", len(payload))
	}
	version := payload[0]
	if version != payloadVersion {
		return "", fmt.Errorf("semcache: unsupported encrypted answer payload version %d", version)
	}

	var keyID [KeyIDSize]byte
	copy(keyID[:], payload[1:1+KeyIDSize])
	saltStart := 1 + KeyIDSize
	nonceStart := saltStart + saltSize
	digestStart := nonceStart + nonceSize
	ctStart := digestStart + digestSize

	salt := payload[saltStart:nonceStart]
	nonce := payload[nonceStart:digestStart]
	digest := payload[digestStart:ctStart]
	ciphertext := payload[ctStart:]

	keyBytes, ok := keyring.find(keyID)
	if !ok {
		return "", fmt.Errorf("semcache: unknown encryption key_id %s", hex.EncodeToString(keyID[:]))
	}
	cacheUUID, err := parseUUIDBytes(binding.CacheID)
	if err != nil {
		return "", err
	}

	encKey, err := hkdf.Key(sha256.New, keyBytes, salt, answerKeyInfo, KeySize)
	if err != nil {
		return "", fmt.Errorf("semcache: derive decryption key: %w", err)
	}
	aad, err := buildAnswerAAD(version, keyID, cacheUUID, binding, digest)
	if err != nil {
		return "", err
	}

	block, err := aes.NewCipher(encKey)
	if err != nil {
		return "", fmt.Errorf("semcache: init cipher: %w", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", fmt.Errorf("semcache: init gcm: %w", err)
	}
	plaintextBytes, err := gcm.Open(nil, nonce, ciphertext, aad)
	if err != nil {
		return "", fmt.Errorf("semcache: decrypt answer payload: %w", err)
	}

	expectedDigest, err := computeAnswerDigest(keyBytes, cacheUUID, plaintextBytes)
	if err != nil {
		return "", fmt.Errorf("semcache: compute answer digest: %w", err)
	}
	if subtle.ConstantTimeCompare(expectedDigest, digest) != 1 {
		return "", errors.New("semcache: encrypted answer digest mismatch")
	}
	if !utf8.Valid(plaintextBytes) {
		return "", errors.New("semcache: decrypted answer is not valid UTF-8")
	}
	return string(plaintextBytes), nil
}

// BundleVersion computes a deterministic, order-independent "sha256:<64-hex>"
// version identifier over a set of named document parts. The input slice is not
// modified.
func BundleVersion(parts []BundlePart) string {
	type item struct {
		name    []byte
		content []byte
	}
	normalized := make([]item, len(parts))
	for i, p := range parts {
		normalized[i] = item{
			name:    []byte(p.Name),
			content: p.Content,
		}
	}
	sort.Slice(normalized, func(i, j int) bool {
		if cmp := bytes.Compare(normalized[i].name, normalized[j].name); cmp != 0 {
			return cmp < 0
		}
		return bytes.Compare(normalized[i].content, normalized[j].content) < 0
	})

	h := sha256.New()
	h.Write([]byte(bundleVersionPrefix))
	var lenBuf [8]byte
	for _, it := range normalized {
		binary.BigEndian.PutUint64(lenBuf[:], uint64(len(it.name)))
		h.Write(lenBuf[:])
		h.Write(it.name)
		binary.BigEndian.PutUint64(lenBuf[:], uint64(len(it.content)))
		h.Write(lenBuf[:])
		h.Write(it.content)
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil))
}

// trimASCIIWhitespace trims strictly ASCII whitespace (' ', '\t', '\n', '\r', '\v', '\f')
// so cross-SDK manifest hashes never diverge on language-specific Unicode whitespace rules (BB-307).
func trimASCIIWhitespace(s string) string {
	return strings.Trim(s, " \t\n\r\v\f")
}

// BundleVersionFromManifest computes a deterministic, order-independent
// "sha256:<64-hex>" version identifier from a list of DocumentManifestEntry
// descriptors, matching the canonical cross-SDK algorithm byte-for-byte.
// The input slice is not modified.
func BundleVersionFromManifest(docs []DocumentManifestEntry) (string, error) {
	type item struct {
		key  []byte
		hash []byte
	}
	normalized := make([]item, len(docs))
	for i, d := range docs {
		if !utf8.ValidString(d.DocID) {
			return "", fmt.Errorf("semcache: document[%d].doc_id must be valid UTF-8", i)
		}
		if !utf8.ValidString(d.Filename) {
			return "", fmt.Errorf("semcache: document[%d].filename must be valid UTF-8", i)
		}
		if !utf8.ValidString(d.Hash) {
			return "", fmt.Errorf("semcache: document[%d].hash must be valid UTF-8", i)
		}
		key := trimASCIIWhitespace(d.DocID)
		if key == "" {
			key = trimASCIIWhitespace(d.Filename)
		}
		if key == "" {
			return "", fmt.Errorf("semcache: document[%d] must have non-empty doc_id or filename", i)
		}
		hash := trimASCIIWhitespace(d.Hash)
		if hash == "" {
			return "", fmt.Errorf("semcache: document[%d].hash must not be empty", i)
		}
		normalized[i] = item{
			key:  []byte(key),
			hash: []byte(hash),
		}
	}
	sort.Slice(normalized, func(i, j int) bool {
		if cmp := bytes.Compare(normalized[i].key, normalized[j].key); cmp != 0 {
			return cmp < 0
		}
		return bytes.Compare(normalized[i].hash, normalized[j].hash) < 0
	})

	h := sha256.New()
	h.Write([]byte(bundleManifestVersionPrefix))
	var lenBuf [8]byte
	for _, it := range normalized {
		binary.BigEndian.PutUint64(lenBuf[:], uint64(len(it.key)))
		h.Write(lenBuf[:])
		h.Write(it.key)
		binary.BigEndian.PutUint64(lenBuf[:], uint64(len(it.hash)))
		h.Write(lenBuf[:])
		h.Write(it.hash)
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil)), nil
}
