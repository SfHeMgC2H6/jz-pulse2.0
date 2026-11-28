package util

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"strings"
)

// VerifyEd25519Signature 校验 data 的 Ed25519 签名。
// publicKeyHex 为 32 字节公钥的十六进制，signature 为标准或 Raw 标准 base64。
func VerifyEd25519Signature(publicKeyHex string, data []byte, signature string) error {
	raw, err := hex.DecodeString(strings.TrimSpace(publicKeyHex))
	if err != nil || len(raw) != ed25519.PublicKeySize {
		return errors.New("签名公钥格式无效")
	}
	sig, err := base64.StdEncoding.DecodeString(strings.TrimSpace(signature))
	if err != nil {
		sig, err = base64.RawStdEncoding.DecodeString(strings.TrimSpace(signature))
	}
	if err != nil || len(sig) != ed25519.SignatureSize {
		return errors.New("签名格式无效")
	}
	if !ed25519.Verify(ed25519.PublicKey(raw), data, sig) {
		return errors.New("签名校验失败")
	}
	return nil
}

// VerifyEd25519SHA256 校验对 "sha256:<hex>" 摘要文本的 Ed25519 签名。
// 供应链下载统一使用该格式，避免为了验签把大文件整体读入内存。
func VerifyEd25519SHA256(publicKeyHex, sumHex, signature string) error {
	sumHex = strings.ToLower(strings.TrimSpace(sumHex))
	if sumHex == "" {
		return errors.New("缺少 SHA256 摘要")
	}
	return VerifyEd25519Signature(publicKeyHex, []byte("sha256:"+sumHex), signature)
}
