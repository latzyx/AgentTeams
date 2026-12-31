package im

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
)

const secretEnvelopePrefix = "enc:v1:"

// ParseSecretKey decodes AGENTTEAMS_IM_SECRET_KEY into a 32-byte AES key.
// Accepted encodings: base64 (44 chars, standard), hex (64 chars) or a raw
// 32-character string.
func ParseSecretKey(raw string) ([]byte, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, errors.New("empty secret key")
	}
	if b, err := base64.StdEncoding.DecodeString(raw); err == nil && len(b) == 32 {
		return b, nil
	}
	if b, err := hex.DecodeString(raw); err == nil && len(b) == 32 {
		return b, nil
	}
	if len(raw) == 32 {
		return []byte(raw), nil
	}
	return nil, fmt.Errorf("secret key must be 32 bytes encoded as base64, hex or raw text")
}

// SecretKeyFromEnv reads AGENTTEAMS_IM_SECRET_KEY. It returns (nil, nil) when
// unset so callers can keep the plaintext secret store for local development.
func SecretKeyFromEnv() ([]byte, error) {
	raw := strings.TrimSpace(os.Getenv("AGENTTEAMS_IM_SECRET_KEY"))
	if raw == "" {
		return nil, nil
	}
	return ParseSecretKey(raw)
}

// EncryptingSecretStore wraps a SecretStore and encrypts values at rest with
// AES-256-GCM before handing them to the inner store. Values already carrying
// the "enc:v1:" envelope are decrypted transparently on Get.
type EncryptingSecretStore struct {
	inner SecretStore
	key   []byte
}

// NewEncryptingSecretStore builds an AES-GCM encrypted secret store.
func NewEncryptingSecretStore(inner SecretStore, key []byte) (*EncryptingSecretStore, error) {
	if inner == nil {
		return nil, errors.New("inner secret store is required")
	}
	if len(key) != 32 {
		return nil, errors.New("secret key must be 32 bytes")
	}
	return &EncryptingSecretStore{inner: inner, key: append([]byte(nil), key...)}, nil
}

func (s *EncryptingSecretStore) seal(plain string) (string, error) {
	if plain == "" {
		return plain, nil
	}
	block, err := aes.NewCipher(s.key)
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return "", err
	}
	sealed := gcm.Seal(nil, nonce, []byte(plain), nil)
	return secretEnvelopePrefix + base64.StdEncoding.EncodeToString(nonce) + "." + base64.StdEncoding.EncodeToString(sealed), nil
}

func (s *EncryptingSecretStore) open(stored string) (string, error) {
	if !strings.HasPrefix(stored, secretEnvelopePrefix) {
		// Legacy plaintext value written before encryption was enabled.
		return stored, nil
	}
	body := strings.TrimPrefix(stored, secretEnvelopePrefix)
	nonceB64, sealedB64, ok := strings.Cut(body, ".")
	if !ok {
		return "", errors.New("invalid secret envelope")
	}
	nonce, err := base64.StdEncoding.DecodeString(nonceB64)
	if err != nil {
		return "", errors.New("invalid secret envelope nonce")
	}
	sealed, err := base64.StdEncoding.DecodeString(sealedB64)
	if err != nil {
		return "", errors.New("invalid secret envelope payload")
	}
	block, err := aes.NewCipher(s.key)
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	if len(nonce) != gcm.NonceSize() {
		return "", errors.New("invalid secret envelope nonce length")
	}
	plain, err := gcm.Open(nil, nonce, sealed, nil)
	if err != nil {
		return "", errors.New("secret decryption failed")
	}
	return string(plain), nil
}

func (s *EncryptingSecretStore) Put(ctx context.Context, ref, value string) error {
	sealed, err := s.seal(value)
	if err != nil {
		return err
	}
	return s.inner.Put(ctx, ref, sealed)
}

func (s *EncryptingSecretStore) Get(ctx context.Context, ref string) (string, error) {
	stored, err := s.inner.Get(ctx, ref)
	if err != nil {
		return "", err
	}
	return s.open(stored)
}

func (s *EncryptingSecretStore) Delete(ctx context.Context, ref string) error {
	return s.inner.Delete(ctx, ref)
}

var _ SecretStore = (*EncryptingSecretStore)(nil)
