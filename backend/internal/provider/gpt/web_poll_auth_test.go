package gpt

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

const tokenRevokedBody = `{"error":{"message":"Encountered invalidated oauth token for user, failing request","type":null,"code":"token_revoked","param":null},"status":401}`

func TestIsGPTWebAuth401ClassifiesPollTokenRevoked(t *testing.T) {
	err := errors.New("gpt image2 web poll 401: " + tokenRevokedBody)
	if !isGPTWebAuth401(err) {
		t.Fatal("expected token_revoked poll 401 to be classified as auth 401")
	}
}

func TestIsGPTWebAuth401RejectsTransientErrors(t *testing.T) {
	for _, msg := range []string{
		"gpt image2 web poll 503: upstream busy",
		"gpt image2 web poll 429: too many requests",
		"gpt image2 web poll: network timeout",
		"gpt image2 web returned 0 image",
		"gpt 401: some other gpt error",
	} {
		if isGPTWebAuth401(errors.New(msg)) {
			t.Fatalf("did not expect %q to be classified as auth 401", msg)
		}
	}
}

func TestWebConversationImageIDs401IsAuthError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		w.Write([]byte(tokenRevokedBody))
	}))
	defer srv.Close()

	p := &Provider{}
	_, _, _, err := p.webConversationImageIDs(context.Background(), srv.Client(), srv.URL, webFP{}, "token", "conv_123", nil)
	if err == nil {
		t.Fatal("expected poll to return 401 error")
	}
	if !strings.Contains(err.Error(), "gpt image2 web poll 401") {
		t.Fatalf("unexpected error format: %v", err)
	}
	if !isGPTWebAuth401(err) {
		t.Fatalf("expected 401 poll error to be classified as auth 401: %v", err)
	}
}
