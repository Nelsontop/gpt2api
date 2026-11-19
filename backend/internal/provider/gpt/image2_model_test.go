package gpt

import "testing"

func TestMainModelForImage2(t *testing.T) {
	cases := []struct {
		name  string
		input string
		want  string
	}{
		{name: "bare model", input: "gpt-image-2", want: "gpt-6.1-sol"},
		{name: "provider prefix preserved", input: "openai/gpt-image-2", want: "openai/gpt-6.1-sol"},
		{name: "surrounding whitespace trimmed", input: "  gpt-image-2  ", want: "gpt-6.1-sol"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := mainModelForImage2(tc.input); got != tc.want {
				t.Fatalf("mainModelForImage2(%q) = %q, want %q", tc.input, got, tc.want)
			}
		})
	}
}
