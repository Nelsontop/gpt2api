package service

import (
	"context"
	"errors"
	"testing"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/kleinai/backend/internal/provider"
)

// resetStreamBreakStatsForTest 把三个断流计数归零。
// 计数器是包级全局量、用例间共享，不清零断言就会依赖用例执行顺序。
// 只存在于测试文件里：生产代码不引用它，也不需要为测试留任何 hook。
func resetStreamBreakStatsForTest() {
	streamBreakTotal.Store(0)
	streamRetryTotal.Store(0)
	streamBreakGiveupTotal.Store(0)
}

// assertStats 比对一次完整快照（三个键都必须命中，缺键或多值都算失败）。
func assertStats(t *testing.T, want map[string]int64) map[string]int64 {
	t.Helper()
	got := StreamBreakStats()
	if len(got) != 3 {
		t.Fatalf("StreamBreakStats() 键数量 = %d, want 3 (got %v)", len(got), got)
	}
	for k, v := range want {
		if got[k] != v {
			t.Fatalf("StreamBreakStats()[%q] = %d, want %d (full=%v)", k, got[k], v, got)
		}
	}
	return got
}

// 表驱动：三个计数器只增不减；每一步的累计值都要精确等于预期。
func TestStreamBreakStatsCountersOnlyIncrease(t *testing.T) {
	resetStreamBreakStatsForTest()
	t.Cleanup(resetStreamBreakStatsForTest)

	cases := []struct {
		name string
		act  func()
		want map[string]int64
	}{
		{
			name: "初始状态全为 0",
			act:  func() {},
			want: map[string]int64{
				streamBreakTotalKey:       0,
				streamRetryTotalKey:       0,
				streamBreakGiveupTotalKey: 0,
			},
		},
		{
			name: "命中一次断流",
			act:  noteStreamBreak,
			want: map[string]int64{
				streamBreakTotalKey:       1,
				streamRetryTotalKey:       0,
				streamBreakGiveupTotalKey: 0,
			},
		},
		{
			name: "发起一次同账号重试",
			act:  noteStreamRetry,
			want: map[string]int64{
				streamBreakTotalKey:       1,
				streamRetryTotalKey:       1,
				streamBreakGiveupTotalKey: 0,
			},
		},
		{
			name: "第二次断流命中",
			act:  noteStreamBreak,
			want: map[string]int64{
				streamBreakTotalKey:       2,
				streamRetryTotalKey:       1,
				streamBreakGiveupTotalKey: 0,
			},
		},
		{
			name: "第二次重试 + 第三次断流（预算用尽）",
			act: func() {
				noteStreamRetry()
				noteStreamBreak()
				noteStreamBreakGiveup()
			},
			want: map[string]int64{
				streamBreakTotalKey:       3,
				streamRetryTotalKey:       2,
				streamBreakGiveupTotalKey: 1,
			},
		},
		{
			name: "再来一轮同类事件：只会继续变大",
			act: func() {
				noteStreamBreak()
				noteStreamRetry()
				noteStreamBreak()
				noteStreamRetry()
				noteStreamBreak()
				noteStreamBreakGiveup()
			},
			want: map[string]int64{
				streamBreakTotalKey:       6,
				streamRetryTotalKey:       4,
				streamBreakGiveupTotalKey: 2,
			},
		},
	}

	prev := map[string]int64{
		streamBreakTotalKey:       0,
		streamRetryTotalKey:       0,
		streamBreakGiveupTotalKey: 0,
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			c.act()
			got := assertStats(t, c.want)
			for k, v := range prev {
				if got[k] < v {
					t.Fatalf("计数器 %q 回退：%d → %d（必须只增不减）", k, v, got[k])
				}
			}
			// giveup 与 retry 都在对应断流之后发生，快照里不应倒挂。
			if got[streamRetryTotalKey] > got[streamBreakTotalKey] {
				t.Fatalf("retry=%d 大于 break=%d，快照倒挂", got[streamRetryTotalKey], got[streamBreakTotalKey])
			}
			if got[streamBreakGiveupTotalKey] > got[streamBreakTotalKey] {
				t.Fatalf("giveup=%d 大于 break=%d，快照倒挂", got[streamBreakGiveupTotalKey], got[streamBreakTotalKey])
			}
			for k, v := range got {
				prev[k] = v
			}
		})
	}
}

// 访问器返回的是快照（clone），不是内部 map 本身：改返回值不能污染下一次读取。
func TestStreamBreakStatsReturnsSnapshotClone(t *testing.T) {
	resetStreamBreakStatsForTest()
	t.Cleanup(resetStreamBreakStatsForTest)

	noteStreamBreak()
	noteStreamRetry()
	noteStreamBreakGiveup()

	first := assertStats(t, map[string]int64{
		streamBreakTotalKey:       1,
		streamRetryTotalKey:       1,
		streamBreakGiveupTotalKey: 1,
	})
	// 篡改快照
	first[streamBreakTotalKey] = 999999
	first[streamRetryTotalKey] = -1
	first["injected_key"] = 42
	delete(first, streamBreakGiveupTotalKey)

	second := StreamBreakStats()
	assertStats(t, map[string]int64{
		streamBreakTotalKey:       1,
		streamRetryTotalKey:       1,
		streamBreakGiveupTotalKey: 1,
	})
	if _, ok := second["injected_key"]; ok {
		t.Fatalf("访问器返回了内部 map：注入的键出现在下一次快照里 %v", second)
	}

	// 两次调用必须是两份独立 map（改一份不影响另一份）。
	first[streamBreakTotalKey] = 7
	if second[streamBreakTotalKey] != 1 {
		t.Fatalf("两次访问器调用共享了同一份 map：first 改动影响了 second %v", second)
	}
}

// 键名是外部监控/接口的契约，表驱动锁死。
func TestStreamBreakStatsExactKeys(t *testing.T) {
	resetStreamBreakStatsForTest()
	t.Cleanup(resetStreamBreakStatsForTest)

	cases := []struct{ key, want string }{
		{key: "stream_break_total", want: "stream_break_total"},
		{key: "stream_retry_total", want: "stream_retry_total"},
		{key: "stream_break_giveup_total", want: "stream_break_giveup_total"},
	}
	got := StreamBreakStats()
	for _, c := range cases {
		if _, ok := got[c.want]; !ok {
			t.Fatalf("缺少计数键 %q（当前 %v）", c.want, got)
		}
	}
	if len(got) != len(cases) {
		t.Fatalf("计数键数量 = %d, want %d（当前 %v）", len(got), len(cases), got)
	}
}

// streamBreakFakeProvider 按调用次序返回预设错误，nil 表示成功；
// 用来真正驱动 callProviderWithStreamRetry 的重试分支（而不是只测计数器 helper）。
type streamBreakFakeProvider struct {
	calls int
	errs  []error
}

func (f *streamBreakFakeProvider) Name() string { return "gpt" }

func (f *streamBreakFakeProvider) Generate(_ context.Context, req *provider.Request) (*provider.Result, error) {
	f.calls++
	if f.calls <= len(f.errs) && f.errs[f.calls-1] != nil {
		return nil, f.errs[f.calls-1]
	}
	return &provider.Result{TaskID: req.TaskID}, nil
}

var errTestStreamBreak = errors.New("gpt image2 web stream read: unexpected EOF")

// 表驱动覆盖重试分支的四种走向：首发成功 / 断流后恢复 / 3 次全断流 / 非断流错误。
// 断言调用次数与三个计数，等价于把"同账号共 3 次尝试"和"每命中一次断流都计数"锁进单测。
func TestCallProviderWithStreamRetryBranchAndCounters(t *testing.T) {
	cases := []struct {
		name       string
		errs       []error
		wantCalls  int
		wantBreak  int64
		wantRetry  int64
		wantGiveup int64
		wantErr    bool
		wantOut    bool
	}{
		{
			name:      "首发成功不计数",
			errs:      nil,
			wantCalls: 1,
			wantOut:   true,
		},
		{
			name:      "断流一次后第二次成功",
			errs:      []error{errTestStreamBreak, nil},
			wantCalls: 2,
			wantBreak: 1,
			wantRetry: 1,
			wantOut:   true,
		},
		{
			name:       "三次全断流：2 次重试后放弃",
			errs:       []error{errTestStreamBreak, errTestStreamBreak, errTestStreamBreak, errTestStreamBreak},
			wantCalls:  3,
			wantBreak:  3,
			wantRetry:  2,
			wantGiveup: 1,
			wantErr:    true,
		},
		{
			name:      "非断流错误不重试也不计数",
			errs:      []error{errors.New("gpt 401: unauthorized")},
			wantCalls: 1,
			wantErr:   true,
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			resetStreamBreakStatsForTest()
			t.Cleanup(resetStreamBreakStatsForTest)

			prov := &streamBreakFakeProvider{errs: c.errs}
			out, err := callProviderWithStreamRetry(
				context.Background(),
				prov,
				&provider.Request{TaskID: "task-stream-metric"},
				time.Second,
				zap.NewNop(),
				42,
				1,
			)

			if prov.calls != c.wantCalls {
				t.Fatalf("上游调用次数 = %d, want %d", prov.calls, c.wantCalls)
			}
			if c.wantErr && err == nil {
				t.Fatal("期望返回错误，实际 nil")
			}
			if !c.wantErr && err != nil {
				t.Fatalf("期望无错误，实际 %v", err)
			}
			if c.wantOut && out == nil {
				t.Fatal("期望返回结果，实际 nil")
			}
			if !c.wantOut && out != nil {
				t.Fatalf("期望无结果，实际 %+v", out)
			}
			if c.wantErr && c.wantGiveup > 0 && !isStreamReadError(err) {
				t.Fatalf("放弃时应把断流原样上抛，实际 %v", err)
			}
			assertStats(t, map[string]int64{
				streamBreakTotalKey:       c.wantBreak,
				streamRetryTotalKey:       c.wantRetry,
				streamBreakGiveupTotalKey: c.wantGiveup,
			})
		})
	}
}

// numericFieldEquals 比较 zap 日志字段（int64 / uint64 / int）与期望的整数。
func numericFieldEquals(got any, want int64) bool {
	switch v := got.(type) {
	case int64:
		return v == want
	case uint64:
		return v == uint64(want)
	case int:
		return int64(v) == want
	}
	return false
}

// 日志必须自带累计量：真机回归时"日志没出现"才能被判定成"分支没走到"，
// 而不是"走到了但没埋点"。
func TestStreamRetryLogCarriesCounters(t *testing.T) {
	resetStreamBreakStatsForTest()
	t.Cleanup(resetStreamBreakStatsForTest)

	core, logs := observer.New(zap.WarnLevel)
	prov := &streamBreakFakeProvider{errs: []error{errTestStreamBreak, errTestStreamBreak, errTestStreamBreak}}

	_, _ = callProviderWithStreamRetry(
		context.Background(),
		prov,
		&provider.Request{TaskID: "task-stream-log"},
		2*time.Second,
		zap.New(core),
		42,
		1,
	)

	entries := logs.All()
	if len(entries) != 2 {
		t.Fatalf("重试日志条数 = %d, want 2（3 次尝试只应有 2 次重试）", len(entries))
	}
	wantBreaks := []int64{1, 2}
	wantRetries := []int64{1, 2}
	for i, e := range entries {
		if e.Message != "provider stream broken, retrying same account" {
			t.Fatalf("第 %d 条日志消息 = %q", i, e.Message)
		}
		if e.Level != zap.WarnLevel {
			t.Fatalf("第 %d 条日志级别 = %v, want warn", i, e.Level)
		}
		ctxMap := e.ContextMap()
		for field, want := range map[string]int64{
			streamBreakTotalKey:       wantBreaks[i],
			streamRetryTotalKey:       wantRetries[i],
			streamBreakGiveupTotalKey: 0,
			"account_id":              42,
			"attempt":                 1,
			"stream_attempt":          int64(i + 1),
		} {
			if !numericFieldEquals(ctxMap[field], want) {
				t.Fatalf("第 %d 条日志字段 %q = %v (%T), want %d (fields=%v)",
					i, field, ctxMap[field], ctxMap[field], want, ctxMap)
			}
		}
	}
}
