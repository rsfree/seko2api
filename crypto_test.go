package main

// crypto_test.go — 用一份真实的线上加密响应做解密向量，并对 Encrypt 做结构性断言。

import (
	"context"
	"encoding/base64"
	"strings"
	"testing"
)

// 真实捕获：GET /guodong-api/guodong-studio/v1/stories/gen-check?imageModel=sky-nano-banana-3
// 的响应体与 encrypt-key 响应头（2026-12-22）。
const (
	realEncBody = "Jh2joo0Tm1RCxQuCYONxNOF9dtj+GDpOpK1cIn9B+vMU6h/3UuoOLeKz3dXr+luJqFDnNQpOOhO/F1dxkL1nSaXa4yqgF/A2wsCrqOLK/H3FqAJbYJqryKkJmzsgLmM1qYptcG09f3afqyCXyGhWkw=="
	realEncKey  = "GoPfgKU7yKIZTq+dr41ImDMdgk9trQ2HK3PjysxLfcoSob1crKd/2jkfuArrIFTBLYGwRJzK3kEVsE86vJjwpa/l9x5JuyhnvL2glMY+zcCWQWGB8ZoGYPvWxTP8jq8OP1RUO8XjnYEBe79m4B6a6gAKAXG1m+j1qJ6NV8r6TE8="
	realPlain   = "{\"code\":200,\"msg\":\"\u64cd\u4f5c\u6210\u529f\",\"data\":{\"modelQuota\":null,\"modelQuotaUsed\":null,\"quotaLimitEnabled\":false}}"
)

func newTestCrypto(t *testing.T) *WasmCrypto {
	t.Helper()
	wc, err := NewWasmCrypto(context.Background(), sekoWasm, "seko.sensetime.com", "https://seko.sensetime.com")
	if err != nil {
		t.Fatalf("new wasm crypto: %v", err)
	}
	return wc
}

func TestDecryptRealResponse(t *testing.T) {
	wc := newTestCrypto(t)
	got, err := wc.Decrypt(realEncBody, realEncKey)
	if err != nil {
		t.Fatalf("Decrypt: %v", err)
	}
	if got != realPlain {
		t.Fatalf("plaintext mismatch\n got=%q\nwant=%q", got, realPlain)
	}
}

func TestDecryptRejectsTamperedInput(t *testing.T) {
	wc := newTestCrypto(t)
	if _, err := wc.Decrypt(realEncBody, strings.Repeat("A", 172)); err == nil {
		t.Fatal("expected error for wrong key")
	}
	if _, err := wc.Decrypt("AAAA", realEncKey); err == nil {
		t.Fatal("expected error for garbage body")
	}
}

func TestEncryptShapeAndRandomness(t *testing.T) {
	wc := newTestCrypto(t)
	eb1, ek1, err := wc.Encrypt(`{"a":1}`)
	if err != nil {
		t.Fatalf("Encrypt: %v", err)
	}
	eb2, ek2, err := wc.Encrypt(`{"a":1}`)
	if err != nil {
		t.Fatalf("Encrypt: %v", err)
	}
	// 密文是 16 字节对齐的 PKCS7 填充结果；7 字节明文 → 16 字节密文
	b1, err := base64.StdEncoding.DecodeString(eb1)
	if err != nil || len(b1) != 16 {
		t.Fatalf("encrypted_body: len=%d err=%v", len(b1), err)
	}
	// encrypted_key 恒为 64 字节
	k1, err := base64.StdEncoding.DecodeString(ek1)
	if err != nil || len(k1) != 64 {
		t.Fatalf("encrypted_key: len=%d err=%v", len(k1), err)
	}
	if eb1 == eb2 || ek1 == ek2 {
		t.Fatal("two Encrypt calls returned identical ciphertext/key (randomness broken)")
	}
	// 空 body 合法（16 字节整块填充）
	eb3, _, err := wc.Encrypt("")
	if err != nil {
		t.Fatalf("Encrypt(empty): %v", err)
	}
	if b3, _ := base64.StdEncoding.DecodeString(eb3); len(b3) != 16 {
		t.Fatalf("empty body ciphertext len=%d", len(b3))
	}
}

func TestEncryptRepeatedCallsDoNotLeakHeap(t *testing.T) {
	wc := newTestCrypto(t)
	for i := 0; i < 300; i++ {
		if _, _, err := wc.Encrypt("0123456789abcdef"); err != nil {
			t.Fatalf("iteration %d: %v", i, err)
		}
	}
	// 堆只在有界范围内（有 freelist 复用；无复用会线性增长）
	wc.mu.Lock()
	n := len(wc.heap)
	wc.mu.Unlock()
	if n > 400 {
		t.Fatalf("wasm object heap grew unboundedly: %d slots after 300 calls", n)
	}
}
