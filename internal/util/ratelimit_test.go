package util

import "testing"

func TestAllowUploadBytesQuota(t *testing.T) {
	key := "quota-test-" + RandomHex(8)
	const limit = 10 << 20
	if !AllowUploadBytes(key, 6<<20, limit) {
		t.Fatal("首次上传应被允许")
	}
	if AllowUploadBytes(key, 5<<20, limit) {
		t.Fatal("超过每日额度应被拒绝")
	}
	if !AllowUploadBytes(key, 4<<20, limit) {
		t.Fatal("刚好用满额度应被允许")
	}
	if AllowUploadBytes(key, 1, limit) {
		t.Fatal("额度用满后应被拒绝")
	}
}
