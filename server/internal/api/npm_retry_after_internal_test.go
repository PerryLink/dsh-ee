package api

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/hikariming/dsh-ee/server/internal/registry"
)

// 按需回源闸门排队超时返回的 503 要带 Retry-After，npm CLI 按它退避重试；
// 其他 registry 错误不带。
func TestRegistryErrRetryAfter(t *testing.T) {
	s := &Server{}
	r := httptest.NewRequest(http.MethodGet, "/npm/x/-/x-1.0.0.tgz", nil)

	w := httptest.NewRecorder()
	s.registryErr(w, r, &registry.Error{Status: 503, Msg: "busy", RetryAfter: 4500 * time.Millisecond})
	if w.Code != 503 || w.Header().Get("Retry-After") != "5" {
		t.Fatalf("应为 503 + Retry-After: 5，得到 %d %q", w.Code, w.Header().Get("Retry-After"))
	}

	w = httptest.NewRecorder()
	s.registryErr(w, r, &registry.Error{Status: 507, Msg: "full"})
	if w.Code != 507 || w.Header().Get("Retry-After") != "" {
		t.Fatalf("没有 RetryAfter 时不该带头，得到 %d %q", w.Code, w.Header().Get("Retry-After"))
	}
}
