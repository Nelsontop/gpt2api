package service

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"
	"go.uber.org/zap"

	"github.com/kleinai/backend/internal/model"
	"github.com/kleinai/backend/internal/provider"
	"github.com/kleinai/backend/pkg/logger"
)

const (
	generationAlertDedupWindow = 10 * time.Minute
	generationAlertTitle       = "生成异常告警"
	generationAlertReasonLimit = 500
)

// GenerationAlerter 生成失败时推送微信告警：同一账号 10 分钟内只推一次。
// Redis 可用时用 SETNX 做跨进程去重，否则退化为进程内去重。
type GenerationAlerter struct {
	pushURL string
	redis   *redis.Client
	client  *http.Client

	mu   sync.Mutex
	last map[string]time.Time
}

func NewGenerationAlerter(pushURL string, rdb *redis.Client) *GenerationAlerter {
	return &GenerationAlerter{
		pushURL: strings.TrimSpace(pushURL),
		redis:   rdb,
		client:  &http.Client{Timeout: 20 * time.Second},
		last:    make(map[string]time.Time),
	}
}

// AlertGenerationFailure 异步入队一条告警；acc 为空或未配置推送地址时静默跳过。
func (a *GenerationAlerter) AlertGenerationFailure(acc *model.Account, reason string) {
	if acc == nil {
		return
	}
	label := fmt.Sprintf("#%d", acc.ID)
	if strings.TrimSpace(acc.Name) != "" {
		label = fmt.Sprintf("%s (#%d)", acc.Name, acc.ID)
	}
	a.alert(fmt.Sprintf("account:%d", acc.ID), label, reason)
}

// AlertNoAvailableAccount 账号池无可用账号导致生成失败时告警，按 provider 去重。
func (a *GenerationAlerter) AlertNoAvailableAccount(providerName, reason string) {
	a.alert(fmt.Sprintf("provider:%s:no_account", providerName), fmt.Sprintf("无可用账号（%s）", providerName), reason)
}

func (a *GenerationAlerter) alert(dedupKey, accountLabel, reason string) {
	if a == nil || a.pushURL == "" {
		return
	}
	if provider.IsGPTSafetyModeration(reason) {
		return
	}
	if !a.allow(dedupKey) {
		logger.L().Info("gen_alert.deduped", zap.String("key", dedupKey))
		return
	}
	content := fmt.Sprintf("**账号**：%s\n**失败原因**：%s", accountLabel, truncate(strings.TrimSpace(reason), generationAlertReasonLimit))
	go a.push(dedupKey, content)
}

// allow 判断该 key 本次是否允许告警，并在允许时占用 10 分钟窗口。
func (a *GenerationAlerter) allow(dedupKey string) bool {
	if a.redis != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		key := "klein:alert:gen_fail:" + dedupKey
		ok, err := a.redis.SetNX(ctx, key, 1, generationAlertDedupWindow).Result()
		if err == nil {
			return ok
		}
		logger.L().Warn("gen_alert.dedup_redis_failed", zap.String("key", dedupKey), zap.Error(err))
	}

	a.mu.Lock()
	defer a.mu.Unlock()
	now := time.Now()
	if last, ok := a.last[dedupKey]; ok && now.Sub(last) < generationAlertDedupWindow {
		return false
	}
	a.last[dedupKey] = now
	if len(a.last) > 1024 {
		for id, ts := range a.last {
			if now.Sub(ts) >= generationAlertDedupWindow {
				delete(a.last, id)
			}
		}
	}
	return true
}

// push 与服务端保持一致的投递语义：最多 3 次（0s / 5s / 10s）。
func (a *GenerationAlerter) push(dedupKey, content string) {
	body, err := json.Marshal(map[string]string{
		"title":   generationAlertTitle,
		"content": content,
		"type":    "markdown",
	})
	if err != nil {
		return
	}
	var lastErr error
	for i, delay := range []time.Duration{0, 5 * time.Second, 10 * time.Second} {
		if delay > 0 {
			time.Sleep(delay)
		}
		if err := a.pushOnce(body); err != nil {
			lastErr = err
			logger.L().Warn("gen_alert.push_failed", zap.Int("attempt", i+1), zap.Error(err))
			continue
		}
		logger.L().Info("gen_alert.pushed", zap.String("key", dedupKey))
		return
	}
	logger.L().Error("gen_alert.push_give_up", zap.Error(lastErr))
}

func (a *GenerationAlerter) pushOnce(body []byte) error {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.pushURL, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := a.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	var out struct {
		Success bool   `json:"success"`
		Message string `json:"message"`
		Data    struct {
			Results []struct {
				Success bool   `json:"success"`
				Error   string `json:"error"`
			} `json:"results"`
		} `json:"data"`
	}
	_ = json.NewDecoder(io.LimitReader(resp.Body, 8192)).Decode(&out)
	if resp.StatusCode/100 == 2 && out.Success {
		return nil
	}
	msg := out.Message
	for _, r := range out.Data.Results {
		if !r.Success && r.Error != "" {
			msg = r.Error
			break
		}
	}
	if msg == "" {
		msg = fmt.Sprintf("HTTP %d", resp.StatusCode)
	}
	return fmt.Errorf("%s", msg)
}
