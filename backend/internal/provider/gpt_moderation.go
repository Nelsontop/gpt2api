package provider

import "strings"

// IsGPTSafetyModeration 判断文本是否为 GPT 内容安全拦截文案
// （提示语被上游判定违反暴力/内容政策而拒绝生成）。
// 命中时应把上游原文透传给前端用户，而不是替换成笼统的失败提示。
func IsGPTSafetyModeration(text string) bool {
	if text == "" {
		return false
	}
	if strings.Contains(text, "防护限制") || strings.Contains(text, "修改提示语") {
		return true
	}
	low := strings.ToLower(text)
	if strings.Contains(low, "safety polic") || strings.Contains(low, "content policy") {
		return true
	}
	return (strings.Contains(low, "sorry") || strings.Contains(low, "抱歉")) && strings.Contains(low, "violat")
}

// GPTSafetyModerationMessage 从错误串中提取 GPT 内容安全拦截的原始文案并原样返回。
// 上游文案固定以"非常抱歉"（或英文 "I'm sorry" 等）开头，位于错误串末尾。
func GPTSafetyModerationMessage(reason string) string {
	low := strings.ToLower(reason)
	markers := []struct{ raw, low string }{
		{"非常抱歉", "非常抱歉"},
		{"该提示可能", "该提示可能"},
		{"I'm sorry", "i'm sorry"},
		{"We're sorry", "we're sorry"},
		{"Sorry", "sorry"},
	}
	for _, m := range markers {
		if idx := strings.Index(low, m.low); idx >= 0 {
			return strings.TrimSpace(reason[idx:])
		}
	}
	return strings.TrimSpace(reason)
}
