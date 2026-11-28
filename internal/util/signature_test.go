package util

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/hex"
	"testing"
)

func TestVerifyEd25519Signature(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	data := []byte("clearlove signed payload")
	sig := base64.StdEncoding.EncodeToString(ed25519.Sign(priv, data))
	pubHex := hex.EncodeToString(pub)
	if err := VerifyEd25519Signature(pubHex, data, sig); err != nil {
		t.Fatalf("合法签名校验失败: %v", err)
	}
	if err := VerifyEd25519Signature(pubHex, []byte("tampered"), sig); err == nil {
		t.Fatal("篡改后的数据不应通过校验")
	}
	if err := VerifyEd25519Signature("bad", data, sig); err == nil {
		t.Fatal("非法公钥不应通过校验")
	}
}
