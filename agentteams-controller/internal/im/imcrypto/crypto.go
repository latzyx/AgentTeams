// Package imcrypto contains the signing/encryption primitives shared by the
// built-in IM adapters: WeCom/WeChat Official Account AES-256-CBC payload
// encryption with SHA1 signatures, and Feishu/Lark AES-256-CBC event
// encryption with SHA256 signatures.
package imcrypto

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
)

// SHA1Signature returns the hex SHA1 of the sorted parts concatenated. This is
// the WeCom and WeChat Official Account callback signature algorithm.
func SHA1Signature(parts ...string) string {
	sorted := append([]string(nil), parts...)
	sort.Strings(sorted)
	h := sha1.New()
	for _, p := range sorted {
		_, _ = io.WriteString(h, p)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// SHA1SignatureEqual verifies a SHA1 signature in constant time.
func SHA1SignatureEqual(expected string, parts ...string) bool {
	actual := SHA1Signature(parts...)
	return subtle.ConstantTimeCompare([]byte(strings.ToLower(expected)), []byte(actual)) == 1
}

// PKCS7Pad appends PKCS#7 padding for a 16-byte block size.
func PKCS7Pad(data []byte) []byte {
	pad := aes.BlockSize - len(data)%aes.BlockSize
	out := make([]byte, len(data)+pad)
	copy(out, data)
	for i := len(data); i < len(out); i++ {
		out[i] = byte(pad)
	}
	return out
}

// PKCS7Unpad removes PKCS#7 padding, validating every padding byte.
func PKCS7Unpad(data []byte) ([]byte, error) {
	if len(data) == 0 || len(data)%aes.BlockSize != 0 {
		return nil, errors.New("invalid padded length")
	}
	pad := int(data[len(data)-1])
	if pad == 0 || pad > aes.BlockSize || pad > len(data) {
		return nil, errors.New("invalid padding")
	}
	for _, b := range data[len(data)-pad:] {
		if int(b) != pad {
			return nil, errors.New("invalid padding")
		}
	}
	return data[:len(data)-pad], nil
}

// AESKeyFromEncodingAESKey decodes a 43-character WeCom/WeChat EncodingAESKey
// into its 32-byte AES key.
func AESKeyFromEncodingAESKey(encodingAESKey string) ([]byte, error) {
	encodingAESKey = strings.TrimSpace(encodingAESKey)
	if len(encodingAESKey) != 43 {
		return nil, fmt.Errorf("EncodingAESKey must be 43 characters, got %d", len(encodingAESKey))
	}
	key, err := base64.StdEncoding.DecodeString(encodingAESKey + "=")
	if err != nil || len(key) != 32 {
		return nil, errors.New("invalid EncodingAESKey")
	}
	return key, nil
}

func aesCBCDecrypt(key, iv, ciphertext []byte) ([]byte, error) {
	if len(ciphertext) == 0 || len(ciphertext)%aes.BlockSize != 0 {
		return nil, errors.New("invalid ciphertext length")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	out := make([]byte, len(ciphertext))
	cipher.NewCBCDecrypter(block, iv).CryptBlocks(out, ciphertext)
	return PKCS7Unpad(out)
}

func aesCBCEncrypt(key, iv, plaintext []byte) ([]byte, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	padded := PKCS7Pad(plaintext)
	out := make([]byte, len(padded))
	cipher.NewCBCEncrypter(block, iv).CryptBlocks(out, padded)
	return out, nil
}

// DecryptAESPayload decrypts a WeCom/WeChat payload: base64 -> AES-256-CBC
// (IV = key[:16]) -> PKCS7 unpad -> 16 random bytes + 4-byte big-endian
// message length + message + receive id (corpId/appId).
func DecryptAESPayload(key []byte, encrypted string) (message []byte, receiveID string, err error) {
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(encrypted))
	if err != nil {
		return nil, "", fmt.Errorf("decode base64: %w", err)
	}
	plain, err := aesCBCDecrypt(key, key[:aes.BlockSize], raw)
	if err != nil {
		return nil, "", err
	}
	if len(plain) < 20 {
		return nil, "", errors.New("plaintext too short")
	}
	msgLen := int(binary.BigEndian.Uint32(plain[16:20]))
	if msgLen < 0 || 20+msgLen > len(plain) {
		return nil, "", errors.New("invalid message length")
	}
	return plain[20 : 20+msgLen], string(plain[20+msgLen:]), nil
}

// EncryptAESPayload is the inverse of DecryptAESPayload. It is used by
// passive replies and by tests that emulate platform callbacks.
func EncryptAESPayload(key []byte, message []byte, receiveID string) (string, error) {
	if len(key) != 32 {
		return "", errors.New("AES key must be 32 bytes")
	}
	random := make([]byte, 16)
	if _, err := rand.Read(random); err != nil {
		return "", err
	}
	var buf bytes.Buffer
	buf.Write(random)
	var length [4]byte
	binary.BigEndian.PutUint32(length[:], uint32(len(message)))
	buf.Write(length[:])
	buf.Write(message)
	buf.WriteString(receiveID)
	encrypted, err := aesCBCEncrypt(key, key[:aes.BlockSize], buf.Bytes())
	if err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(encrypted), nil
}

// FeishuKey derives the AES-256 key from an encrypt key: SHA256(encryptKey).
func FeishuKey(encryptKey string) []byte {
	sum := sha256.Sum256([]byte(encryptKey))
	return sum[:]
}

// FeishuSignature returns the hex SHA256 signature Feishu sends in
// X-Lark-Signature: sha256(timestamp + nonce + encryptKey + body).
func FeishuSignature(timestamp, nonce, encryptKey string, body []byte) string {
	h := sha256.New()
	_, _ = io.WriteString(h, timestamp)
	_, _ = io.WriteString(h, nonce)
	_, _ = io.WriteString(h, encryptKey)
	_, _ = h.Write(body)
	return hex.EncodeToString(h.Sum(nil))
}

// FeishuDecrypt decrypts a Feishu/Lark encrypted event payload: base64 ->
// AES-256-CBC (key=SHA256(encryptKey), IV=key[:16]) -> PKCS7 unpad ->
// 16 random bytes + 4-byte big-endian length + message (trailing bytes are
// ignored, matching the official SDK).
func FeishuDecrypt(encryptKey, encrypted string) ([]byte, error) {
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(encrypted))
	if err != nil {
		return nil, fmt.Errorf("decode base64: %w", err)
	}
	key := FeishuKey(encryptKey)
	plain, err := aesCBCDecrypt(key, key[:aes.BlockSize], raw)
	if err != nil {
		return nil, err
	}
	if len(plain) < 20 {
		return nil, errors.New("plaintext too short")
	}
	msgLen := int(binary.BigEndian.Uint32(plain[16:20]))
	if msgLen < 0 || 20+msgLen > len(plain) {
		return nil, errors.New("invalid message length")
	}
	return plain[20 : 20+msgLen], nil
}

// FeishuEncrypt is the inverse of FeishuDecrypt. Used by tests and tooling.
func FeishuEncrypt(encryptKey string, message []byte) (string, error) {
	key := FeishuKey(encryptKey)
	random := make([]byte, 16)
	if _, err := rand.Read(random); err != nil {
		return "", err
	}
	var buf bytes.Buffer
	buf.Write(random)
	var length [4]byte
	binary.BigEndian.PutUint32(length[:], uint32(len(message)))
	buf.Write(length[:])
	buf.Write(message)
	encrypted, err := aesCBCEncrypt(key, key[:aes.BlockSize], buf.Bytes())
	if err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(encrypted), nil
}
