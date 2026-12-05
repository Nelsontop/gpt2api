package service

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/kleinai/backend/internal/model"
	"github.com/kleinai/backend/internal/repo"
)

func TestIsStreamReadError(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"bare stream read", errors.New("stream read: unexpected EOF"), true},
		{"web stream read", errors.New("gpt image2 web stream read: unexpected EOF"), true},
		{"codex stream read", errors.New("gpt image2 (web )stream read: unexpected EOF"), true},
		{"stream decode", errors.New("gpt image2 stream decode: unexpected EOF"), true},
		{"wrapped stream read", errors.New("provider call: gpt image2 web stream read: unexpected EOF"), true},
		{"http 401", errors.New("gpt 401: unauthorized"), false},
		{"model not found", errors.New("gpt 404: model_not_found"), false},
		{"nil error", nil, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := isStreamReadError(c.err); got != c.want {
				t.Fatalf("isStreamReadError(%v) = %v, want %v", c.err, got, c.want)
			}
		})
	}
}

// 断流仍然要可重试（既有语义），但不再升级成账号故障：账号记账改走 transient 分支。
func TestStreamReadErrorStaysRetryable(t *testing.T) {
	if !retryableProviderError(errors.New("gpt image2 web stream read: unexpected EOF")) {
		t.Fatal("expected stream read error to stay retryable")
	}
	// 401 语义未改：仍然按"换账号重试"处理（不是断流同账号重试），这里只锁住不被新逻辑吞掉。
	if !retryableProviderError(errors.New("gpt 401: unauthorized")) {
		t.Fatal("expected http 401 to stay retryable via account rotation")
	}
	if retryableProviderError(errors.New("gpt 400: bad request")) {
		t.Fatal("expected plain 400 to stay non-retryable")
	}
}

// 断流是链路抖动（HTTP 200 头已到、正文被掐断），不是账号故障：
// 必须走 transient 分支（只记 last_error），不能走 fatal 分支（MarkSuspect + 冷却），
// 否则单账号池会被一次 unexpected EOF 熔断（雪崩）。
func TestDecideAccountFailureStreamIsTransientNotFatal(t *testing.T) {
	streamErrs := []error{
		errors.New("stream read: unexpected EOF"),
		errors.New("gpt image2 web stream read: unexpected EOF"),
		errors.New("gpt image2 stream decode: unexpected EOF"),
		errors.New("provider call: gpt image2 web stream read: unexpected EOF"),
	}
	for _, err := range streamErrs {
		if !streamErrorIsTransient(err) {
			t.Fatalf("streamErrorIsTransient(%q) = false, want true", err)
		}
		dec := decideAccountFailure(model.ProviderGPT, err)
		if dec.Action != accountFailureActionTransient {
			t.Fatalf("decideAccountFailure(%q).Action = %v, want accountFailureActionTransient", err, dec.Action)
		}
		if dec.Suspect {
			t.Fatalf("decideAccountFailure(%q).Suspect = true, want false: stream break must not MarkSuspect on a single-account pool", err)
		}
	}
}

// 非断流错误的账号记账语义必须保持现状（401 / 风控 403 / 用量受限 / 429 / moderation）。
func TestDecideAccountFailureKeepsExistingSemantics(t *testing.T) {
	const moderation = "非常抱歉，该提示可能违反了关于暴力内容的防护限制。如果你认为此判断有误，请重试或修改提示语。"
	const webChallenge = `gpt image2 web bootstrap 403: <html><head><meta name="viewport" content="width=device-width, initial-scale=1" /></head></html>`
	cases := []struct {
		name        string
		err         error
		wantSuspect bool
		wantAction  accountFailureAction
	}{
		// 401 用生产真实格式（gpt.go: fmt.Errorf("gpt image2 %d: %s", status, body)）。
		{"gpt 401", errors.New("gpt image2 401: unauthorized"), true, accountFailureActionTransient},
		{"gpt web poll 401 token_revoked", errors.New(`gpt image2 web poll 401: {"error":{"message":"Encountered invalidated oauth token for user, failing request","code":"token_revoked"},"status":401}`), true, accountFailureActionTransient},
		{"gpt web challenge 403", errors.New(webChallenge), true, accountFailureActionTransient},
		{"usage limit reached", errors.New(`gpt image2: {"error":{"type":"usage_limit_reached"}}`), true, accountFailureActionQuota},
		{"http 429", errors.New("gpt image2: http 429 too many requests"), true, accountFailureActionFatal},
		{"unclassified 5xx", errors.New("gpt image2: http 500 internal server error"), true, accountFailureActionFatal},
		{"safety moderation", errors.New("gpt image2: " + moderation), true, accountFailureActionNone},
		{"nil error", nil, false, accountFailureActionNone},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dec := decideAccountFailure(model.ProviderGPT, c.err)
			if dec.Suspect != c.wantSuspect {
				t.Fatalf("Suspect = %v, want %v", dec.Suspect, c.wantSuspect)
			}
			if dec.Action != c.wantAction {
				t.Fatalf("Action = %v, want %v", dec.Action, c.wantAction)
			}
		})
	}
}

// 断流重试预算：首发 + 2 次重试 = 共 3 次尝试，每次新建连接。
func TestStreamRetryBudgetIsThreeAttempts(t *testing.T) {
	want := map[int]bool{1: true, 2: true, 3: false, 4: false}
	attempts := 0
	for streamAttempt := 1; ; streamAttempt++ {
		attempts++
		if !streamRetryAllowed(streamAttempt) {
			break
		}
		if streamAttempt > 10 { // 防御：预算被改成无穷时不要死循环
			t.Fatalf("stream retry budget is unbounded, streamRetryMax=%d", streamRetryMax)
		}
	}
	if attempts != 3 {
		t.Fatalf("total stream attempts = %d, want 3 (1 initial + streamRetryMax retries)", attempts)
	}
	for streamAttempt, expected := range want {
		if got := streamRetryAllowed(streamAttempt); got != expected {
			t.Fatalf("streamRetryAllowed(%d) = %v, want %v", streamAttempt, got, expected)
		}
	}
	if streamRetryMax != 2 {
		t.Fatalf("streamRetryMax = %d, want 2", streamRetryMax)
	}
}

// 断流终态是否终止外层账号轮换：只有「断流 + 池中没有其它可用账号」才停。
// 断流 + 有其它账号 → 继续轮换；非断流错误（401/429）与 nil → 不改既有轮换语义。
func TestShouldAbortRotationOnStream(t *testing.T) {
	cases := []struct {
		name            string
		err             error
		hasOtherAccount bool
		want            bool
	}{
		{"stream read, no other account", errors.New("gpt image2 web stream read: unexpected EOF"), false, true},
		{"stream decode, no other account", errors.New("gpt image2 stream decode: unexpected EOF"), false, true},
		{"wrapped stream read, no other account", errors.New("provider call: gpt image2 web stream read: unexpected EOF"), false, true},
		{"stream read, other account available", errors.New("gpt image2 web stream read: unexpected EOF"), true, false},
		{"gpt 401, no other account", errors.New("gpt image2 401: unauthorized"), false, false},
		{"http 429, no other account", errors.New("gpt image2: http 429 too many requests"), false, false},
		{"http 500, no other account", errors.New("gpt image2: http 500 internal server error"), false, false},
		{"nil error, no other account", nil, false, false},
		{"nil error, other account available", nil, true, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := shouldAbortRotationOnStream(c.err, c.hasOtherAccount); got != c.want {
				t.Fatalf("shouldAbortRotationOnStream(%v, hasOther=%v) = %v, want %v",
					c.err, c.hasOtherAccount, got, c.want)
			}
		})
	}
}

// HasOtherAccount 只读缓存桶（桶已由 repo.AvailableByProvider 过滤过可用性），
// 这里用「新鲜桶 + 空 DB 的 repo」构造，不触发任何 SQL，锁住按 ID 排除与空桶语义。
func TestHasOtherAccount(t *testing.T) {
	newPool := func(items ...*model.Account) *AccountPool {
		p := NewAccountPool(repo.NewAccountRepo(nil), nil, time.Minute)
		p.buckets[model.ProviderGPT] = &providerBucket{loadedAt: time.Now(), items: items}
		return p
	}
	cases := []struct {
		name      string
		pool      *AccountPool
		excludeID uint64
		want      bool
	}{
		{"single account excluded", newPool(&model.Account{ID: 7}), 7, false},
		{"single account, different exclude id", newPool(&model.Account{ID: 7}), 99, true},
		{"two accounts, one excluded", newPool(&model.Account{ID: 7}, &model.Account{ID: 8}), 7, true},
		{"only nil entries", newPool(nil), 7, false},
		{"empty bucket", newPool(), 7, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := c.pool.HasOtherAccount(context.Background(), model.ProviderGPT, c.excludeID); got != c.want {
				t.Fatalf("HasOtherAccount(provider=%s, exclude=%d) = %v, want %v",
					model.ProviderGPT, c.excludeID, got, c.want)
			}
		})
	}
}
