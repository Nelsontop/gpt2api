package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/kleinai/backend/pkg/logger"
)

const defaultChatGPTCFStatePath = "/app/storage/chatgpt_cf.json"

// ChatGPTCFRefreshService 定期通过 FlareSolverr 解 chatgpt.com 的 Cloudflare 挑战，
// 将 cf_clearance 写入状态文件 + SystemConfig。
type ChatGPTCFRefreshService struct {
	cfg      *SystemConfigService
	proxySvc *ProxyService
	client   *http.Client
}

type chatgptCFState struct {
	Cookies     string `json:"cookies"`
	CFClearance string `json:"cf_clearance"`
	UserAgent   string `json:"user_agent"`
	Browser     string `json:"browser"`
	ProxyURL    string `json:"proxy_url,omitempty"`
	UpdatedAt   int64  `json:"updated_at"`
}

func NewChatGPTCFRefreshService(cfg *SystemConfigService, proxySvc *ProxyService) *ChatGPTCFRefreshService {
	return &ChatGPTCFRefreshService{
		cfg:      cfg,
		proxySvc: proxySvc,
		client:   &http.Client{Timeout: 5 * time.Minute},
	}
}

func (s *ChatGPTCFRefreshService) Start(ctx context.Context) {
	if s == nil || s.cfg == nil {
		return
	}
	go s.loop(ctx)
}

func (s *ChatGPTCFRefreshService) loop(ctx context.Context) {
	s.refreshOnce(ctx)
	ticker := time.NewTicker(s.cfg.ChatGPTCFRefreshInterval(ctx))
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.refreshOnce(ctx)
			ticker.Reset(s.cfg.ChatGPTCFRefreshInterval(ctx))
		}
	}
}

func (s *ChatGPTCFRefreshService) refreshOnce(parent context.Context) {
	if !s.cfg.ChatGPTCFEnabled(parent) {
		return
	}
	solverURL := s.cfg.ChatGPTCFSolverURL(parent)
	if solverURL == "" {
		return
	}
	timeout := s.cfg.ChatGPTCFTimeout(parent)
	ctx, cancel := context.WithTimeout(parent, timeout+15*time.Second)
	defer cancel()

	proxyURL, err := s.globalProxyURL(ctx)
	if err != nil {
		s.recordError(ctx, fmt.Sprintf("resolve proxy: %v", err))
		return
	}
	state, err := s.solve(ctx, solverURL, proxyURL, timeout)
	if err != nil {
		s.recordError(ctx, err.Error())
		return
	}
	if state.Cookies == "" && state.CFClearance == "" {
		s.recordError(ctx, "flaresolverr returned no cf cookies")
		return
	}
	// chatgpt.com 现在只下发 __cf_bm、不再下发 cf_clearance，此时 state.CFClearance 为空。
	// 这种情况是"未解出"，不是"成功但值为空"：既不能写盘把已有的非空 clearance 清掉，
	// 也不能把 last_error 清空，否则线上会以为 CF 已经刷新成功。
	merged, mergeErr := mergeCFState(readChatGPTCFStateUncached(), *state)
	if mergeErr != nil {
		s.recordNoClearance(ctx, mergeErr.Error(), merged)
		return
	}
	state = &merged
	if err := writeChatGPTCFState(state); err != nil {
		s.recordError(ctx, fmt.Sprintf("write state: %v", err))
		return
	}
	_ = s.cfg.UpsertMany(ctx, map[string]any{
		SettingChatGPTCFCookies:       state.Cookies,
		SettingChatGPTCFClearance:     state.CFClearance,
		SettingChatGPTCFUserAgent:     state.UserAgent,
		SettingChatGPTCFBrowser:       state.Browser,
		SettingChatGPTCFLastRefreshAt: state.UpdatedAt,
		SettingChatGPTCFLastError:     "",
	}, 0)
	logger.L().Info("chatgpt cf refreshed",
		zap.Bool("has_clearance", state.CFClearance != ""),
		zap.Bool("has_proxy", state.ProxyURL != ""),
		zap.String("browser", state.Browser),
	)
}

func (s *ChatGPTCFRefreshService) globalProxyURL(ctx context.Context) (string, error) {
	if s.proxySvc == nil || !s.cfg.GlobalProxyEnabled(ctx) {
		return "", nil
	}
	pid := s.cfg.GlobalProxyID(ctx)
	if pid == 0 {
		return "", nil
	}
	p, err := s.proxySvc.GetByID(ctx, pid)
	if err != nil || p == nil {
		return "", err
	}
	u, err := s.proxySvc.BuildURL(p)
	if err != nil || u == nil {
		return "", err
	}
	return u.String(), nil
}

func (s *ChatGPTCFRefreshService) solve(ctx context.Context, solverURL, proxyURL string, timeout time.Duration) (*chatgptCFState, error) {
	reqBody := map[string]any{
		"cmd":        "request.get",
		"url":        "https://chatgpt.com",
		"maxTimeout": int(timeout / time.Millisecond),
	}
	if proxyURL != "" {
		reqBody["proxy"] = map[string]any{"url": proxyURL}
	}
	rawReq, _ := json.Marshal(reqBody)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(solverURL, "/")+"/v1", bytes.NewReader(rawReq))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := s.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("flaresolverr request: %w", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode/100 != 2 {
		return nil, fmt.Errorf("flaresolverr HTTP %d: %s", resp.StatusCode, snippetString(raw, 300))
	}
	var obj struct {
		Status   string `json:"status"`
		Message  string `json:"message"`
		Solution struct {
			UserAgent string `json:"userAgent"`
			Cookies   []struct {
				Name  string `json:"name"`
				Value string `json:"value"`
			} `json:"cookies"`
		} `json:"solution"`
	}
	if err := json.Unmarshal(raw, &obj); err != nil {
		return nil, fmt.Errorf("decode flaresolverr: %w", err)
	}
	if !strings.EqualFold(obj.Status, "ok") {
		return nil, fmt.Errorf("flaresolverr status %q: %s", obj.Status, obj.Message)
	}
	parts := make([]string, 0, len(obj.Solution.Cookies))
	cf := ""
	for _, c := range obj.Solution.Cookies {
		if strings.TrimSpace(c.Name) == "" {
			continue
		}
		parts = append(parts, strings.TrimSpace(c.Name)+"="+strings.TrimSpace(c.Value))
		if c.Name == "cf_clearance" {
			cf = strings.TrimSpace(c.Value)
		}
	}
	return &chatgptCFState{
		Cookies:     strings.Join(parts, "; "),
		CFClearance: cf,
		UserAgent:   strings.TrimSpace(obj.Solution.UserAgent),
		Browser:     browserFromUA(obj.Solution.UserAgent),
		ProxyURL:    proxyURL,
		UpdatedAt:   time.Now().Unix(),
	}, nil
}

func (s *ChatGPTCFRefreshService) recordError(ctx context.Context, msg string) {
	logger.L().Warn("chatgpt cf refresh failed", zap.String("error", msg))
	_ = s.cfg.UpsertMany(ctx, map[string]any{
		SettingChatGPTCFLastError: msg,
	}, 0)
}

// recordNoClearance 记录"本次没解出 cf_clearance"。只写 last_error，不写盘、不动已有 clearance。
func (s *ChatGPTCFRefreshService) recordNoClearance(ctx context.Context, reason string, merged chatgptCFState) {
	logger.L().Warn("chatgpt cf refresh returned no cf_clearance",
		zap.String("error", reason),
		zap.Bool("has_clearance", false),
		zap.Bool("kept_previous_clearance", merged.CFClearance != ""),
	)
	_ = s.cfg.UpsertMany(ctx, map[string]any{
		SettingChatGPTCFLastError: reason,
	}, 0)
}

var errCFNoClearance = errors.New("flaresolverr returned no cf_clearance (challenge not detected)")

// mergeCFState 合并新旧 CF 状态。
// 新的 cf_clearance 为空视为"本次未解出"：保留旧的非空 clearance，
// 以及与之绑定的 cookies / proxy_url（clearance 绑定解挑战时的出口 IP，混用会让 Cookie 头失效），
// 其余字段使用新值，并返回 errCFNoClearance 让调用方写 last_error 而不是走成功路径。
func mergeCFState(old, new chatgptCFState) (chatgptCFState, error) {
	merged := new
	if strings.TrimSpace(new.CFClearance) != "" {
		return merged, nil
	}
	if strings.TrimSpace(old.CFClearance) == "" {
		return merged, errCFNoClearance
	}
	merged.CFClearance = old.CFClearance
	merged.Cookies = old.Cookies
	merged.ProxyURL = old.ProxyURL
	return merged, errCFNoClearance
}

func chatgptCFStatePath() string {
	if v := strings.TrimSpace(os.Getenv("KLEIN_CHATGPT_CF_STATE_PATH")); v != "" {
		return v
	}
	return defaultChatGPTCFStatePath
}

func writeChatGPTCFState(state *chatgptCFState) error {
	path := chatgptCFStatePath()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// --- Provider 端读取 cf_clearance（30s 内存缓存）---

var chatgptCFCache struct {
	mu     sync.Mutex
	state  chatgptCFState
	loaded time.Time
}

// ReadChatGPTCFState 供 gpt.Provider 读取 cf_clearance（30s 缓存）。
func ReadChatGPTCFState() chatgptCFState {
	chatgptCFCache.mu.Lock()
	defer chatgptCFCache.mu.Unlock()
	if time.Since(chatgptCFCache.loaded) < 30*time.Second {
		return chatgptCFCache.state
	}
	chatgptCFCache.loaded = time.Now()
	chatgptCFCache.state = readChatGPTCFStateUncached()
	return chatgptCFCache.state
}

// readChatGPTCFStateUncached 绕过 30s 缓存直接读状态文件（刷新服务自己合并新旧值时用）。
func readChatGPTCFStateUncached() chatgptCFState {
	var st chatgptCFState
	raw, err := os.ReadFile(chatgptCFStatePath())
	if err != nil {
		return st
	}
	_ = json.Unmarshal(raw, &st)
	return st
}
