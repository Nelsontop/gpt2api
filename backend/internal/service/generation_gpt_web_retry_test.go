package service

import (
	"errors"
	"testing"

	"github.com/kleinai/backend/internal/model"
)

func TestGPTWebChallengeIsRetryable(t *testing.T) {
	err := errors.New(`gpt image2 web bootstrap 403: <html><head><meta name="viewport" content="width=device-width, initial-scale=1" /></head></html>`)

	if !retryableProviderError(err) {
		t.Fatal("expected gpt web challenge to be retryable")
	}
}

func TestGPTWebChallengeIsTransientPathError(t *testing.T) {
	err := errors.New(`gpt image2 web bootstrap 403: <html><head><meta name="viewport" content="width=device-width, initial-scale=1" /></head></html>`)

	if !isTransientProviderPathError(model.ProviderGPT, err) {
		t.Fatal("expected gpt web challenge to be treated as transient path error")
	}
}

func TestGPTWebChallengeHasNoCooldown(t *testing.T) {
	err := errors.New(`gpt image2 web bootstrap 403: <html><head><meta name="viewport" content="width=device-width, initial-scale=1" /></head></html>`)

	if got := providerCooldown(err); got != 0 {
		t.Fatalf("expected zero cooldown for gpt web challenge, got %s", got)
	}
}

func TestUserFacingGenerationErrorForGPTWebChallenge(t *testing.T) {
	got := userFacingGenerationError(`provider call: gpt image2 web bootstrap 403: <html><head><meta name="viewport" content="width=device-width, initial-scale=1" /></head></html>`)

	want := "ChatGPT Web 触发风控挑战，请更换可用代理或账号后再试"
	if got != want {
		t.Fatalf("expected %q, got %q", want, got)
	}
}

func TestUserFacingGenerationErrorForGPTSafetyModeration(t *testing.T) {
	const cnModeration = "非常抱歉，该提示可能违反了关于暴力内容的防护限制。如果你认为此判断有误，请重试或修改提示语。"
	cases := []struct {
		name   string
		reason string
	}{
		{"codex route", "provider call: gpt image2: " + cnModeration},
		{"web route", "provider call: gpt image2 web moderation: " + cnModeration},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := userFacingGenerationError(c.reason)
			if got != cnModeration {
				t.Fatalf("expected original moderation text %q, got %q", cnModeration, got)
			}
		})
	}
}

func TestGPTSafetyModerationIsNotRetryable(t *testing.T) {
	err := errors.New(`gpt image2 web moderation: 非常抱歉，该提示可能违反了关于暴力内容的防护限制。如果你认为此判断有误，请重试或修改提示语。`)

	if retryableProviderError(err) {
		t.Fatal("expected gpt safety moderation to be non-retryable")
	}
}

func TestGPTWebPoll401IsAuthRetryable(t *testing.T) {
	// provider 一旦把轮询阶段的 401（token_revoked）上抛，调度层应把它
	// 当作可轮换重试的账号级鉴权失败，而不是当作"返回 0 张图"。
	err := errors.New(`gpt image2 web poll 401: {"error":{"message":"Encountered invalidated oauth token for user, failing request","code":"token_revoked"},"status":401}`)

	if !isGPTAuth401Error(err) {
		t.Fatal("expected gpt web poll 401 to be classified as auth 401")
	}
	if !retryableProviderError(err) {
		t.Fatal("expected gpt web poll 401 to be retryable")
	}
}
