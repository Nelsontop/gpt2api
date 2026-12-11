// Package service 生成任务编排：创建 → 预扣 → 调度账号 → 调用 provider → 结算 / 退款。
//
// 当前实现为同步 inline 执行（开发期）。生产建议替换为 asynq 投递到 worker。
package service

import (
	"context"
	"crypto/hmac"
	"crypto/sha1"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"
	"gorm.io/gorm"

	"github.com/kleinai/backend/internal/model"
	"github.com/kleinai/backend/internal/provider"
	"github.com/kleinai/backend/internal/repo"
	"github.com/kleinai/backend/pkg/crypto"
	"github.com/kleinai/backend/pkg/errcode"
	"github.com/kleinai/backend/pkg/jwtpayload"
	"github.com/kleinai/backend/pkg/logger"
)

const codexOAuthClientID = "app_EMoamEEZ73f0CkXaXp7hrann"

// GenerationService 生成调度服务。
type GenerationService struct {
	db        *gorm.DB
	repo      *repo.GenerationRepo
	pool      *AccountPool
	billing   *BillingService
	providers map[string]provider.Provider // key: "gpt" / "grok"
	priceFn   PriceFunc
	aes       *crypto.AESGCM // 用于解密 account.credential_enc
	proxySvc  *ProxyService
	cfg       *SystemConfigService
	alerter   *GenerationAlerter
}

// PriceFunc 模型计费：返回单次成本（点 *100）。
type PriceFunc func(modelCode string, kind provider.Kind, params map[string]any) int64

// NewGenerationService 构造。aes 必须非空（账号凭证加密强制）。
func NewGenerationService(db *gorm.DB, r *repo.GenerationRepo, pool *AccountPool, billing *BillingService, providers map[string]provider.Provider, priceFn PriceFunc, aes *crypto.AESGCM, proxySvc *ProxyService, cfg *SystemConfigService, alerter *GenerationAlerter) *GenerationService {
	return &GenerationService{
		db:        db,
		repo:      r,
		pool:      pool,
		billing:   billing,
		providers: providers,
		priceFn:   priceFn,
		aes:       aes,
		proxySvc:  proxySvc,
		cfg:       cfg,
		alerter:   alerter,
	}
}

// CreateRequest 创建生成请求 DTO（被 handler 填充）。
type CreateRequest struct {
	UserID    uint64
	APIKeyID  *uint64
	Kind      provider.Kind
	Mode      provider.Mode
	ModelCode string
	Provider  string
	Prompt    string
	NegPrompt string
	Params    map[string]any
	RefAssets []string
	Count     int
	IdemKey   string
	ClientIP  string
}

// Create 同步创建 + 触发任务。返回最终 task。
func (s *GenerationService) Create(ctx context.Context, req CreateRequest) (*model.GenerationTask, error) {
	if req.Count <= 0 {
		req.Count = 1
	}
	if req.IdemKey == "" {
		req.IdemKey = uuid.NewString()
	}

	if existing, err := s.repo.GetByIdem(ctx, req.UserID, req.IdemKey); err == nil && existing != nil {
		return existing, nil
	}

	cost := int64(0)
	if s.priceFn != nil {
		cost = s.priceFn(req.ModelCode, req.Kind, req.Params) * int64(req.Count)
	}
	if cost < 0 {
		return nil, errcode.InvalidParam.WithMsg("model price not configured")
	}

	taskID := newULID()
	req.RefAssets = s.normalizeInputRefs(ctx, &model.GenerationTask{TaskID: taskID}, req.RefAssets)
	req.Params = compactLargeInlineParams(req.Params)
	paramsJSON, _ := json.Marshal(req.Params)
	var refJSON *string
	if len(req.RefAssets) > 0 {
		b, _ := json.Marshal(req.RefAssets)
		s := string(b)
		refJSON = &s
	}
	t := &model.GenerationTask{
		TaskID:       taskID,
		UserID:       req.UserID,
		Kind:         string(req.Kind),
		Mode:         string(req.Mode),
		ModelCode:    req.ModelCode,
		Prompt:       req.Prompt,
		Params:       string(paramsJSON),
		RefAssets:    refJSON,
		Count:        req.Count,
		CostPoints:   cost,
		IdemKey:      req.IdemKey,
		Provider:     req.Provider,
		Status:       model.GenStatusPending,
		FromAPIKeyID: req.APIKeyID,
	}
	if req.NegPrompt != "" {
		ng := req.NegPrompt
		t.NegPrompt = &ng
	}
	if req.ClientIP != "" {
		ip := req.ClientIP
		t.ClientIP = &ip
	}

	if err := s.repo.Create(ctx, t); err != nil {
		return nil, errcode.DBError.Wrap(err)
	}

	if cost > 0 {
		if err := s.billing.PreDeduct(ctx, PreDeductReq{
			UserID:     req.UserID,
			TaskID:     taskID,
			Kind:       string(req.Kind),
			ModelCode:  req.ModelCode,
			Count:      req.Count,
			UnitPoints: cost / int64(req.Count),
		}); err != nil {
			_ = s.repo.SetFailed(ctx, taskID, err.Error())
			return nil, err
		}
	}

	go s.runTask(context.Background(), t)
	return t, nil
}

// runTask 后台执行：取池中账号 → 调 provider → 结算 / 退款。
func (s *GenerationService) runTask(ctx context.Context, t *model.GenerationTask) {
	log := logger.L().With(zap.String("task", t.TaskID))

	prov, ok := s.providers[t.Provider]
	if !ok {
		s.failTask(ctx, t, "provider not registered: "+t.Provider)
		return
	}

	var params map[string]any
	_ = json.Unmarshal([]byte(t.Params), &params)
	var refs []string
	if t.RefAssets != nil {
		_ = json.Unmarshal([]byte(*t.RefAssets), &refs)
	}
	refs = s.normalizeInputRefs(ctx, t, refs)

	timeout := 5 * time.Minute
	if t.Kind == "video" {
		timeout = 15 * time.Minute
	}
	isGPTImageWebRoute := t.Provider == model.ProviderGPT && t.Kind == string(provider.KindImage) && strings.EqualFold(t.ModelCode, "gpt-image-2") && shouldUseGPTWebRoute(params)
	if isGPTImageWebRoute {
		// web 路线串行生成每张图片；单张超时基数从配置读取，按数量倍增
		perImageTimeout := 10 * time.Minute
		if s.cfg != nil {
			perImageTimeout = s.cfg.RetryTimeout(ctx, perImageTimeout)
		}
		timeout = perImageTimeout * time.Duration(t.Count)
		if timeout > 30*time.Minute {
			timeout = 30 * time.Minute
		}
	}
	maxAttempts := 3
	retryDelay := 800 * time.Millisecond
	if s.cfg != nil {
		if !isGPTImageWebRoute {
			timeout = s.cfg.RetryTimeout(ctx, timeout)
		}
		maxAttempts = s.cfg.RetryMaxAttempts(ctx)
		retryDelay = s.cfg.RetryBaseDelay(ctx)
	}
	var acc *model.Account
	var lastAcc *model.Account
	var res *provider.Result
	var lastErr error
	releaseAcc := func(a *model.Account) {
		if a != nil {
			s.pool.Release(a.ID)
		}
	}
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		picked, err := s.pickAccountForTask(ctx, t, params)
		if err != nil {
			diag := s.accountPickDiagnostic(ctx, t.Provider, t)
			if lastErr != nil {
				reason := fmt.Sprintf("provider call: %v; retry选账号失败: %s", lastErr, diag)
				s.alertGenerationFailure(lastAcc, reason)
				s.failTask(ctx, t, reason)
			} else {
				reason := fmt.Sprintf("pick account: %v; %s", err, diag)
				s.alertNoAvailableAccount(t.Provider, reason)
				s.failTask(ctx, t, reason)
			}
			return
		}
		acc = picked
		lastAcc = picked
		if err := s.repo.SetRunning(ctx, t.TaskID, acc.ID); err != nil {
			log.Warn("set running failed", zap.Error(err))
		}
		// 记录请求开始时间，用于计算响应时间
		reqStart := time.Now()
		// 确保请求完成后释放账号并发计数并记录响应时间
		defer func(start time.Time, accountID uint64) {
			s.pool.RecordLatency(accountID, time.Since(start))
			s.pool.ReleaseConcurrent(accountID)
		}(reqStart, acc.ID)

		provReq := &provider.Request{
			TaskID:    t.TaskID,
			Kind:      provider.Kind(t.Kind),
			Mode:      provider.Mode(t.Mode),
			ModelCode: t.ModelCode,
			Prompt:    t.Prompt,
			Params:    params,
			RefAssets: refs,
			Count:     t.Count,
			Account:   acc,
		}
		provReq.UpstreamLog = s.makeUpstreamLogger(t, acc)
		if t.NegPrompt != nil {
			provReq.NegPrompt = *t.NegPrompt
		}
		if acc.BaseURL != nil {
			provReq.BaseURL = *acc.BaseURL
		} else if accountRequiresCodexRoute(t, params) && isCodexOAuthAccount(acc) && !shouldUseGPTWebRoute(params) {
			provReq.BaseURL = "https://chatgpt.com/backend-api/codex"
		}
		if proxyURL, perr := s.resolveProxyURL(ctx, acc); perr == nil {
			provReq.ProxyURL = proxyURL
		} else {
			log.Warn("resolve proxy failed", zap.Error(perr))
		}
		if s.aes != nil {
			cred, derr := s.providerCredential(ctx, acc, provReq.ProxyURL)
			if derr != nil {
				lastErr = derr
				s.pool.MarkSuspect(acc.ID, acc.Weight)
				if isFatalOAuthRefreshError(derr) {
					s.disableProviderAccount(ctx, acc, derr.Error())
				} else {
					s.markProviderFailed(ctx, acc, derr.Error(), 30*time.Minute)
				}
				// releaseAcc 已改为 defer s.pool.ReleaseConcurrent(acc.ID)
				if !retryableProviderError(derr) {
					s.alertGenerationFailure(acc, fmt.Sprintf("provider call: %v", derr))
					acc = nil
					s.failTask(ctx, t, fmt.Sprintf("provider call: %v", derr))
					return
				}
				acc = nil
				if !isGPTAuth401Error(derr) {
					sleepBeforeRetry(ctx, retryDelay, attempt)
				}
				continue
			}
			provReq.Credential = cred
		}

		// 断流（stream read / stream decode）是链路抖动，不是账号故障：
		// 实测签名是 status_code=0 + 纯读错误（stream read: unexpected EOF），即 HTTP 200 头已拿到、
		// 正文被上游/代理中途掐断；同一 token 同代理下 Go crypto/tls、仓库 uTLS、curl(OpenSSL)
		// 三条栈都能 200，chatgpt web.conversation 近 7 天 28 次仅 1 次报错 → 单次抖动而非拦截。
		// 因此同账号最多再试 streamRetryMax 次（共 3 次尝试），每次都是新的请求与连接。
		// 重试循环抽到 callProviderWithStreamRetry：分支条件、次数、错误传递与抽取前完全一致，
		// 唯一新增的是"命中一次断流 / 发起一次重试 / 3 次仍断流"三个计数事件（见 StreamBreakStats）。
		out, err := callProviderWithStreamRetry(ctx, prov, provReq, timeout, log, picked.ID, attempt)
		if err == nil {
			res = out
			break
		}
		lastErr = err
		// 账号记账交给纯函数判定（见 decideAccountFailure）：
		// 断流只记 last_error，绝不 MarkSuspect / 进冷却——单账号池下 suspect + 默认 10 分钟冷却
		// 等于把唯一账号熔断，后续任务在 pick account 阶段全部失败（雪崩）。
		// 其它错误（401 / 429 / moderation / 风控 403 等）保持既有语义不变。
		decision := decideAccountFailure(t.Provider, err)
		if decision.Suspect {
			s.pool.MarkSuspect(acc.ID, acc.Weight)
		}
		switch decision.Action {
		case accountFailureActionTransient:
			s.pool.MarkTransientFailed(ctx, acc.ID, err.Error())
		case accountFailureActionQuota:
			s.markProviderQuotaLimited(ctx, acc, err.Error(), usageLimitResetAt(err))
		case accountFailureActionFatal:
			cooldown := providerCooldown(err)
			s.markProviderFailed(ctx, acc, err.Error(), cooldown)
		}
		releaseAcc(acc)
		if !retryableProviderError(err) {
			s.alertGenerationFailure(acc, fmt.Sprintf("provider call: %v", err))
			acc = nil
			s.failTask(ctx, t, fmt.Sprintf("provider call: %v", err))
			return
		}
		acc = nil
		// 断流终态：内层同账号重试已用完（isStreamReadError 为真）。若池中除当前账号外
		// 没有其它可用账号，外层"换下一个账号"仍会选中同一个账号——maxAttempts=3 × 内层 3 次
		// 最坏 9 次上游调用，纯烧预算与时长。此时直接以当前错误收尾，剩余 attempt 不再消耗。
		// 其它错误（401/429/5xx/moderation 等）不进入该分支，轮换语义保持不变。
		if isStreamReadError(err) {
			hasOther := s.pool.HasOtherAccountWhere(ctx, t.Provider, picked.ID, taskAccountPredicate(t, params))
			if shouldAbortRotationOnStream(err, hasOther) {
				// 这条日志带上三个累计计数：真机回归时要能直接看出
				// "这条分支到底走到过几次"，而不是只能从"日志没出现"反推上游没抖。
				fields := []zap.Field{
					zap.Int("attempt", attempt),
					zap.Int("max_attempts", maxAttempts),
					zap.Uint64("account_id", picked.ID),
					zap.Error(err),
				}
				log.Warn("provider stream broken and no other account available, stop rotation",
					append(fields, streamBreakCounterFields()...)...)
				break
			}
		}
		log.Warn("provider retrying with next account", zap.Int("attempt", attempt), zap.Uint64("account_id", picked.ID), zap.Error(err))
		if !isGPTAuth401Error(err) {
			sleepBeforeRetry(ctx, retryDelay, attempt)
		}
	}
	if res == nil {
		releaseAcc(acc)
		diag := s.accountPickDiagnostic(ctx, t.Provider, t)
		reason := fmt.Sprintf("provider call failed: %s", diag)
		if lastErr != nil {
			reason = fmt.Sprintf("provider call: %v; retry选账号失败: %s", lastErr, diag)
		}
		s.alertGenerationFailure(lastAcc, reason)
		s.failTask(ctx, t, reason)
		return
	}
	releaseAcc(acc)
	s.pool.MarkUsed(ctx, acc.ID)

	results := make([]*model.GenerationResult, 0, len(res.Assets))
	for i, a := range res.Assets {
		gr := &model.GenerationResult{
			TaskID: t.TaskID,
			UserID: t.UserID,
			Kind:   t.Kind,
			Seq:    int8(i),
			URL:    a.URL,
			Width:  intPtr(a.Width),
			Height: intPtr(a.Height),
		}
		if a.ThumbURL != "" {
			s := a.ThumbURL
			gr.ThumbURL = &s
		}
		if a.DurationMs > 0 {
			d := a.DurationMs
			gr.DurationMs = &d
		}
		if a.SizeBytes > 0 {
			b := a.SizeBytes
			gr.SizeBytes = &b
		}
		if len(a.Meta) > 0 {
			b, _ := json.Marshal(a.Meta)
			s := string(b)
			gr.Meta = &s
		}
		results = append(results, gr)
	}
	if err := s.cacheResultAssets(ctx, t, acc, results); err != nil {
		s.alertGenerationFailure(acc, fmt.Sprintf("cache result asset: %v", err))
		s.failTask(ctx, t, fmt.Sprintf("cache result asset: %v", err))
		return
	}

	if err := s.repo.SetSucceeded(ctx, t.TaskID, results); err != nil {
		log.Error("set succeeded failed", zap.Error(err))
		s.alertGenerationFailure(acc, fmt.Sprintf("set succeeded: %v", err))
		s.failTask(ctx, t, fmt.Sprintf("set succeeded: %v", err))
		return
	}
	s.updateAccountUsageMeta(ctx, acc, t, len(results))
	if t.CostPoints > 0 {
		if err := s.billing.Settle(ctx, t.TaskID, &acc.ID); err != nil {
			log.Error("settle failed", zap.Error(err))
		}
	}
}

func (s *GenerationService) makeUpstreamLogger(t *model.GenerationTask, acc *model.Account) provider.UpstreamLogger {
	return func(ctx context.Context, e provider.UpstreamLogEntry) {
		if t == nil {
			return
		}
		meta := ""
		if len(e.Meta) > 0 {
			if b, err := json.Marshal(e.Meta); err == nil {
				meta = string(b)
			}
		}
		row := &model.GenerationUpstreamLog{
			TaskID:     t.TaskID,
			Provider:   e.Provider,
			Stage:      e.Stage,
			Method:     e.Method,
			URL:        truncate(e.URL, 512),
			StatusCode: e.StatusCode,
			DurationMs: e.DurationMs,
		}
		if row.Provider == "" {
			row.Provider = t.Provider
		}
		if acc != nil {
			row.AccountID = &acc.ID
		}
		if e.RequestExcerpt != "" {
			v := truncate(e.RequestExcerpt, 12000)
			row.RequestExcerpt = &v
		}
		if e.ResponseExcerpt != "" {
			v := truncate(e.ResponseExcerpt, 12000)
			row.ResponseExcerpt = &v
		}
		if e.Error != "" {
			v := truncate(e.Error, 4000)
			row.Error = &v
		}
		if meta != "" {
			row.Meta = &meta
		}
		if err := s.repo.CreateUpstreamLog(ctx, row); err != nil {
			logger.FromCtx(ctx).Warn("generation.upstream_log_failed", zap.String("task_id", t.TaskID), zap.String("stage", e.Stage), zap.Error(err))
		}
	}
}

func (s *GenerationService) providerCredential(ctx context.Context, acc *model.Account, proxyURL string) (string, error) {
	if acc == nil {
		return "", fmt.Errorf("missing account")
	}
	if acc.AuthType == model.AuthTypeOAuth && acc.Provider == model.ProviderGPT {
		return s.gptOAuthAccessToken(ctx, acc, proxyURL)
	}
	if len(acc.CredentialEnc) == 0 {
		return "", fmt.Errorf("account credential is empty")
	}
	plain, err := s.aes.Decrypt(acc.CredentialEnc)
	if err != nil {
		return "", fmt.Errorf("decrypt credential failed: %w", err)
	}
	cred := strings.TrimSpace(string(plain))
	if cred == "" {
		return "", fmt.Errorf("account credential is empty")
	}
	return cred, nil
}

func (s *GenerationService) pickAccountForTask(ctx context.Context, t *model.GenerationTask, params map[string]any) (*model.Account, error) {
	if t == nil {
		return nil, errcode.NoAvailableAcc
	}

	// isAccountAvailable 是包级 accountSchedulable 的别名：pick 与「是否还有其它可换账号」
	// 共用同一套可用性规则，避免两份规则各自漂移。
	isAccountAvailable := accountSchedulable

	if t.Provider != model.ProviderGPT || t.Kind != string(provider.KindImage) || !strings.EqualFold(t.ModelCode, "gpt-image-2") {
		// 使用 PickConcurrent 支持多并发，替代 ReserveWhere
		return s.pool.PickConcurrent(ctx, t.Provider, isAccountAvailable)
	}
	if accountRequiresCodexRoute(t, params) {
		// Codex 路线优先找 Codex 账号；没有则 fallback 到 web 路线用任意 OAuth 账号
		acc, err := s.pool.PickConcurrent(ctx, t.Provider, func(acc *model.Account) bool {
			return isCodexOAuthAccount(acc) && isAccountAvailable(acc)
		})
		if err == nil && acc != nil {
			return acc, nil
		}
		// 无 Codex 账号，fallback 到 web 路线：标记 force_web_route 让 provider 走 web
		if params != nil {
			params["_force_web_route"] = true
		}
	}
	return s.pool.PickConcurrent(ctx, t.Provider, func(acc *model.Account) bool {
		if acc == nil {
			return false
		}
		return acc.AuthType == model.AuthTypeOAuth && isAccountAvailable(acc)
	})
}

func accountRequiresCodexRoute(t *model.GenerationTask, params map[string]any) bool {
	if t == nil || t.Provider != model.ProviderGPT || t.Kind != string(provider.KindImage) || !strings.EqualFold(t.ModelCode, "gpt-image-2") {
		return false
	}
	return !shouldUseGPTWebRoute(params)
}

func shouldUseGPTWebRoute(params map[string]any) bool {
	if params != nil {
		if v, ok := params["_force_web_route"]; ok && v == true {
			return true
		}
	}
	tier := strings.ToUpper(strings.TrimSpace(strParamAny(params, "resolution", strParamAny(params, "size_tier", ""))))
	if tier == "" {
		size := strParamAny(params, "size", "")
		w, h := parseWH(size)
		if size == "" || w*h <= 1500000 {
			return true
		}
		return false
	}
	return tier == "1K" || tier == "1"
}

func isCodexOAuthAccount(acc *model.Account) bool {
	return acc != nil && acc.Provider == model.ProviderGPT && acc.AuthType == model.AuthTypeOAuth && strings.EqualFold(accountOAuthClientID(acc), codexOAuthClientID)
}

// accountSchedulable 判断账号当前是否处于可调度状态：启用中、最近自检非失败、
// 不在冷却、access token 未过期、图片配额未耗尽。
// 原为 pickAccountForTask 内的局部闭包 isAccountAvailable，提为包级以便
// HasOtherAccountWhere 的判定复用同一套规则，避免两份规则各自漂移。
func accountSchedulable(acc *model.Account) bool {
	if acc == nil {
		return false
	}
	if acc.Status != model.AccountStatusEnabled {
		return false
	}
	if acc.LastTestStatus == model.AccountTestFail {
		return false
	}
	if acc.CooldownUntil != nil && time.Now().UTC().Before(*acc.CooldownUntil) {
		return false
	}
	if acc.AccessTokenExpiresAt != nil && time.Now().UTC().After(*acc.AccessTokenExpiresAt) {
		return false
	}
	if acc.IsImageQuotaExhausted() {
		return false
	}
	return true
}

// taskAccountPredicate 把 pickAccountForTask 的任务级约束收敛成一个 predicate，
// 供「换下一个账号是否还有意义」的判定使用（返回 nil 表示沿用纯 ID 排除语义）。
func taskAccountPredicate(t *model.GenerationTask, params map[string]any) func(*model.Account) bool {
	if t == nil {
		return nil
	}
	gptImage2 := t.Provider == model.ProviderGPT && t.Kind == string(provider.KindImage) && strings.EqualFold(t.ModelCode, "gpt-image-2")
	return func(acc *model.Account) bool {
		if !accountSchedulable(acc) {
			return false
		}
		if !gptImage2 {
			return true
		}
		// gpt-image-2：pick 优先 Codex，缺失时 fallback 到任意 OAuth 账号走 web 线，
		// 取并集后等价于「OAuth 且可调度」。此处刻意不判 accountRequiresCodexRoute，
		// 否则会把「存在 web fallback 账号」误判成「没账号可换」而提前终止轮换。
		return acc.AuthType == model.AuthTypeOAuth
	}
}

func strParamAny(p map[string]any, key, def string) string {
	if p == nil {
		return def
	}
	if v, ok := p[key]; ok {
		if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
			return strings.TrimSpace(s)
		}
	}
	return def
}

func parseWH(size string) (int, int) {
	parts := strings.SplitN(strings.TrimSpace(size), "x", 2)
	if len(parts) != 2 {
		return 0, 0
	}
	var w, h int
	fmt.Sscanf(parts[0], "%d", &w)
	fmt.Sscanf(parts[1], "%d", &h)
	return w, h
}

func (s *GenerationService) markProviderFailed(ctx context.Context, acc *model.Account, reason string, desiredCooldown time.Duration) {
	if acc == nil {
		return
	}
	threshold := int64(3)
	cooldown := desiredCooldown
	if s.cfg != nil {
		threshold = s.cfg.CircuitFailureThreshold(ctx)
		if desiredCooldown > 0 {
			if sec := s.cfg.CircuitCooldownSeconds(ctx); sec > 0 {
				cooldown = time.Duration(sec) * time.Second
			}
		}
	}
	// 使用 DB 中的 error_count+1 来判断是否达到阈值（避免内存与 DB 不一致）
	dbErrCount := int64(acc.ErrorCount) + 1 // 预估递增后的值
	if threshold > 1 && dbErrCount < threshold {
		cooldown = 0
	}
	s.pool.MarkFailed(ctx, acc.ID, reason, cooldown)
}

func (s *GenerationService) disableProviderAccount(ctx context.Context, acc *model.Account, reason string) {
	if acc == nil || s.pool == nil {
		return
	}
	s.pool.DisableAccount(ctx, acc.ID, reason)
	acc.Status = model.AccountStatusDisabled
}

func (s *GenerationService) markProviderQuotaLimited(ctx context.Context, acc *model.Account, reason string, until time.Time) {
	if acc == nil || s.pool == nil {
		return
	}
	s.pool.MarkQuotaLimited(ctx, acc.ID, reason, until)
	acc.Status = model.AccountStatusBroken
}

func sleepBeforeRetry(ctx context.Context, base time.Duration, attempt int) {
	if base <= 0 || attempt <= 0 {
		return
	}
	delay := base * time.Duration(attempt)
	if delay > 30*time.Second {
		delay = 30 * time.Second
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
	case <-timer.C:
	}
}

func (s *GenerationService) updateAccountUsageMeta(ctx context.Context, acc *model.Account, t *model.GenerationTask, units int) {
	if acc == nil || units <= 0 || t == nil || acc.OAuthMeta == nil || strings.TrimSpace(*acc.OAuthMeta) == "" {
		return
	}
	if t.Kind != string(provider.KindImage) && t.Kind != string(provider.KindVideo) {
		return
	}
	var meta map[string]any
	if err := json.Unmarshal([]byte(*acc.OAuthMeta), &meta); err != nil || meta == nil {
		return
	}
	remaining, ok := metaInt(meta, "image_quota_remaining")
	if !ok {
		return
	}
	remaining -= units
	if remaining < 0 {
		remaining = 0
	}
	meta["image_quota_remaining"] = remaining
	if total, ok := metaInt(meta, "image_quota_total"); ok && total >= remaining {
		meta["image_quota_used"] = total - remaining
	}
	meta["usage_updated_at"] = time.Now().UTC().Unix()
	raw, err := json.Marshal(meta)
	if err != nil {
		return
	}
	sv := string(raw)
	if err := s.db.WithContext(ctx).Model(&model.Account{}).Where("id = ?", acc.ID).Update("oauth_meta", sv).Error; err != nil {
		logger.FromCtx(ctx).Warn("account.usage_meta_update", zap.Uint64("id", acc.ID), zap.Error(err))
		return
	}
	acc.OAuthMeta = &sv
}

func metaInt(meta map[string]any, key string) (int, bool) {
	switch v := meta[key].(type) {
	case int:
		return v, true
	case int64:
		return int(v), true
	case float64:
		return int(v), true
	case json.Number:
		n, err := v.Int64()
		return int(n), err == nil
	default:
		return 0, false
	}
}

func (s *GenerationService) gptOAuthAccessToken(ctx context.Context, acc *model.Account, proxyURL string) (string, error) {
	at, err := s.decryptOptional(acc.AccessTokenEnc)
	if err != nil {
		return "", fmt.Errorf("decrypt access_token failed: %w", err)
	}
	rt, err := s.decryptOptional(acc.RefreshTokenEnc)
	if err != nil {
		return "", fmt.Errorf("decrypt refresh_token failed: %w", err)
	}
	if rt == "" {
		rt, err = s.decryptOptional(acc.CredentialEnc)
		if err != nil {
			return "", fmt.Errorf("decrypt refresh credential failed: %w", err)
		}
	}
	if at != "" && rt == "" && !s.accessTokenNeedsRefresh(ctx, acc, at) {
		return at, nil
	}
	if at != "" && rt != "" && !s.accessTokenNeedsRefresh(ctx, acc, at) && !s.accessTokenShouldRefreshForCodex(acc) {
		return at, nil
	}
	if rt == "" {
		return "", fmt.Errorf("OAuth account missing refresh_token")
	}
	clientID, err := oauthRefreshClientID(acc)
	if err != nil {
		return "", err
	}
	oauth := NewOpenAIOAuthService(s.cfg)
	tr, err := oauth.RefreshToken(ctx, rt, clientID, proxyURL)
	if err != nil {
		return "", fmt.Errorf("refresh OAuth access_token failed: %w", err)
	}
	now := time.Now().UTC()
	updates := map[string]any{"last_refresh_at": now}
	atEnc, err := s.aes.Encrypt([]byte(strings.TrimSpace(tr.AccessToken)))
	if err != nil {
		return "", fmt.Errorf("encrypt access_token failed: %w", err)
	}
	updates["access_token_enc"] = atEnc
	if exp, ok := jwtpayload.ExpUnixFromJWT(tr.AccessToken); ok {
		t := time.Unix(exp, 0).UTC()
		updates["access_token_expires_at"] = t
	} else if tr.ExpiresIn > 0 {
		t := now.Add(time.Duration(tr.ExpiresIn) * time.Second)
		updates["access_token_expires_at"] = t
	}
	if strings.TrimSpace(tr.RefreshToken) != "" {
		rtEnc, err := s.aes.Encrypt([]byte(strings.TrimSpace(tr.RefreshToken)))
		if err != nil {
			return "", fmt.Errorf("encrypt refresh_token failed: %w", err)
		}
		updates["refresh_token_enc"] = rtEnc
		updates["credential_enc"] = rtEnc
	}
	meta := accountOAuthMeta(acc)
	meta["scope"] = tr.Scope
	meta["updated"] = now.Unix()
	if tr.IDToken != "" {
		meta["id_token_present"] = true
	}
	if raw, err := json.Marshal(meta); err == nil {
		updates["oauth_meta"] = string(raw)
	}
	if s.pool != nil {
		if err := s.pool.UpdateAccountFields(ctx, acc.ID, updates); err != nil {
			return "", err
		}
	}
	acc.AccessTokenEnc = atEnc
	if v, ok := updates["access_token_expires_at"].(time.Time); ok {
		acc.AccessTokenExpiresAt = &v
	}
	if raw, ok := updates["oauth_meta"].(string); ok {
		acc.OAuthMeta = &raw
	}
	return strings.TrimSpace(tr.AccessToken), nil
}

func (s *GenerationService) accessTokenShouldRefreshForCodex(acc *model.Account) bool {
	if !isCodexOAuthAccount(acc) {
		return false
	}
	if acc.BaseURL != nil && strings.TrimSpace(*acc.BaseURL) != "" && !strings.Contains(strings.ToLower(*acc.BaseURL), "/codex") {
		return false
	}
	if acc.LastRefreshAt == nil {
		return true
	}
	return acc.LastRefreshAt.Before(time.Now().UTC().Add(-30 * time.Minute))
}

func oauthRefreshClientID(acc *model.Account) (string, error) {
	cid := strings.TrimSpace(accountOAuthClientID(acc))
	if isCodexOAuthAccount(acc) {
		return codexOAuthClientID, nil
	}
	if cid == "" {
		return "", fmt.Errorf("OAuth account missing client_id; ordinary ChatGPT accounts cannot fall back to Codex client_id")
	}
	return cid, nil
}

func (s *GenerationService) decryptOptional(cipher []byte) (string, error) {
	if len(cipher) == 0 {
		return "", nil
	}
	plain, err := s.aes.Decrypt(cipher)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(plain)), nil
}

func (s *GenerationService) accessTokenNeedsRefresh(ctx context.Context, acc *model.Account, at string) bool {
	if strings.TrimSpace(at) == "" {
		return true
	}
	expAt := acc.AccessTokenExpiresAt
	if expAt == nil {
		if exp, ok := jwtpayload.ExpUnixFromJWT(at); ok {
			t := time.Unix(exp, 0).UTC()
			expAt = &t
		}
	}
	if expAt == nil {
		return false
	}
	hours := int64(24)
	if s.cfg != nil {
		hours = s.cfg.RefreshBeforeHours(ctx)
	}
	return expAt.Before(time.Now().UTC().Add(time.Duration(hours) * time.Hour))
}

func (s *GenerationService) resolveProxyURL(ctx context.Context, acc *model.Account) (string, error) {
	if s.proxySvc == nil || s.cfg == nil {
		return "", nil
	}
	var (
		p   *model.Proxy
		err error
	)
	if acc != nil && acc.ProxyID != nil {
		p, err = s.proxySvc.GetByID(ctx, *acc.ProxyID)
	} else if s.cfg.GlobalProxyEnabled(ctx) {
		if s.cfg.GlobalProxySelectionMode(ctx) == "random" {
			p, err = s.proxySvc.PickEnabledRandom(ctx)
		} else {
			p, err = s.proxySvc.GetByID(ctx, s.cfg.GlobalProxyID(ctx))
		}
	}
	if err != nil || p == nil || p.Status != model.ProxyStatusEnabled {
		return "", err
	}
	u, err := s.proxySvc.BuildURL(p)
	if err != nil || u == nil {
		return "", err
	}
	return u.String(), nil
}

func (s *GenerationService) cacheResultAssets(ctx context.Context, t *model.GenerationTask, acc *model.Account, results []*model.GenerationResult) error {
	if len(results) == 0 || s.cfg == nil || s.aes == nil || acc == nil {
		return nil
	}
	driver := strings.ToLower(strings.TrimSpace(s.cfg.GetString(ctx, "storage.result_cache_driver", "local")))
	if driver == "off" || driver == "none" {
		return nil
	}
	if driver == "oss" && !s.cfg.GetBool(ctx, "oss.enabled", false) {
		driver = "local"
	}
	if driver != "local" && driver != "oss" {
		driver = "local"
	}
	plain, err := s.aes.Decrypt(acc.CredentialEnc)
	if err != nil {
		logger.FromCtx(ctx).Warn("asset.cache.decrypt_failed", zap.Error(err))
		return nil
	}
	cookie := buildCookieForAssetDownload(string(plain))
	for i, gr := range results {
		if u, ok := s.cacheOneAsset(ctx, driver, cookie, gr.URL, t.TaskID, i, false); ok {
			gr.URL = u
		} else if isDataURL(gr.URL) {
			gr.URL = ""
			return fmt.Errorf("cache data URL result %d failed", i)
		}
		if gr.ThumbURL != nil && *gr.ThumbURL != "" {
			if u, ok := s.cacheOneAsset(ctx, driver, cookie, *gr.ThumbURL, t.TaskID, i, true); ok {
				gr.ThumbURL = &u
			} else if isDataURL(*gr.ThumbURL) {
				empty := ""
				gr.ThumbURL = &empty
				return fmt.Errorf("cache data URL thumbnail %d failed", i)
			}
		}
	}
	return nil
}

func (s *GenerationService) cacheOneAsset(ctx context.Context, driver, cookie, rawURL, taskID string, seq int, thumb bool) (string, bool) {
	if isDataURL(rawURL) {
		return s.cacheDataURLAsset(ctx, driver, rawURL, taskID, seq, thumb)
	}
	source := normalizeAssetSourceURL(rawURL)
	if source == "" || strings.HasPrefix(source, "/api/v1/gen/cached/") {
		return rawURL, false
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, source, nil)
	if err != nil {
		return rawURL, false
	}
	req.Header.Set("Cookie", cookie)
	req.Header.Set("Referer", "https://grok.com/")
	req.Header.Set("User-Agent", "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/136.0.0.0 Safari/537.36")
	req.Header.Set("Accept", "*/*")
	resp, err := (&http.Client{Timeout: 5 * time.Minute}).Do(req)
	if err != nil {
		logger.FromCtx(ctx).Warn("asset.cache.download_failed", zap.String("url", source), zap.Error(err))
		return rawURL, false
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		logger.FromCtx(ctx).Warn("asset.cache.bad_status", zap.String("url", source), zap.Int("status", resp.StatusCode))
		return rawURL, false
	}
	ext := assetExt(source, resp.Header.Get("Content-Type"), thumb)
	now := time.Now()
	rel := path.Join("generated", now.Format("2006"), now.Format("01"), now.Format("02"), fmt.Sprintf("%s_%d%s%s", taskID, seq, map[bool]string{true: "_thumb", false: ""}[thumb], ext))
	root := strings.TrimSpace(os.Getenv("KLEIN_STORAGE_ROOT"))
	if root == "" {
		root = "/app/storage/public"
	}
	dst := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(dst), 0755); err != nil {
		logger.FromCtx(ctx).Warn("asset.cache.mkdir_failed", zap.Error(err))
		return rawURL, false
	}
	f, err := os.Create(dst)
	if err != nil {
		logger.FromCtx(ctx).Warn("asset.cache.create_failed", zap.Error(err))
		return rawURL, false
	}
	defer f.Close()
	written, err := io.Copy(f, resp.Body)
	if err != nil {
		logger.FromCtx(ctx).Warn("asset.cache.write_failed", zap.Error(err))
		return rawURL, false
	}
	if written <= 0 {
		_ = f.Close()
		_ = os.Remove(dst)
		logger.FromCtx(ctx).Warn("asset.cache.empty_file", zap.String("url", source), zap.String("file", dst))
		return rawURL, false
	}
	localURL := "/api/v1/gen/cached/" + rel
	if driver == "oss" {
		if ossURL, err := s.uploadCachedAssetToOSS(ctx, dst, rel, resp.Header.Get("Content-Type")); err == nil && ossURL != "" {
			return ossURL, true
		} else if err != nil {
			logger.FromCtx(ctx).Warn("asset.cache.oss_upload_failed", zap.String("file", dst), zap.Error(err))
		}
	}
	return localURL, true
}

func isDataURL(rawURL string) bool {
	return strings.HasPrefix(strings.TrimSpace(rawURL), "data:")
}

func (s *GenerationService) cacheDataURLAsset(ctx context.Context, driver, rawURL, taskID string, seq int, thumb bool) (string, bool) {
	contentType, payload, ok := strings.Cut(strings.TrimSpace(rawURL), ",")
	if !ok || !strings.Contains(contentType, ";base64") {
		return rawURL, false
	}
	contentType = strings.TrimPrefix(contentType, "data:")
	if idx := strings.Index(contentType, ";"); idx >= 0 {
		contentType = contentType[:idx]
	}
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	data, err := base64.StdEncoding.DecodeString(payload)
	if err != nil {
		logger.FromCtx(ctx).Warn("asset.cache.data_url_decode_failed", zap.Error(err))
		return rawURL, false
	}
	if len(data) == 0 {
		logger.FromCtx(ctx).Warn("asset.cache.data_url_empty")
		return rawURL, false
	}
	ext := assetExt("", contentType, thumb)
	now := time.Now()
	rel := path.Join("generated", now.Format("2006"), now.Format("01"), now.Format("02"), fmt.Sprintf("%s_%d%s%s", taskID, seq, map[bool]string{true: "_thumb", false: ""}[thumb], ext))
	root := strings.TrimSpace(os.Getenv("KLEIN_STORAGE_ROOT"))
	if root == "" {
		root = "/app/storage/public"
	}
	dst := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(dst), 0755); err != nil {
		logger.FromCtx(ctx).Warn("asset.cache.mkdir_failed", zap.Error(err))
		return rawURL, false
	}
	if err := os.WriteFile(dst, data, 0644); err != nil {
		logger.FromCtx(ctx).Warn("asset.cache.write_failed", zap.Error(err))
		return rawURL, false
	}
	localURL := "/api/v1/gen/cached/" + rel
	if driver == "oss" {
		if ossURL, err := s.uploadCachedAssetToOSS(ctx, dst, rel, contentType); err == nil && ossURL != "" {
			return ossURL, true
		} else if err != nil {
			logger.FromCtx(ctx).Warn("asset.cache.oss_upload_failed", zap.String("file", dst), zap.Error(err))
		}
	}
	return localURL, true
}

func (s *GenerationService) normalizeInputRefs(ctx context.Context, t *model.GenerationTask, refs []string) []string {
	if len(refs) == 0 || s == nil || s.cfg == nil {
		return refs
	}
	driver := strings.ToLower(strings.TrimSpace(s.cfg.GetString(ctx, "storage.result_cache_driver", "local")))
	if driver == "off" || driver == "none" {
		driver = "local"
	}
	if driver != "local" && driver != "oss" {
		driver = "local"
	}
	out := make([]string, 0, len(refs))
	for i, ref := range refs {
		ref = strings.TrimSpace(ref)
		if ref == "" {
			continue
		}
		if strings.HasPrefix(ref, "data:") {
			if cached, ok := s.cacheDataURLAsset(ctx, driver, ref, t.TaskID, i, false); ok && cached != "" {
				out = append(out, cached)
				continue
			}
		}
		out = append(out, ref)
	}
	return out
}

func compactLargeInlineParams(params map[string]any) map[string]any {
	if len(params) == 0 {
		return params
	}
	out := make(map[string]any, len(params))
	for k, v := range params {
		out[k] = compactLargeInlineValue(v)
	}
	return out
}

func compactLargeInlineValue(v any) any {
	switch x := v.(type) {
	case string:
		if len(x) > 2048 && strings.HasPrefix(strings.TrimSpace(x), "data:image/") {
			return "[inline image cached in ref_assets]"
		}
		return x
	case []any:
		out := make([]any, len(x))
		for i := range x {
			out[i] = compactLargeInlineValue(x[i])
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, vv := range x {
			out[k] = compactLargeInlineValue(vv)
		}
		return out
	default:
		return v
	}
}

func (s *GenerationService) uploadCachedAssetToOSS(ctx context.Context, filePath, rel, contentType string) (string, error) {
	if s.cfg == nil {
		return "", fmt.Errorf("missing system config")
	}
	provider := strings.ToLower(strings.TrimSpace(s.cfg.GetString(ctx, "oss.provider", "aliyun")))
	if provider != "" && provider != "aliyun" && provider != "oss" {
		return "", fmt.Errorf("unsupported oss provider %s", provider)
	}
	endpoint := strings.TrimSpace(s.cfg.GetString(ctx, "oss.endpoint", ""))
	bucket := strings.TrimSpace(s.cfg.GetString(ctx, "oss.bucket", ""))
	accessKeyID := strings.TrimSpace(s.cfg.GetString(ctx, "oss.access_key_id", ""))
	accessKeySecret := strings.TrimSpace(s.cfg.GetString(ctx, "oss.access_key_secret", ""))
	if endpoint == "" || bucket == "" || accessKeyID == "" || accessKeySecret == "" {
		return "", fmt.Errorf("oss config incomplete")
	}
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	key := s.ossObjectKey(ctx, rel)
	f, err := os.Open(filePath)
	if err != nil {
		return "", err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return "", err
	}
	date := time.Now().UTC().Format(http.TimeFormat)
	resource := "/" + bucket + "/" + key
	signing := "PUT\n\n" + contentType + "\n" + date + "\n" + resource
	mac := hmac.New(sha1.New, []byte(accessKeySecret))
	_, _ = mac.Write([]byte(signing))
	signature := base64.StdEncoding.EncodeToString(mac.Sum(nil))
	putURL := ossObjectURL(endpoint, bucket, key)
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, putURL, f)
	if err != nil {
		return "", err
	}
	req.ContentLength = st.Size()
	req.Header.Set("Date", date)
	req.Header.Set("Content-Type", contentType)
	req.Header.Set("Authorization", "OSS "+accessKeyID+":"+signature)
	resp, err := (&http.Client{Timeout: 5 * time.Minute}).Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return "", fmt.Errorf("oss upload HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	publicBase := strings.TrimRight(strings.TrimSpace(s.cfg.GetString(ctx, "oss.public_base_url", "")), "/")
	if publicBase != "" {
		return publicBase + "/" + key, nil
	}
	return ossObjectURL(endpoint, bucket, key), nil
}

func (s *GenerationService) ossObjectKey(ctx context.Context, rel string) string {
	prefix := "generated/{yyyy}/{mm}/{dd}"
	if s.cfg != nil {
		prefix = strings.TrimSpace(s.cfg.GetString(ctx, "oss.path_prefix", prefix))
	}
	now := time.Now()
	prefix = strings.Trim(prefix, "/")
	prefix = strings.ReplaceAll(prefix, "{yyyy}", now.Format("2006"))
	prefix = strings.ReplaceAll(prefix, "{mm}", now.Format("01"))
	prefix = strings.ReplaceAll(prefix, "{dd}", now.Format("02"))
	if prefix == "" {
		return path.Base(rel)
	}
	return prefix + "/" + path.Base(rel)
}

func ossObjectURL(endpoint, bucket, key string) string {
	endpoint = strings.TrimRight(strings.TrimSpace(endpoint), "/")
	if !strings.HasPrefix(endpoint, "http://") && !strings.HasPrefix(endpoint, "https://") {
		endpoint = "https://" + endpoint
	}
	u, err := url.Parse(endpoint)
	if err != nil || u.Host == "" {
		return endpoint + "/" + escapePathSegments(key)
	}
	if !strings.HasPrefix(u.Host, bucket+".") {
		u.Host = bucket + "." + u.Host
	}
	u.Path = strings.TrimRight(u.Path, "/") + "/" + escapePathSegments(key)
	u.RawQuery = ""
	return u.String()
}

func escapePathSegments(v string) string {
	parts := strings.Split(v, "/")
	for i, p := range parts {
		parts[i] = url.PathEscape(p)
	}
	return strings.Join(parts, "/")
}

func normalizeAssetSourceURL(v string) string {
	v = strings.TrimSpace(v)
	if v == "" || strings.HasPrefix(v, "data:") {
		return ""
	}
	if strings.HasPrefix(v, "http://") || strings.HasPrefix(v, "https://") {
		return v
	}
	return "https://assets.grok.com/" + strings.TrimLeft(v, "/")
}

func assetExt(source, contentType string, thumb bool) string {
	lower := strings.ToLower(source)
	for _, ext := range []string{".mp4", ".webm", ".png", ".jpg", ".jpeg", ".webp"} {
		if strings.Contains(lower, ext) {
			if ext == ".jpeg" {
				return ".jpg"
			}
			return ext
		}
	}
	ct := strings.ToLower(contentType)
	switch {
	case strings.Contains(ct, "video/webm"):
		return ".webm"
	case strings.Contains(ct, "video/"):
		return ".mp4"
	case strings.Contains(ct, "png"):
		return ".png"
	case strings.Contains(ct, "webp"):
		return ".webp"
	case thumb:
		return ".jpg"
	default:
		return ".bin"
	}
}

func buildCookieForAssetDownload(cred string) string {
	cred = strings.TrimSpace(cred)
	if strings.Contains(cred, "=") {
		if !strings.Contains(cred, "sso-rw=") {
			if token := extractCookieValue(cred, "sso"); token != "" {
				cred = strings.TrimRight(cred, "; ") + "; sso-rw=" + token
			}
		}
		return cred
	}
	return "sso=" + cred + "; sso-rw=" + cred
}

func extractCookieValue(cookie, name string) string {
	prefix := name + "="
	for _, part := range strings.Split(cookie, ";") {
		part = strings.TrimSpace(part)
		if strings.HasPrefix(part, prefix) {
			return strings.TrimPrefix(part, prefix)
		}
	}
	return ""
}

func (s *GenerationService) alertGenerationFailure(acc *model.Account, reason string) {
	if s.alerter != nil {
		s.alerter.AlertGenerationFailure(acc, reason)
	}
}

func (s *GenerationService) alertNoAvailableAccount(providerName, reason string) {
	if s.alerter != nil {
		s.alerter.AlertNoAvailableAccount(providerName, reason)
	}
}

func (s *GenerationService) failTask(ctx context.Context, t *model.GenerationTask, reason string) {
	displayReason := userFacingGenerationError(reason)
	if err := s.repo.SetFailed(ctx, t.TaskID, displayReason); err != nil {
		logger.FromCtx(ctx).Warn("gen.fail.update_status", zap.Error(err))
	}
	if t.CostPoints > 0 {
		if err := s.billing.FailRefund(ctx, t.TaskID, displayReason); err != nil {
			logger.FromCtx(ctx).Warn("gen.fail.refund", zap.Error(err))
		}
	}
}

// ReapStaleTasks closes tasks that were left pending/running after a restart or
// a killed provider request. Normal in-flight jobs have much shorter context
// deadlines than these cutoffs, so this only catches genuinely abandoned rows.
func (s *GenerationService) ReapStaleTasks(ctx context.Context, userID uint64) {
	if s == nil || s.db == nil {
		return
	}
	now := time.Now().UTC()
	cutoff := now.Add(-1 * time.Hour)
	var tasks []*model.GenerationTask
	q := s.db.WithContext(ctx).
		Where("deleted_at IS NULL AND status IN ?", []int8{model.GenStatusPending, model.GenStatusRunning}).
		Where("(started_at IS NOT NULL AND started_at < ?) OR (started_at IS NULL AND created_at < ?)", cutoff, cutoff).
		Order("id ASC").
		Limit(200)
	if userID > 0 {
		q = q.Where("user_id = ?", userID)
	}
	if err := q.Find(&tasks).Error; err != nil {
		logger.FromCtx(ctx).Warn("gen.stale.query_failed", zap.Error(err))
		return
	}
	for _, t := range tasks {
		s.failTask(ctx, t, "任务执行超时，已自动结束")
	}
}

// === helpers ===

func intPtr(v int) *int {
	if v == 0 {
		return nil
	}
	return &v
}

// newULID 生成一个 26 字符 ULID（Crockford base32 简化版）。
//
// 用 UUID 转 hex 后截 26 位（在严格 ULID 库引入前的过渡方案）。
func newULID() string {
	id := uuid.NewString()
	clean := ""
	for i := 0; i < len(id); i++ {
		ch := id[i]
		if ch == '-' {
			continue
		}
		clean += string(ch)
		if len(clean) == 26 {
			break
		}
	}
	return clean
}

var _ = errors.New

var usageLimitResetAtRe = regexp.MustCompile(`"resets_at"\s*:\s*([0-9]+)`)

func isFatalOAuthRefreshError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	if !strings.Contains(msg, "refresh oauth access_token failed") {
		return false
	}
	return strings.Contains(msg, " 401") ||
		strings.Contains(msg, "返回 401") ||
		strings.Contains(msg, "already been used") ||
		strings.Contains(msg, "please try signing in again") ||
		strings.Contains(msg, "invalid_request_error")
}

func retryableProviderError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())

	// SSE stream 中途断开是传输/账号级问题，即使底层是 context 取消也允许重试
	if isStreamReadError(err) {
		return true
	}

	// 手工取消（用户取消 / 进程收尾）不是上游故障：报文里带什么网络特征都不重试。
	if errors.Is(err, context.Canceled) || strings.Contains(msg, "context canceled") {
		return false
	}

	// 网络层瞬时故障：DNS / TCP / TLS / 等响应头阶段的抖动，换一条连接即可自愈。
	// 必须排在下面的 context deadline 判定之前：2026-12-11 出口代理抖动的 tls handshake
	// 超时报文同时含 "context deadline exceeded"，若先按 deadline 判死，一次抖动就被当成
	// 永久失败，随后 markProviderFailed 把账号打进冷却、后续请求 pick account 直接空池。
	if isNetworkTransientError(err) {
		return true
	}

	// 纯超时：握手 / 等响应头以外的超时不可重试，典型是 "gpt image2 web wait: context
	// deadline exceeded" 这类业务等待超时——它是上游在算图/排队，重放只会重复消耗时长。
	if errors.Is(err, context.DeadlineExceeded) || strings.Contains(msg, "context deadline exceeded") {
		return false
	}
	return isFatalOAuthRefreshError(err) ||
		isGPTAuth401Error(err) ||
		isUsageLimitReachedError(err) ||
		strings.Contains(msg, "http 429") ||
		strings.Contains(msg, "too many requests") ||
		isGrokRetryableForbiddenError(msg) ||
		isGPTWebRetryableForbiddenError(msg) ||
		strings.Contains(msg, "http 403") ||
		strings.Contains(msg, "http 401") ||
		strings.Contains(msg, "forbidden") ||
		strings.Contains(msg, "cloudflare") ||
		strings.Contains(msg, "just a moment") ||
		strings.Contains(msg, "token_revoked") ||
		strings.Contains(msg, "invalidated oauth token") ||
		strings.Contains(msg, "invalid argument") ||
		strings.Contains(msg, "returned 0 image") ||
		strings.Contains(msg, "http 5") || // 5xx
		strings.Contains(msg, "curltransport: exit status 35") // SSL connect error
}

// networkTransientMarkers 是网络层瞬时故障的报文特征（2026-12-11 出口代理抖动实测）。
// 这些失败都发生在 DNS / TCP / TLS 握手 / 等响应头阶段，与账号凭证、模型、提示语无关：
// 换一条连接（重试）即可自愈，因此既不该判死任务，也不该把账号记成故障。
//
// 关键点：tls handshake 与 client.timeout exceeded while awaiting headers 会和
// "context deadline exceeded" 出现在同一条报文里，例如
//
//	refresh OAuth access_token failed: Post "https://auth.openai.com/oauth/token":
//	tls handshake to auth.openai.com failed: context deadline exceeded
//	(Client.Timeout exceeded while awaiting headers)
//
// 这是"握手 / 等响应头超时"，不是"业务等待超时"，所以 retryableProviderError 必须先认
// 这两个特征、再按 context deadline 判死；顺序反了就等于把代理抖动当永久失败。
var networkTransientMarkers = []string{
	"tls handshake",
	"connection reset by peer",
	"i/o timeout",
	"no such host",
	"connection refused",
	"temporary failure in name resolution",
	"use of closed network connection",
	"client.timeout exceeded while awaiting headers",
}

// isNetworkTransientError 判定错误是否属于网络层瞬时故障（见 networkTransientMarkers）。
// 纯判定、无副作用，retryableProviderError（要不要重试）与 decideAccountFailure
// （账号怎么记账）共用同一份口径，避免两处漂移。
// 注意：只认网络层报文特征，"web wait: context deadline exceeded" 这类业务等待超时不算。
func isNetworkTransientError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	for _, marker := range networkTransientMarkers {
		if strings.Contains(msg, marker) {
			return true
		}
	}
	return false
}

// callProviderWithStreamRetry 发起一次 provider 调用；命中断流（isStreamReadError）时
// 同账号最多再试 streamRetryMax 次，即总共最多 3 次尝试，每次都是新的请求与连接。
//
// 从 runTask 抽出只为让这条分支能被单测直接驱动（此前它只有真机日志，且 2026-12-05 回归时
// "provider stream broken, retrying same account" 一次都没打出来，无法区分"没触发"与"触发了
// 但不可观测"）。判定与重试次数与抽取前逐字一致，新增的只有三个计数事件：
// stream_break_total（每命中一次断流）、stream_retry_total（每发起一次同账号重试）、
// stream_break_giveup_total（重试预算用尽仍为断流，进入账号级断流终态）。
func callProviderWithStreamRetry(
	ctx context.Context,
	prov provider.Provider,
	req *provider.Request,
	timeout time.Duration,
	log *zap.Logger,
	accountID uint64,
	attempt int,
) (*provider.Result, error) {
	var (
		out *provider.Result
		err error
	)
	for streamAttempt := 1; ; streamAttempt++ {
		rctx, cancel := context.WithTimeout(ctx, timeout)
		out, err = prov.Generate(rctx, req)
		cancel()
		if err == nil || !isStreamReadError(err) {
			return out, err
		}
		// 断流命中：先计数（含最后一次"不再重试"的放弃），再判断是否还剩重试预算。
		noteStreamBreak()
		if !streamRetryAllowed(streamAttempt) {
			// 内层预算用尽仍断流 = 断流终态（外层是否继续轮换由 shouldAbortRotationOnStream 决定，
			// 与本计数无关；这里记的是"同账号这条链路已经烧满 3 次上游调用"）。
			noteStreamBreakGiveup()
			return out, err
		}
		noteStreamRetry()
		fields := []zap.Field{
			zap.Int("attempt", attempt),
			zap.Int("stream_attempt", streamAttempt),
			zap.Uint64("account_id", accountID),
			zap.Error(err),
		}
		log.Warn("provider stream broken, retrying same account",
			append(fields, streamBreakCounterFields()...)...)
	}
}

// 断流治理的进程内计数器（包级原子量，只增不减）。
//
// 存在理由：内层同账号重试（streamRetryMax）与"无其它账号直接收尾"两条分支此前只有单测覆盖，
// 2026-12-05 真机回归时上游没抖，两条日志一次都没打印，事后只能靠"日志缺失"推断分支没走到。
// 现在三个关键事件各有计数并随日志打印，日志本身就能回答"这条分支被走到过几次"。
// 纯计数，不参与任何错误分类 / 重试 / 熔断判定。
var (
	// streamBreakTotal 命中 isStreamReadError 的次数（含最后一次放弃的那次），键名 stream_break_total。
	streamBreakTotal atomic.Int64
	// streamRetryTotal 发起同账号重试的次数（不含首发），键名 stream_retry_total。
	streamRetryTotal atomic.Int64
	// streamBreakGiveupTotal 同账号重试预算用尽、仍为断流而进入断流终态的次数，键名 stream_break_giveup_total。
	streamBreakGiveupTotal atomic.Int64
)

const (
	streamBreakTotalKey       = "stream_break_total"
	streamRetryTotalKey       = "stream_retry_total"
	streamBreakGiveupTotalKey = "stream_break_giveup_total"
)

// StreamBreakStats 返回断流治理计数的只读快照。
// 每次调用都新建 map，调用方改这个 map 不会影响内部计数（不返回内部状态本身）；
// 后续接监控 / 管理接口时直接用这份快照即可，当前不挂任何路由。
//
// 读取顺序是 giveup → retry → break：后两者都在 break 之后自增，先读"后发生的"再读 break，
// 保证并发下快照里不会出现 retry / giveup 大于 break 的倒挂。
func StreamBreakStats() map[string]int64 {
	giveup := streamBreakGiveupTotal.Load()
	retry := streamRetryTotal.Load()
	brk := streamBreakTotal.Load()
	return map[string]int64{
		streamBreakTotalKey:       brk,
		streamRetryTotalKey:       retry,
		streamBreakGiveupTotalKey: giveup,
	}
}

// noteStreamBreak 记录一次断流命中（由重试循环在 isStreamReadError 为真时调用）。
func noteStreamBreak() { streamBreakTotal.Add(1) }

// noteStreamRetry 记录一次同账号重试（首发不计）。
func noteStreamRetry() { streamRetryTotal.Add(1) }

// noteStreamBreakGiveup 记录一次"重试预算用尽仍断流"的断流终态。
func noteStreamBreakGiveup() { streamBreakGiveupTotal.Add(1) }

// streamBreakCounterFields 把三个累计计数转成日志字段，附加到断流相关日志上。
func streamBreakCounterFields() []zap.Field {
	stats := StreamBreakStats()
	return []zap.Field{
		zap.Int64(streamBreakTotalKey, stats[streamBreakTotalKey]),
		zap.Int64(streamRetryTotalKey, stats[streamRetryTotalKey]),
		zap.Int64(streamBreakGiveupTotalKey, stats[streamBreakGiveupTotalKey]),
	}
}

// isStreamReadError 判定错误是否属于 SSE 断流（连接被上游/代理掐断，或帧读取、解析中断）。
// 这是"错误形态"的分类：调用方同账号最多再重试 streamRetryMax 次；
// 是否升级成账号故障由 streamErrorIsTransient / decideAccountFailure 另行判定（默认不升级）。
func isStreamReadError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "stream read") || strings.Contains(msg, "stream decode")
}

// streamRetryMax 是同账号断流重试次数上限：首发 + streamRetryMax 次重试 = 最多 3 次尝试。
const streamRetryMax = 2

// streamRetryAllowed 判定第 streamAttempt 次尝试之后是否还允许继续同账号重试。
// 纯函数：把"共 3 次尝试"这条重试预算锁进单测，不影响生产语义。
func streamRetryAllowed(streamAttempt int) bool {
	return streamAttempt <= streamRetryMax
}

// shouldAbortRotationOnStream 判定断流终态是否应当停止外层账号轮换。
// 仅当错误是断流（内层同账号重试已用完）且池中没有其它可用账号时成立：
// 此时外层"换下一个账号"仍会选中同一个账号，继续轮换只是重复消耗上游调用预算。
// 非断流错误（401/429/5xx/moderation 等）一律返回 false，保持既有轮换语义。
func shouldAbortRotationOnStream(err error, hasOtherAccount bool) bool {
	return isStreamReadError(err) && !hasOtherAccount
}

// streamErrorIsTransient 判定断流是否只算"链路抖动"（不升级为账号故障）。
// 证据：线上失败签名是 status_code=0 + 纯读错误（stream read: unexpected EOF），
// 说明 HTTP 200 响应头已经拿到、正文被上游或代理中途掐断；同一 token、同一代理下
// Go crypto/tls / 仓库 uTLS / curl(OpenSSL) 三条栈都 200，且 chatgpt web.conversation
// 近 7 天 28 次仅 1 次报错 —— 单次链路抖动，不是账号或指纹被拦。
// 单账号池下把断流当账号故障（MarkSuspect + 默认 10 分钟冷却）会让一次抖动熔断整池，
// 之后请求全部在 pick account 阶段失败，因此这类错误只记 last_error。
func streamErrorIsTransient(err error) bool {
	return isStreamReadError(err)
}

// accountFailureAction 是一次 provider 失败在账号上的记账动作。
type accountFailureAction int

const (
	// accountFailureActionNone 账号无责，不做账号级记账（用户提示触发上游内容安全拦截）。
	accountFailureActionNone accountFailureAction = iota
	// accountFailureActionTransient 链路抖动/可自愈：只记录 last_error。
	accountFailureActionTransient
	// accountFailureActionQuota 用量受限：按 reset 时间进入冷却。
	accountFailureActionQuota
	// accountFailureActionFatal 账号级故障：MarkSuspect + 按 providerCooldown 冷却。
	accountFailureActionFatal
)

// accountFailureDecision 是"一次 provider 失败怎么记到账号上"的判定结果。
// 抽成纯函数是为了让"断流走 transient、其它错误维持原语义"这条分支能被单测直接锁定，
// 不必为了可测去改动生产语义（判定过程不依赖 repo / pool / cfg）。
type accountFailureDecision struct {
	// Suspect 是否调用 pool.MarkSuspect。断流为 false：链路抖动不升级成账号疑似故障。
	Suspect bool
	Action  accountFailureAction
}

// decideAccountFailure 把 provider 错误分类成账号记账动作。语义基线：
//   - 断流（stream read / stream decode）：{Suspect:false, Transient} —— 只记 last_error，不熔断。
//   - 网络层瞬时故障（TLS 握手 / connection reset / DNS / 等响应头超时）：同断流口径，
//     {Suspect:false, Transient} —— 链路抖动不是账号故障，不 MarkSuspect、不进冷却。
//   - 业务等待超时（"web wait: context deadline exceeded"）：不算网络层，走下面的默认分支。
//   - 用户提示触发上游内容安全拦截：{Suspect:true, None} —— 账号无责，不冷却。
//   - GPT 401 / gpt web 风控 403：{Suspect:true, Transient}。
//   - usage_limit_reached：{Suspect:true, Quota}。
//   - 其它（429 / 5xx / 业务超时 / 未分类）：{Suspect:true, Fatal}，冷却时长由 providerCooldown 决定。
func decideAccountFailure(prov string, err error) accountFailureDecision {
	if err == nil {
		// 生产路径只在 err != nil 时调用；这里给出无副作用结果，避免纯函数被误用时 panic。
		return accountFailureDecision{Suspect: false, Action: accountFailureActionNone}
	}
	if streamErrorIsTransient(err) {
		return accountFailureDecision{Suspect: false, Action: accountFailureActionTransient}
	}
	// 网络层瞬时故障与断流同口径：只记 last_error，不升级成账号故障。
	// 单账号池下这一条尤其关键——一次握手超时若 MarkSuspect + 8~10 分钟冷却，池子直接空掉。
	if isNetworkTransientError(err) {
		return accountFailureDecision{Suspect: false, Action: accountFailureActionTransient}
	}
	// 其余错误保持既有语义：先 MarkSuspect，再按类型决定是否冷却。
	if provider.IsGPTSafetyModeration(err.Error()) {
		return accountFailureDecision{Suspect: true, Action: accountFailureActionNone}
	}
	switch {
	case isGPTAuth401Error(err):
		return accountFailureDecision{Suspect: true, Action: accountFailureActionTransient}
	case isUsageLimitReachedError(err):
		return accountFailureDecision{Suspect: true, Action: accountFailureActionQuota}
	case isTransientProviderPathError(prov, err):
		return accountFailureDecision{Suspect: true, Action: accountFailureActionTransient}
	default:
		return accountFailureDecision{Suspect: true, Action: accountFailureActionFatal}
	}
}

func isTransientProviderPathError(provider string, err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	switch provider {
	case model.ProviderGROK:
		return strings.Contains(msg, "http 403") && isGrokRetryableForbiddenError(msg)
	case model.ProviderGPT:
		return isGPTWebRetryableForbiddenError(msg)
	default:
		return false
	}
}

func isGrokRetryableForbiddenError(msg string) bool {
	if msg == "" {
		return false
	}
	return strings.Contains(msg, "grok upload http 403") ||
		strings.Contains(msg, "grok video http 403") ||
		strings.Contains(msg, "grok media post http 403") ||
		strings.Contains(msg, "grok http 403") ||
		strings.Contains(msg, "forbidden") ||
		strings.Contains(msg, "cloudflare") ||
		strings.Contains(msg, "just a moment") ||
		strings.Contains(msg, "request rejected by anti-bot rules")
}

func isGPTWebRetryableForbiddenError(msg string) bool {
	if msg == "" || !strings.Contains(msg, "gpt image2 web") {
		return false
	}
	return (strings.Contains(msg, " 403:") && strings.Contains(msg, "<html")) ||
		strings.Contains(msg, "cloudflare") ||
		strings.Contains(msg, "cf-mitigated") ||
		strings.Contains(msg, "just a moment") ||
		strings.Contains(msg, "request rejected")
}

func isGPTAuth401Error(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	if !strings.Contains(msg, "401") {
		return false
	}
	return strings.Contains(msg, "gpt image2 ") || strings.Contains(msg, "gpt 401")
}

func isUsageLimitReachedError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "usage_limit_reached") ||
		strings.Contains(msg, "the usage limit has been reached") ||
		strings.Contains(msg, "\"plan_type\":\"free\"") ||
		strings.Contains(msg, "\"plan_type\": \"free\"")
}

func usageLimitResetAt(err error) time.Time {
	if err == nil {
		return time.Time{}
	}
	m := usageLimitResetAtRe.FindStringSubmatch(err.Error())
	if len(m) != 2 {
		return time.Time{}
	}
	sec, e := strconv.ParseInt(m[1], 10, 64)
	if e != nil || sec <= 0 {
		return time.Time{}
	}
	return time.Unix(sec, 0).UTC()
}

func providerCooldown(err error) time.Duration {
	if err == nil {
		return 5 * time.Minute
	}
	msg := strings.ToLower(err.Error())
	if isGrokRetryableForbiddenError(msg) || isGPTWebRetryableForbiddenError(msg) {
		return 0
	}
	// 服务端暂时拥堵（如 "正在处理图片"），不熔断，仅记录错误
	if strings.Contains(msg, "returned 0 image") {
		return 0
	}
	switch {
	case strings.Contains(msg, "http 429"), strings.Contains(msg, "too many requests"):
		return 30 * time.Minute
	case strings.Contains(msg, "http 403"), strings.Contains(msg, "forbidden"),
		strings.Contains(msg, "cloudflare"), strings.Contains(msg, "just a moment"),
		strings.Contains(msg, "anti-bot"), strings.Contains(msg, "request rejected"):
		return 2 * time.Hour
	default:
		return 10 * time.Minute
	}
}

func userFacingGenerationError(reason string) string {
	// GPT 内容安全拦截：原样透传上游文案（如"非常抱歉，该提示可能违反了..."），
	// 而不是替换成笼统的失败提示，用户才知道要修改提示语。
	if provider.IsGPTSafetyModeration(reason) {
		return provider.GPTSafetyModerationMessage(reason)
	}
	msg := strings.ToLower(reason)
	switch {
	case isGPTAuth401Error(errors.New(reason)):
		return "生成服务暂时不可用，请稍后重试"
	case isGPTWebRetryableForbiddenError(msg):
		return "ChatGPT Web 触发风控挑战，请更换可用代理或账号后再试"
	case strings.Contains(msg, "just a moment"), strings.Contains(msg, "cloudflare"):
		return "GROK 触发了 Cloudflare 验证，请配置可用的 CF Cookie/代理后再试"
	case strings.Contains(msg, "grok video http 429"), strings.Contains(msg, "too many requests"):
		return "GROK 视频生成频率受限，请稍后重试，或更换可用账号/代理后再试"
	case strings.Contains(msg, "anti-bot"), strings.Contains(msg, "request rejected"):
		return "GROK 风控拦截了本次请求，请更换代理或稍后重试"
	default:
		return reason
	}
}

// accountPickDiagnostic 在"选不到账号"时查询 DB 拿到各状态账号数量，
// 区分"根本没有账号"和"有账号但全部不可用"。
func (s *GenerationService) accountPickDiagnostic(ctx context.Context, prov string, t *model.GenerationTask) string {
	if s.pool == nil {
		return ""
	}
	d, err := s.pool.ProviderAccountDiagnostic(ctx, prov)
	if err != nil || d == nil {
		return ""
	}
	if d.Total == 0 {
		return fmt.Sprintf("provider %s 无任何账号(需添加账号)", prov)
	}

	parts := []string{fmt.Sprintf("共%d个账号", d.Total)}
	if d.Disabled > 0 {
		parts = append(parts, fmt.Sprintf("%d已禁用", d.Disabled))
	}
	if d.Banned > 0 {
		parts = append(parts, fmt.Sprintf("%d封禁", d.Banned))
	}
	if d.Broken > 0 {
		parts = append(parts, fmt.Sprintf("%d熔断", d.Broken))
	}
	if d.InCooldown > 0 {
		parts = append(parts, fmt.Sprintf("%d冷却中", d.InCooldown))
	}
	if d.TestFailed > 0 {
		parts = append(parts, fmt.Sprintf("%d测试失败", d.TestFailed))
	}
	if d.Untested > 0 {
		parts = append(parts, fmt.Sprintf("%d未检测", d.Untested))
	}
	if d.TokenExpired > 0 {
		parts = append(parts, fmt.Sprintf("%d令牌过期", d.TokenExpired))
	}

	// GPT image-2 需要 OAuth 账号，单独显示 OAuth 可用数
	if t.Provider == model.ProviderGPT && t.Kind == string(provider.KindImage) && strings.EqualFold(t.ModelCode, "gpt-image-2") {
		if d.OAuthCount > 0 {
			parts = append(parts, fmt.Sprintf("OAuth %d个(可用%d)", d.OAuthCount, d.OAuthAvailable))
		} else {
			parts = append(parts, "无OAuth账号(需OAuth类型)")
		}
	}

	return strings.Join(parts, ", ")
}
