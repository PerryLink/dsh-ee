package api

import (
	"context"
	"sync"
	"testing"
	"time"
)

func fixedUsage(n int64) func(context.Context) (int64, error) {
	return func(context.Context) (int64, error) { return n, nil }
}

// TestLLMInflightReadsUsageOutsideLock 覆盖评审意见 1：读用量（线上是两次 SUM 查询）
// 不在任何锁里。账号 1 的读用量被卡住时，其它账号、甚至同一账号的另一条请求都能完成准入；
// 卡住期间账号 1 所在分片的锁也能立刻拿到。
func TestLLMInflightReadsUsageOutsideLock(t *testing.T) {
	var f llmInflight
	entered := make(chan struct{})
	unblock := make(chan struct{})
	slowRead := func(context.Context) (int64, error) {
		close(entered)
		<-unblock
		return 0, nil
	}
	done := make(chan error, 1)
	go func() {
		lease, rej, err := f.acquire(context.Background(), 1, 4,
			[]llmQuotaCheck{{id: 1, limit: 1000, read: slowRead}}, 100)
		if err == nil && rej != nil {
			err = context.Canceled
		}
		lease.release()
		done <- err
	}()
	<-entered

	sh := f.shard(1)
	locked := make(chan struct{})
	go func() { sh.mu.Lock(); sh.mu.Unlock(); close(locked) }() //nolint:staticcheck // 只探测锁是否空闲
	select {
	case <-locked:
	case <-time.After(2 * time.Second):
		t.Fatal("读用量期间分片锁被占着：说明在持锁查库")
	}

	for _, user := range []int64{1, 2, 1 + llmInflightShards} { // 同账号、不同账号、同分片不同账号
		ok := make(chan struct{})
		go func() {
			lease, rej, err := f.acquire(context.Background(), user, 4,
				[]llmQuotaCheck{{id: user, limit: 1000, read: fixedUsage(0)}, {token: true, id: user, limit: 1000, read: fixedUsage(0)}}, 100)
			if err != nil || rej != nil {
				t.Errorf("账号 %d 准入失败：%v %+v", user, err, rej)
			}
			lease.release()
			close(ok)
		}()
		select {
		case <-ok:
		case <-time.After(2 * time.Second):
			t.Fatalf("账号 %d 的准入被账号 1 卡住的读用量阻塞", user)
		}
	}
	close(unblock)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	for i := range f.shards {
		if n := len(f.shards[i].users) + len(f.shards[i].toks); n != 0 {
			t.Fatalf("全部释放后分片 %d 仍有 %d 个条目", i, n)
		}
	}
}

// TestLLMInflightReleaseRaceIsConservative 覆盖「锁外读用量」的残余竞态：请求 A 已拿到
// 旧用量快照后，请求 B 记账并释放预留。A 读到的是记账前的旧用量，但 B 释放的预留会通过
// released 增量计入，A 不会因此多放行。
func TestLLMInflightReleaseRaceIsConservative(t *testing.T) {
	var f llmInflight
	// B 先拿到 900 的预留。
	b, rej, err := f.acquire(context.Background(), 7, 0, []llmQuotaCheck{{id: 7, limit: 1000, read: fixedUsage(0)}}, 900)
	if err != nil || rej != nil {
		t.Fatalf("B 准入失败：%v %+v", err, rej)
	}
	// A 读用量时（锁外）B 完成：实际用量 900 已记账、随后释放预留；A 读到的仍是旧值 0。
	readA := func(context.Context) (int64, error) {
		b.release()
		return 0, nil
	}
	_, rej, err = f.acquire(context.Background(), 7, 0, []llmQuotaCheck{{id: 7, limit: 1000, read: readA}}, 200)
	if err != nil {
		t.Fatal(err)
	}
	if rej == nil {
		t.Fatal("A 读到旧用量且 B 的预留已释放：仍应把 B 的预留计入并拒绝（0+900+200 > 1000）")
	}
	// 之后的新请求按真实用量（900 已记账）判定，released 增量不再计入。
	_, rej, _ = f.acquire(context.Background(), 7, 0, []llmQuotaCheck{{id: 7, limit: 1000, read: fixedUsage(900)}}, 100)
	if rej != nil {
		t.Fatalf("900+100 ≤ 1000 应放行：%+v", rej)
	}
}

// TestLLMInflightCapAndRollback 覆盖并发闸计数与准入失败的回滚：额度拒绝不占名额、不留预留。
func TestLLMInflightCapAndRollback(t *testing.T) {
	var f llmInflight
	check := []llmQuotaCheck{{id: 3, limit: 1000, read: fixedUsage(0)}}
	var leases []*llmQuotaLease
	for i := 0; i < 2; i++ {
		l, rej, _ := f.acquire(context.Background(), 3, 2, check, 100)
		if rej != nil {
			t.Fatalf("第 %d 个应放行：%+v", i+1, rej)
		}
		leases = append(leases, l)
	}
	if _, rej, _ := f.acquire(context.Background(), 3, 2, check, 100); rej == nil || rej.code != "rate_limit_exceeded" {
		t.Fatalf("超过并发上限应 rate_limit_exceeded，得到 %+v", rej)
	}
	// 0 = 关闭并发闸。
	l, rej, _ := f.acquire(context.Background(), 3, 0, check, 100)
	if rej != nil {
		t.Fatalf("并发闸关闭时应放行：%+v", rej)
	}
	leases = append(leases, l)
	// 额度拒绝（令牌额度不足）要回滚账号侧的名额与预留。
	if _, rej, _ := f.acquire(context.Background(), 3, 0, append(check, llmQuotaCheck{token: true, id: 9, limit: 10, read: fixedUsage(0)}), 100); rej == nil {
		t.Fatal("令牌额度装不下应拒绝")
	}
	var wg sync.WaitGroup
	for _, l := range leases {
		wg.Add(1)
		go func() { defer wg.Done(); l.release(); l.release() }()
	}
	wg.Wait()
	for i := range f.shards {
		if n := len(f.shards[i].users) + len(f.shards[i].toks); n != 0 {
			t.Fatalf("全部释放后分片 %d 仍有 %d 个条目", i, n)
		}
	}
}
