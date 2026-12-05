package service

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/kleinai/backend/internal/model"
)

func TestClassifyTestFailure(t *testing.T) {
	cases := []struct {
		name string
		msg  string
		want testFailureKind
	}{
		{
			name: "tls handshake eof",
			msg:  `conversation/init request: Post "https://chatgpt.com/backend-api/conversation/init": tls handshake to chatgpt.com failed: EOF`,
			want: testFailureTransient,
		},
		{
			name: "curl tls exit 35",
			msg:  "curl conversation/init: exit status 35",
			want: testFailureTransient,
		},
		{
			name: "curl timeout exit 28",
			msg:  "curl conversation/init: exit status 28",
			want: testFailureTransient,
		},
		{
			name: "proxy connect fail",
			msg:  `conversation/init request: Post "https://chatgpt.com/backend-api/conversation/init": connect proxy 172.24.0.1:20171 fail`,
			want: testFailureTransient,
		},
		{
			name: "cloudflare 403",
			msg:  "conversation/init HTTP 403: <html>cloudflare</html>",
			want: testFailureTransient,
		},
		{
			name: "upstream 500",
			msg:  "conversation/init HTTP 500: ",
			want: testFailureTransient,
		},
		{
			name: "missing access token but has rt",
			msg:  "OAuth 账号缺少 access_token，请先刷新 RT",
			want: testFailureTransient,
		},
		{
			name: "missing client id",
			msg:  "OAuth 元数据缺少 client_id，请重新导入或刷新账号",
			want: testFailureTransient,
		},
		{
			name: "revoked token but refresh blocked by missing client id",
			msg:  "token 已被撤销，刷新失败: OAuth account missing client_id; ordinary ChatGPT accounts cannot fall back to Codex client_id (原始错误: invalidated oauth token)",
			want: testFailureTransient,
		},
		{
			name: "account has no refresh token",
			msg:  "账号未配置 refresh_token",
			want: testFailureCredential,
		},
		{
			name: "revoked token and refresh failed",
			msg:  "token 已被撤销，刷新失败: [400101] 请提供 refresh_token (原始错误: conversation/init HTTP 401: authentication token has been invalidated)",
			want: testFailureCredential,
		},
		{
			name: "upstream invalidated oauth token",
			msg:  `conversation/init HTTP 401: {"error":{"message":"Your authentication token has been invalidated."}}`,
			want: testFailureCredential,
		},
		{
			name: "token_revoked marker",
			msg:  "oauth refresh failed: token_revoked",
			want: testFailureCredential,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, classifyTestFailure(tc.msg))
		})
	}
}

func TestShouldDeleteAccountAfterTestFailure(t *testing.T) {
	acc := func(failures int) *model.Account {
		return &model.Account{ConsecutiveTestFailures: failures}
	}

	assert.False(t,
		shouldDeleteAccountAfterTestFailure(acc(10), `tls handshake to chatgpt.com failed: EOF`),
		"transient network failures must never delete an account")

	assert.False(t,
		shouldDeleteAccountAfterTestFailure(acc(accountFailureDeleteThreshold-1), "token 已被撤销，刷新失败: 请提供 refresh_token"),
		"credential failures below the threshold must be retried")

	assert.True(t,
		shouldDeleteAccountAfterTestFailure(acc(accountFailureDeleteThreshold), "token 已被撤销，刷新失败: 请提供 refresh_token"),
		"credential failures at the threshold are deleted")
}
