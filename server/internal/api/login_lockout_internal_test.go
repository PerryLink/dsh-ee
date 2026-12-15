package api

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hikariming/dsh-ee/server/internal/secret"
)

// fakeLoginClock 给 loginLimiter 测试用：锁定 15 分钟不用真等。
type fakeLoginClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeLoginClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeLoginClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

// 锁定窗口不因继续失败而续期：锁定期间的 fail 既不累加计数、也不把 until 往后推，
// 否则每次被拒的尝试都能把锁续上。锁定到期后计数清零，一次失败不会立刻重新锁上。
func TestLoginLimiterLockDoesNotRenewAndClearsAfterExpiry(t *testing.T) {
	clock := &fakeLoginClock{t: time.Date(2026, 11, 15, 10, 0, 0, 0, time.UTC)}
	l := newLoginLimiter()
	l.now = clock.Now
	key := loginLockKey("admin", "203.0.113.1")

	for range maxFails {
		l.fail(key)
	}
	if !l.locked(key) {
		t.Fatal("连续失败 maxFails 次后应进入锁定")
	}
	if l.locked(loginLockKey("admin", "203.0.113.2")) {
		t.Fatal("锁定只应作用于同一（用户名, IP），其它 IP 不应被锁")
	}
	clock.Advance(10 * time.Minute)
	for range 100 {
		l.fail(key)
	}
	if got := l.lockRemaining(key); got != 5*time.Minute {
		t.Fatalf("锁定期内的失败不应续期：剩余 %v，期望 5m（若被续期会变成 15m）", got)
	}

	clock.Advance(5*time.Minute + time.Second)
	if l.locked(key) {
		t.Fatal("到达锁定到期时间后应解除锁定")
	}
	l.fail(key)
	if l.locked(key) {
		t.Fatal("锁定到期后的第一次失败不应立即重新锁定（计数应已清零）")
	}
}

type lockoutTestServer struct {
	srv    *Server
	url    string
	clock  *fakeLoginClock
	checks atomic.Int64 // login 真正跑凭据校验（bcrypt / LDAP）的次数
}

func newLockoutTestServer(t *testing.T, opts Options) *lockoutTestServer {
	t.Helper()
	st := openExtTestStore(t)
	if _, err := Bootstrap(context.Background(), st, "admin", "admin-password-123"); err != nil {
		t.Fatalf("bootstrap: %v", err)
	}
	box, err := secret.NewBox(make([]byte, 32))
	if err != nil {
		t.Fatalf("new box: %v", err)
	}
	opts.DataDir = t.TempDir()
	ls := &lockoutTestServer{clock: &fakeLoginClock{t: time.Date(2026, 11, 15, 10, 0, 0, 0, time.UTC)}}
	ls.srv = New(st, box, opts, slog.New(slog.NewTextHandler(io.Discard, nil)))
	ls.srv.limiter.now = ls.clock.Now
	ls.srv.credentialCheckHook = func() { ls.checks.Add(1) }
	ts := httptest.NewServer(ls.srv.Handler())
	t.Cleanup(ts.Close)
	ls.url = ts.URL
	return ls
}

// login 发一次网页登录，返回状态码与错误 code（成功时为空）。测试服务器的直连对端是
// 回环地址（可信代理），XFF 会被采信，用它模拟来源 IP。
func (ls *lockoutTestServer) login(t *testing.T, ip, username, password string) (int, string) {
	t.Helper()
	body, _ := json.Marshal(map[string]string{"username": username, "password": password})
	req, err := http.NewRequest(http.MethodPost, ls.url+"/api/auth/login", bytes.NewReader(body))
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Forwarded-For", ip)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("登录请求失败：%v", err)
	}
	defer resp.Body.Close()
	var e struct {
		Code string `json:"code"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&e)
	return resp.StatusCode, e.Code
}

// 锁定期内：错误密码与正确密码都在凭据校验之前被拒（不跑 bcrypt / LDAP），
// 且这些被拒的尝试继续计入按 IP 的失败限流。
func TestLockedLoginRejectsBeforeCredentialCheckAndCountsIP(t *testing.T) {
	const ipLimit = 8
	ls := newLockoutTestServer(t, Options{LoginIPLimit: ipLimit, LoginIPWindow: 15 * time.Minute})
	const ip = "203.0.113.50"

	for i := range maxFails {
		if code, _ := ls.login(t, ip, "admin", "wrong-password"); code != http.StatusUnauthorized {
			t.Fatalf("第 %d 次错误密码应 401，得到 %d", i+1, code)
		}
	}
	if got := ls.checks.Load(); got != maxFails {
		t.Fatalf("锁定前每次尝试都应校验凭据：%d 次，期望 %d", got, maxFails)
	}
	// 锁定期内：错误、正确密码都 429 auth.too_many_attempts，且不再跑凭据校验。
	for _, pw := range []string{"wrong-password", "admin-password-123", "wrong-password"} {
		code, errCode := ls.login(t, ip, "admin", pw)
		if code != http.StatusTooManyRequests || errCode != codeAuthTooManyAttempts {
			t.Fatalf("锁定期内（密码 %q）应 429 %s，得到 %d %q", pw, codeAuthTooManyAttempts, code, errCode)
		}
	}
	if got := ls.checks.Load(); got != maxFails {
		t.Fatalf("锁定期内不应再跑凭据校验：累计 %d 次，期望仍为 %d", got, maxFails)
	}
	// IP 失败计数 = 5 次错误密码 + 3 次锁定期内的尝试 = 8，已达 IP 上限：
	// 同一 IP 换个用户名也被 IP 限流拒绝，说明锁定期内的尝试计入了 IP 限流。
	if code, errCode := ls.login(t, ip, "someone-else", "whatever"); code != http.StatusTooManyRequests || errCode != codeAuthIPRateLimited {
		t.Fatalf("锁定期内的尝试应计入 IP 限流：期望 429 %s，得到 %d %q", codeAuthIPRateLimited, code, errCode)
	}
	if got := ls.checks.Load(); got != maxFails {
		t.Fatalf("IP 限流拒绝也不应跑凭据校验：累计 %d 次", got)
	}
}

// 锁定期内被拒的尝试不续期：初次锁定到期后，正确密码即可登录。
func TestLockedAttemptDoesNotExtendLock(t *testing.T) {
	ls := newLockoutTestServer(t, Options{})
	const ip = "203.0.113.90"

	for i := range maxFails {
		if code, _ := ls.login(t, ip, "admin", "wrong-password"); code != http.StatusUnauthorized {
			t.Fatalf("第 %d 次错误密码应 401，得到 %d", i+1, code)
		}
	}
	ls.clock.Advance(10 * time.Minute)
	if code, _ := ls.login(t, ip, "admin", "wrong-password"); code != http.StatusTooManyRequests {
		t.Fatalf("锁定期内错误密码应 429，得到 %d", code)
	}
	if code, _ := ls.login(t, ip, "admin", "admin-password-123"); code != http.StatusTooManyRequests {
		t.Fatalf("锁定期内正确密码也应 429，得到 %d", code)
	}
	ls.clock.Advance(6 * time.Minute) // 已越过初次锁定的到期时间（t+15m）
	if code, _ := ls.login(t, ip, "admin", "admin-password-123"); code != http.StatusOK {
		t.Fatalf("初次锁定到期后正确密码应登录成功（锁定被续期了才会 429），得到 %d", code)
	}
}
