package service

import (
	"errors"
	"testing"
)

func TestMergeCFStateKeepsPreviousClearanceWhenNewIsEmpty(t *testing.T) {
	old := chatgptCFState{
		Cookies:     "cf_clearance=old; __cf_bm=old-bm",
		CFClearance: "old",
		ProxyURL:    "http://proxy-old:8080",
		UpdatedAt:   100,
	}
	fresh := chatgptCFState{
		Cookies:   "__cf_bm=new-bm",
		UserAgent: "ua-new",
		Browser:   "Chrome",
		ProxyURL:  "http://proxy-new:8080",
		UpdatedAt: 200,
	}

	merged, err := mergeCFState(old, fresh)
	if !errors.Is(err, errCFNoClearance) {
		t.Fatalf("expected errCFNoClearance, got %v", err)
	}
	if merged.CFClearance != "old" {
		t.Fatalf("expected previous cf_clearance to be kept, got %q", merged.CFClearance)
	}
	// clearance 绑定解挑战时的出口 IP 与 cookies，必须整组保留，否则 Cookie 头里没有可用的 clearance。
	if merged.Cookies != old.Cookies {
		t.Fatalf("expected previous cookies to be kept, got %q", merged.Cookies)
	}
	if merged.ProxyURL != old.ProxyURL {
		t.Fatalf("expected previous proxy_url to be kept, got %q", merged.ProxyURL)
	}
	// 与 clearance 无关的字段仍然接受新值。
	if merged.UserAgent != "ua-new" || merged.Browser != "Chrome" || merged.UpdatedAt != 200 {
		t.Fatalf("expected new metadata to be applied, got %+v", merged)
	}
}

func TestMergeCFStateReportsErrorWhenNoClearanceAnywhere(t *testing.T) {
	merged, err := mergeCFState(chatgptCFState{}, chatgptCFState{Cookies: "__cf_bm=only"})
	if !errors.Is(err, errCFNoClearance) {
		t.Fatalf("expected errCFNoClearance, got %v", err)
	}
	if merged.CFClearance != "" {
		t.Fatalf("expected empty cf_clearance, got %q", merged.CFClearance)
	}
}

func TestMergeCFStateAcceptsFreshClearance(t *testing.T) {
	old := chatgptCFState{
		Cookies:     "cf_clearance=old",
		CFClearance: "old",
		ProxyURL:    "http://proxy-old:8080",
		UpdatedAt:   100,
	}
	fresh := chatgptCFState{
		Cookies:     "cf_clearance=new; __cf_bm=new-bm",
		CFClearance: "new",
		ProxyURL:    "http://proxy-new:8080",
		UpdatedAt:   200,
	}

	merged, err := mergeCFState(old, fresh)
	if err != nil {
		t.Fatalf("expected no error, got %v", err)
	}
	if merged.CFClearance != "new" || merged.Cookies != fresh.Cookies || merged.ProxyURL != fresh.ProxyURL {
		t.Fatalf("expected fresh state to win, got %+v", merged)
	}
}
