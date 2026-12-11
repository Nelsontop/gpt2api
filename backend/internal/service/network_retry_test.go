package service

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/kleinai/backend/internal/model"
)

// 2026-12-11 出口代理抖动实测的三类失败里的前两类：网络层瞬时故障。
// 这些报文在本次改动前全部落进 retryableProviderError 的 return false，
// 一次抖动就直接失败，随后 markProviderFailed 把账号打进冷却。
func TestRetryableProviderErrorNetworkTransients(t *testing.T) {
	cases := []struct {
		name string
		msg  string
	}{
		{
			name: "tls handshake timeout",
			msg:  `refresh OAuth access_token failed: Post "https://auth.openai.com/oauth/token": net/http: TLS handshake timeout`,
		},
		{
			name: "connection reset by peer",
			msg:  `gpt image2 web requirements: Get "https://chatgpt.com/backend-api/me": read tcp 172.24.0.1:20971->chatgpt.com:443: read: connection reset by peer`,
		},
		{
			name: "i/o timeout",
			msg:  `dial tcp 172.24.0.1:20971: i/o timeout`,
		},
		{
			name: "no such host",
			msg:  `dial tcp: lookup chatgpt.com: no such host`,
		},
		{
			name: "connection refused",
			msg:  `dial tcp 127.0.0.1:20971: connect: connection refused`,
		},
		{
			name: "temporary failure in name resolution",
			msg:  `dial tcp: lookup auth.openai.com: temporary failure in name resolution`,
		},
		{
			name: "use of closed network connection",
			msg:  `read tcp 172.24.0.1:20971->chatgpt.com:443: use of closed network connection`,
		},
		{
			name: "client timeout awaiting headers",
			msg:  `Post "https://auth.openai.com/oauth/token": context deadline exceeded (Client.Timeout exceeded while awaiting headers)`,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := errors.New(c.msg)
			if !isNetworkTransientError(err) {
				t.Fatalf("isNetworkTransientError(%q) = false, want true", c.msg)
			}
			if !retryableProviderError(err) {
				t.Fatalf("retryableProviderError(%q) = false, want true (network jitter must be retried)", c.msg)
			}
			dec := decideAccountFailure(model.ProviderGPT, err)
			if dec.Action != accountFailureActionTransient {
				t.Fatalf("decideAccountFailure(%q).Action = %v, want accountFailureActionTransient", c.msg, dec.Action)
			}
			if dec.Suspect {
				t.Fatalf("decideAccountFailure(%q).Suspect = true, want false: network jitter must not trip the account breaker", c.msg)
			}
		})
	}
}

// 超时语义：握手 / 等响应头超时 与 业务等待超时 的报文都含 "context deadline exceeded"，
// 但结论必须相反——前者重试（换连接即自愈），后者不重试（上游在排队/算图，重放只烧时长）。
func TestRetryableProviderErrorTimeoutSemantics(t *testing.T) {
	t.Run("handshake timeout beats context deadline exceeded", func(t *testing.T) {
		err := errors.New(`refresh OAuth access_token failed: Post "https://auth.openai.com/oauth/token": tls handshake to auth.openai.com failed: context deadline exceeded (Client.Timeout exceeded while awaiting headers)`)
		if !retryableProviderError(err) {
			t.Fatal("handshake timeout must stay retryable even though the message carries context deadline exceeded")
		}
		dec := decideAccountFailure(model.ProviderGPT, err)
		if dec.Suspect || dec.Action != accountFailureActionTransient {
			t.Fatalf("handshake timeout decision = %+v, want {Suspect:false, Transient}", dec)
		}
	})

	t.Run("wrapped context.DeadlineExceeded does not veto handshake timeout", func(t *testing.T) {
		err := fmt.Errorf("refresh OAuth access_token failed: tls handshake to auth.openai.com failed: %w", context.DeadlineExceeded)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatal("fixture must wrap context.DeadlineExceeded")
		}
		if !retryableProviderError(err) {
			t.Fatal("errors.Is(DeadlineExceeded) must not veto a tls handshake timeout")
		}
	})

	t.Run("business wait timeout stays non-retryable", func(t *testing.T) {
		err := errors.New("gpt image2 web wait: context deadline exceeded")
		if isNetworkTransientError(err) {
			t.Fatal("business wait timeout must not be classified as a network transient error")
		}
		if retryableProviderError(err) {
			t.Fatal("business wait timeout must stay non-retryable")
		}
		dec := decideAccountFailure(model.ProviderGPT, err)
		if dec.Action == accountFailureActionTransient {
			t.Fatalf("business wait timeout must not take the transient branch, got %+v", dec)
		}
		if !dec.Suspect {
			t.Fatalf("business wait timeout should keep the pre-existing suspect/fatal bookkeeping, got %+v", dec)
		}
	})

	t.Run("bare deadline exceeded stays non-retryable", func(t *testing.T) {
		if retryableProviderError(context.DeadlineExceeded) {
			t.Fatal("bare context.DeadlineExceeded must stay non-retryable")
		}
		if retryableProviderError(errors.New("provider call: context deadline exceeded")) {
			t.Fatal("plain context deadline exceeded message must stay non-retryable")
		}
	})

	t.Run("manual cancel stays non-retryable", func(t *testing.T) {
		if retryableProviderError(context.Canceled) {
			t.Fatal("context.Canceled must stay non-retryable")
		}
		if retryableProviderError(errors.New("provider call: context canceled")) {
			t.Fatal("context canceled message must stay non-retryable")
		}
	})
}

// 非网络类错误的既有语义一个字都不许动：401 / 404 / 429 / 断流 / moderation。
func TestRetryableProviderErrorSemanticsUnchanged(t *testing.T) {
	cases := []struct {
		name          string
		err           error
		wantRetryable bool
		wantSuspect   bool
		wantAction    accountFailureAction
	}{
		{
			// gpt.go: fmt.Errorf("gpt image2 %d: %s", status, body) 的真实格式。
			name:          "gpt 401 rotates to another account",
			err:           errors.New("gpt image2 401: unauthorized"),
			wantRetryable: true,
			wantSuspect:   true,
			wantAction:    accountFailureActionTransient,
		},
		{
			name:          "model_not_found is not retryable",
			err:           errors.New("gpt image2 404: model_not_found"),
			wantRetryable: false,
			wantSuspect:   true,
			wantAction:    accountFailureActionFatal,
		},
		{
			name:          "http 429 keeps cooldown semantics",
			err:           errors.New("gpt image2 429: too many requests"),
			wantRetryable: true,
			wantSuspect:   true,
			wantAction:    accountFailureActionFatal,
		},
		{
			name:          "stream read unchanged",
			err:           errors.New("gpt image2 web stream read: unexpected EOF"),
			wantRetryable: true,
			wantSuspect:   false,
			wantAction:    accountFailureActionTransient,
		},
		{
			name:          "safety moderation unchanged",
			err:           errors.New("gpt image2 web moderation: 非常抱歉，该提示可能违反了关于暴力内容的防护限制。如果你认为此判断有误，请重试或修改提示语。"),
			wantRetryable: false,
			wantSuspect:   true,
			wantAction:    accountFailureActionNone,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := retryableProviderError(c.err); got != c.wantRetryable {
				t.Fatalf("retryableProviderError(%q) = %v, want %v", c.err, got, c.wantRetryable)
			}
			dec := decideAccountFailure(model.ProviderGPT, c.err)
			if dec.Suspect != c.wantSuspect {
				t.Fatalf("decideAccountFailure(%q).Suspect = %v, want %v", c.err, dec.Suspect, c.wantSuspect)
			}
			if dec.Action != c.wantAction {
				t.Fatalf("decideAccountFailure(%q).Action = %v, want %v", c.err, dec.Action, c.wantAction)
			}
			if c.wantAction == accountFailureActionFatal && providerCooldown(c.err) <= 0 {
				t.Fatalf("fatal path for %q must keep a positive cooldown", c.err)
			}
		})
	}
}
