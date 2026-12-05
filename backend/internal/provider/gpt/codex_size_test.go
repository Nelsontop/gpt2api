package gpt

import "testing"

// TestSizeMismatch 覆盖 codex 通路"请求尺寸 vs 上游回报尺寸"的判定规则：
// 任一为空/空白/非法 → false（不误报）；宽高任一不同 → true（事实不一致）。
func TestSizeMismatch(t *testing.T) {
	cases := []struct {
		name       string
		requested  string
		providerSz string
		want       bool
	}{
		// 一致
		{name: "same 2K square", requested: "1248x1248", providerSz: "1248x1248", want: false},
		{name: "same 1K square", requested: "1024x1024", providerSz: "1024x1024", want: false},
		{name: "same wide", requested: "1664x928", providerSz: "1664x928", want: false},
		{name: "same uppercase X", requested: "1248X1248", providerSz: "1248x1248", want: false},
		{name: "same fullwidth separator", requested: "1248×1248", providerSz: "1248x1248", want: false},

		// 不一致（用户实测场景：选 2K，上游 SSE 回 1054x1492）
		{name: "width differs", requested: "1248x1248", providerSz: "1054x1248", want: true},
		{name: "height differs", requested: "1248x1248", providerSz: "1248x1492", want: true},
		{name: "both differ", requested: "1248x1248", providerSz: "1054x1492", want: true},
		{name: "aspect swapped", requested: "1024x1536", providerSz: "1536x1024", want: true},
		{name: "off by one pixel", requested: "1248x1248", providerSz: "1248x1247", want: true},

		// 上游为空 / 空白 → 无从判定，不报
		{name: "provider empty", requested: "1248x1248", providerSz: "", want: false},
		{name: "provider spaces only", requested: "1248x1248", providerSz: "   ", want: false},
		{name: "provider tab and newline", requested: "1248x1248", providerSz: "\t\n", want: false},

		// 请求为空 / 空白 → 不报
		{name: "requested empty", requested: "", providerSz: "1054x1492", want: false},
		{name: "requested spaces only", requested: "  ", providerSz: "1054x1492", want: false},
		{name: "both empty", requested: "", providerSz: "", want: false},

		// 空白字符容错（等价即不报，不等价仍报）
		{name: "surrounding spaces same", requested: " 1248x1248 ", providerSz: "1248x1248", want: false},
		{name: "inner spaces same", requested: "1248 x 1248", providerSz: " 1248x1248 ", want: false},
		{name: "surrounding spaces differ", requested: " 1248x1248 ", providerSz: " 1054x1492 ", want: true},

		// 非法字符串 → 解析失败，不报
		{name: "provider no separator", requested: "1248x1248", providerSz: "10541492", want: false},
		{name: "provider letters", requested: "1248x1248", providerSz: "axb", want: false},
		{name: "provider only width", requested: "1248x1248", providerSz: "1248x", want: false},
		{name: "provider only one axis", requested: "1248x1248", providerSz: "1248", want: false},
		{name: "provider float", requested: "1248x1248", providerSz: "1248.0x1248", want: false},
		{name: "provider zero width", requested: "1248x1248", providerSz: "0x1248", want: false},
		{name: "provider negative", requested: "1248x1248", providerSz: "-1248x1248", want: false},
		{name: "provider three parts", requested: "1248x1248", providerSz: "1248x1248x1248", want: false},
		{name: "requested letters", requested: "abcxdef", providerSz: "1248x1248", want: false},
		{name: "requested tier label", requested: "2K", providerSz: "1054x1492", want: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := sizeMismatch(tc.requested, tc.providerSz); got != tc.want {
				t.Fatalf("sizeMismatch(%q, %q) = %v, want %v", tc.requested, tc.providerSz, got, tc.want)
			}
		})
	}
}

// TestStrictParseSize 锁定 strictParseSize 与 parseSize 的关键差异：
// 空/非法输入必须返回 ok=false，而不是套用 1024 兜底值。
func TestStrictParseSize(t *testing.T) {
	cases := []struct {
		in   string
		w, h int
		ok   bool
	}{
		{in: "1248x1248", w: 1248, h: 1248, ok: true},
		{in: " 1248 X 1248 ", w: 1248, h: 1248, ok: true},
		{in: "", w: 0, h: 0, ok: false},
		{in: "   ", w: 0, h: 0, ok: false},
		{in: "1024", w: 0, h: 0, ok: false},
		{in: "x1024", w: 0, h: 0, ok: false},
		{in: "1024x", w: 0, h: 0, ok: false},
		{in: "0x0", w: 0, h: 0, ok: false},
	}
	for _, tc := range cases {
		w, h, ok := strictParseSize(tc.in)
		if ok != tc.ok || (ok && (w != tc.w || h != tc.h)) {
			t.Fatalf("strictParseSize(%q) = (%d,%d,%v), want (%d,%d,%v)", tc.in, w, h, ok, tc.w, tc.h, tc.ok)
		}
	}
}
