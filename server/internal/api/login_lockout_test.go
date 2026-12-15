package api_test

import (
	"fmt"
	"net/http"
	"strconv"
	"testing"

	"github.com/hikariming/dsh-ee/server/internal/api"
)

// 登录失败锁定按（用户名, 来源 IP）计数：攻击者从 IP A 把 admin 打进锁定，只锁住
// A 这一条来源——A 上无论密码对错都 429；合法用户从 IP B 用正确密码照常登录。
// 修前锁是按用户名全局的，任何人用 5 个错误密码就能把 admin 锁死（登录 DoS）。
func TestLoginLockoutFromOneIPDoesNotLockOutOtherIPs(t *testing.T) {
	ts := newLoginRateLimitServer(t, api.Options{})
	const attacker, victim = "203.0.113.10", "198.51.100.200"
	correct := "admin-password-123"

	for i := range 5 {
		if code, body, _ := loginAttempt(t, ts.URL, attacker, "admin", "attacker-guess"); code != http.StatusUnauthorized {
			t.Fatalf("攻击者第 %d 次错误密码应 401，得到 %d：%s", i+1, code, body)
		}
	}
	// 攻击者 IP 上：错误密码、正确密码都被锁定拒绝（锁定不因猜中而放行）。
	for _, pw := range []string{"attacker-guess", correct} {
		code, body, header := loginAttempt(t, ts.URL, attacker, "admin", pw)
		expect(t, "锁定来源上的登录", code, http.StatusTooManyRequests, body)
		checkErr(t, "锁定来源上的登录", body, "失败次数过多，请 15 分钟后再试", "auth.too_many_attempts", map[string]any{"minutes": 15})
		if retry, err := strconv.Atoi(header.Get("Retry-After")); err != nil || retry < 1 || retry > 900 {
			t.Errorf("用户名锁定的 Retry-After 应是 1..900 的秒数，得到 %q（%v）", header.Get("Retry-After"), err)
		}
	}
	// 合法用户从另一个 IP 登录：不受攻击者造成的锁定影响。
	if code, body, _ := loginAttempt(t, ts.URL, victim, "admin", correct); code != http.StatusOK {
		t.Fatalf("其它 IP 上的正确密码应登录成功，得到 %d：%s", code, body)
	}
	// 合法用户登录成功只清掉自己那条（用户名, IP）的计数，攻击者那条仍锁着。
	if code, body, _ := loginAttempt(t, ts.URL, attacker, "admin", correct); code != http.StatusTooManyRequests {
		t.Fatalf("别的来源登录成功不应解除攻击者来源的锁定，得到 %d：%s", code, body)
	}
}

// 攻击者轮换出口 IP 也无法把合法用户的来源锁住：每个 IP 各自计数，均未到阈值。
func TestLoginLockoutRotatingIPsCannotLockVictim(t *testing.T) {
	ts := newLoginRateLimitServer(t, api.Options{})
	for i := range 20 {
		ip := fmt.Sprintf("203.0.113.%d", 20+i)
		if code, body, _ := loginAttempt(t, ts.URL, ip, "admin", "attacker-guess"); code != http.StatusUnauthorized {
			t.Fatalf("第 %d 次错误密码应 401，得到 %d：%s", i+1, code, body)
		}
	}
	if code, body, _ := loginAttempt(t, ts.URL, "198.51.100.201", "admin", "admin-password-123"); code != http.StatusOK {
		t.Fatalf("合法用户应能登录，得到 %d：%s", code, body)
	}
}
