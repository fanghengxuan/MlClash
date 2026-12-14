package main

import (
	"crypto/sha256"
	"encoding/hex"
	"testing"
)

func TestSameVersion(t *testing.T) {
	cases := []struct {
		current, latest string
		want            bool
	}{
		{"Mihomo Meta v1.19.35 linux arm", "v1.19.35", true},
		{"v1.19.35", "v1.19.35", true},
		{"Mihomo Meta v1.19.30 linux arm", "v1.19.35", false},
		{"", "v1.19.35", false},
		{"v1.19.35", "", false},
	}
	for _, c := range cases {
		if got := sameVersion(c.current, c.latest); got != c.want {
			t.Errorf("sameVersion(%q,%q)=%v，期望 %v", c.current, c.latest, got, c.want)
		}
	}
}

func TestLatestKernelReleaseIsPinned(t *testing.T) {
	tag, version, url, size := latestKernelRelease()
	if tag != "v3.2.1" || version != "v1.19.35" {
		t.Fatalf("内核版本未固定：tag=%s version=%s", tag, version)
	}
	if url != kernelDownloadURL || size != 7919244 {
		t.Fatalf("内核资产未固定：%s %d", url, size)
	}
	if kernelSHA256 != "b842f4ec34bec1532971bcf48b7e24d8c4813b180cb0fd9095a472dd86b82861" {
		t.Fatalf("内核 SHA 被改变：%s", kernelSHA256)
	}
}

func TestVerifySHA256Bytes(t *testing.T) {
	payload := []byte("fixed kernel payload")
	sum := sha256.Sum256(payload)
	expected := hex.EncodeToString(sum[:])
	if err := verifySHA256Bytes(payload, expected); err != nil {
		t.Fatalf("正确摘要被拒绝：%v", err)
	}
	if err := verifySHA256Bytes(append(payload, '!'), expected); err == nil {
		t.Fatal("摘要不符应被拒绝")
	}
}
