package imcrypto

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"testing"
)

func TestAESPayloadRoundTrip(t *testing.T) {
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		t.Fatal(err)
	}
	msg := []byte("<xml><Content><![CDATA[hello 企业微信]]></Content></xml>")
	enc, err := EncryptAESPayload(key, msg, "corp-1")
	if err != nil {
		t.Fatalf("encrypt: %v", err)
	}
	got, receive, err := DecryptAESPayload(key, enc)
	if err != nil {
		t.Fatalf("decrypt: %v", err)
	}
	if !bytes.Equal(got, msg) || receive != "corp-1" {
		t.Fatalf("round trip mismatch: %q %q", got, receive)
	}
	// EncodingAESKey is 43 chars; base64 with '=' is valid too.
	keyText := base64.StdEncoding.EncodeToString(key)
	if len(keyText) != 44 {
		t.Fatalf("unexpected key length %d", len(keyText))
	}
	decoded, err := AESKeyFromEncodingAESKey(keyText[:43])
	if err != nil || !bytes.Equal(decoded, key) {
		t.Fatalf("AESKeyFromEncodingAESKey: %v", err)
	}
	if _, err := AESKeyFromEncodingAESKey("short"); err == nil {
		t.Fatal("expected invalid key error")
	}
}

func TestSHA1SignatureSortsParts(t *testing.T) {
	a := SHA1Signature("token", "123", "nonce", "echo")
	b := SHA1Signature("echo", "nonce", "123", "token")
	if a != b {
		t.Fatalf("signature must sort parts: %s vs %s", a, b)
	}
	if !SHA1SignatureEqual(a, "token", "123", "nonce", "echo") {
		t.Fatal("signature verification failed")
	}
	if SHA1SignatureEqual("deadbeef", "token", "123", "nonce", "echo") {
		t.Fatal("bad signature accepted")
	}
}

func TestFeishuCryptoRoundTrip(t *testing.T) {
	msg := []byte(`{"challenge":"abc","token":"tok"}`)
	enc, err := FeishuEncrypt("encrypt-key", msg)
	if err != nil {
		t.Fatalf("encrypt: %v", err)
	}
	got, err := FeishuDecrypt("encrypt-key", enc)
	if err != nil || !bytes.Equal(got, msg) {
		t.Fatalf("decrypt: %v %q", err, got)
	}
	if _, err := FeishuDecrypt("wrong-key", enc); err == nil {
		t.Fatal("expected decrypt failure with wrong key")
	}
	sig := FeishuSignature("1700000000", "n", "key", []byte("body"))
	if len(sig) != 64 {
		t.Fatalf("unexpected signature length %d", len(sig))
	}
	if sig != FeishuSignature("1700000000", "n", "key", []byte("body")) {
		t.Fatal("signature not deterministic")
	}
}

func TestPKCS7UnpadRejectsInvalid(t *testing.T) {
	if _, err := PKCS7Unpad([]byte{}); err == nil {
		t.Fatal("expected empty error")
	}
	data := make([]byte, 16)
	for i := range data {
		data[i] = 16
	}
	if _, err := PKCS7Unpad(data); err != nil {
		t.Fatalf("valid padding rejected: %v", err)
	}
	data[15] = 2
	if _, err := PKCS7Unpad(data); err == nil {
		t.Fatal("invalid padding accepted")
	}
}
