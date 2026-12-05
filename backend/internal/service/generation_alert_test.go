package service

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/kleinai/backend/internal/model"
)

func newAlertTestServer(t *testing.T) (*httptest.Server, chan map[string]string) {
	t.Helper()
	received := make(chan map[string]string, 10)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]string
		_ = json.NewDecoder(r.Body).Decode(&body)
		received <- body
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"success":true,"code":200}`)
	}))
	t.Cleanup(srv.Close)
	return srv, received
}

func TestGenerationAlerterDedupPerAccount(t *testing.T) {
	srv, received := newAlertTestServer(t)
	a := NewGenerationAlerter(srv.URL, nil)
	acc := &model.Account{ID: 42, Name: "acct-a"}

	a.AlertGenerationFailure(acc, "upstream HTTP 500")
	a.AlertGenerationFailure(acc, "upstream HTTP 500")

	select {
	case body := <-received:
		if !strings.Contains(body["content"], "acct-a") || !strings.Contains(body["content"], "upstream HTTP 500") {
			t.Fatalf("unexpected content: %q", body["content"])
		}
		if body["title"] != generationAlertTitle {
			t.Fatalf("unexpected title: %q", body["title"])
		}
	case <-time.After(3 * time.Second):
		t.Fatal("no alert pushed")
	}
	select {
	case body := <-received:
		t.Fatalf("duplicate alert pushed within dedup window: %v", body)
	case <-time.After(300 * time.Millisecond):
	}
}

func TestGenerationAlerterDifferentAccounts(t *testing.T) {
	srv, received := newAlertTestServer(t)
	a := NewGenerationAlerter(srv.URL, nil)

	a.AlertGenerationFailure(&model.Account{ID: 1, Name: "acct-1"}, "boom")
	a.AlertGenerationFailure(&model.Account{ID: 2, Name: "acct-2"}, "boom")

	for i := 0; i < 2; i++ {
		select {
		case <-received:
		case <-time.After(3 * time.Second):
			t.Fatalf("expected %d alerts, got %d", 2, i)
		}
	}
}

func TestGenerationAlerterNoAvailableAccountDedup(t *testing.T) {
	srv, received := newAlertTestServer(t)
	a := NewGenerationAlerter(srv.URL, nil)

	a.AlertNoAvailableAccount("gpt", "provider gpt 无任何账号(需添加账号)")
	a.AlertNoAvailableAccount("gpt", "provider gpt 无任何账号(需添加账号)")
	a.AlertNoAvailableAccount("grok", "provider grok 无任何账号(需添加账号)")

	for i := 0; i < 2; i++ {
		select {
		case body := <-received:
			if !strings.Contains(body["content"], "无可用账号") {
				t.Fatalf("unexpected content: %q", body["content"])
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("expected 2 alerts, got %d", i)
		}
	}
	select {
	case body := <-received:
		t.Fatalf("unexpected extra alert: %v", body)
	case <-time.After(300 * time.Millisecond):
	}
}

func TestGenerationAlerterSkipsModeration(t *testing.T) {
	srv, received := newAlertTestServer(t)
	a := NewGenerationAlerter(srv.URL, nil)

	a.AlertGenerationFailure(&model.Account{ID: 1, Name: "acct-1"}, "request violates content policy")

	select {
	case body := <-received:
		t.Fatalf("moderation failure should not alert: %v", body)
	case <-time.After(300 * time.Millisecond):
	}
}

func TestGenerationAlerterDisabledWithoutURL(t *testing.T) {
	a := NewGenerationAlerter("", nil)
	if a.pushURL != "" {
		t.Fatal("push URL should be empty")
	}
	a.AlertGenerationFailure(&model.Account{ID: 1, Name: "acct-1"}, "boom")
}
