package provider

import "testing"

const cnModeration = "非常抱歉，该提示可能违反了关于暴力内容的防护限制。如果你认为此判断有误，请重试或修改提示语。"

func TestIsGPTSafetyModeration(t *testing.T) {
	cases := []struct {
		name string
		text string
		want bool
	}{
		{"chinese message", cnModeration, true},
		{"chinese message with prefix", "gpt image2 web moderation: " + cnModeration, true},
		{"english message", "I'm sorry, but your prompt may violate our safety policies regarding violent content.", true},
		{"normal prompt", "a cute cat on a sunny beach, photorealistic", false},
		{"unrelated upstream error", "gpt image2 500: upstream busy", false},
		{"empty", "", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := IsGPTSafetyModeration(c.text); got != c.want {
				t.Fatalf("IsGPTSafetyModeration(%q) = %v, want %v", c.text, got, c.want)
			}
		})
	}
}

func TestGPTSafetyModerationMessage(t *testing.T) {
	cases := []struct {
		name   string
		reason string
		want   string
	}{
		{
			"codex route prefix",
			"provider call: gpt image2: " + cnModeration,
			cnModeration,
		},
		{
			"web route prefix",
			"provider call: gpt image2 web moderation: " + cnModeration,
			cnModeration,
		},
		{
			"old web produced-text prefix",
			"provider call: gpt image2 web produced text instead of image: " + cnModeration,
			cnModeration,
		},
		{
			"english message",
			"provider call: gpt image2: I'm sorry, but your prompt may violate our safety policies regarding violent content.",
			"I'm sorry, but your prompt may violate our safety policies regarding violent content.",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := GPTSafetyModerationMessage(c.reason); got != c.want {
				t.Fatalf("GPTSafetyModerationMessage(%q) = %q, want %q", c.reason, got, c.want)
			}
		})
	}
}
