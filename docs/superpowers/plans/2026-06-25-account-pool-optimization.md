# 账号轮训与熔断机制优化 Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Fix uneven account distribution in PickConcurrent by switching from always-pick-best to weighted Top-N random selection, plus Bayesian successRate and lower circuit-break threshold.

**Architecture:** Replace `selectBestAccount` with `selectFromTopN` that scores candidates then does weighted-random among top N. Replace `getSuccessRate` with Bayesian average. Add 3 new system config keys and lower circuit_failures default from 3 to 2.

**Tech Stack:** Go 1.24, existing AccountPool in-process struct, system_config KV store

## Global Constraints

- Only modify 2 files: `account_pool.go` and `system_config_service.go`
- No database schema changes — new config keys use existing `system_config` KV table
- Keep scoring weight ratios unchanged: successRate(40%) + load(30%) + weight(20%) + latency(10%)
- Keep suspect mechanism unchanged (5min TTL, 50 retry max)
- Keep slow-start recovery unchanged (weight doubling from 1 to origWeight)
- Keep cooldown durations unchanged (403/CF=2h, 429=30min, default=10min)
- Keep health check cron unchanged

---

## File Structure

| File | Change | Responsibility |
|------|--------|----------------|
| `backend/internal/service/account_pool.go` | Modify `selectBestAccount` → `selectFromTopN`; `getSuccessRate` → Bayesian; add `weightedRandomSelect` helper | Core selection logic |
| `backend/internal/service/system_config_service.go` | Add 3 new config keys; change `circuit_failures` default from 3→2 | Configuration layer |

---

### Task 1: Add new config keys and lower circuit threshold default

**Files:**
- Modify: `backend/internal/service/system_config_service.go:27-28` (add new Setting constants)
- Modify: `backend/internal/service/system_config_service.go:255-271` (add getter methods + change default)

**Interfaces:**
- Produces: `PoolTopN(ctx) int64`, `PoolPrior(ctx) float64`, `PoolPriorMean(ctx) float64` — methods consumed by Task 2
- Produces: `CircuitFailureThreshold` default changed from 3 to 2

- [ ] **Step 1: Add new Setting constants**

After line 28 (`SettingCircuitCooldown`), add three new constants:

```go
	SettingPoolTopN      = "tolerance.pool_top_n"
	SettingPoolPrior     = "tolerance.pool_prior"
	SettingPoolPriorMean = "tolerance.pool_prior_mean"
```

- [ ] **Step 2: Change CircuitFailureThreshold default from 3 to 2**

Change line 257 from:
```go
	v := s.GetInt(ctx, SettingCircuitFailures, 3)
```
To:
```go
	v := s.GetInt(ctx, SettingCircuitFailures, 2)
```

- [ ] **Step 3: Add getter methods for new config keys**

After the `CircuitCooldownSeconds` method (line 271), add:

```go
// PoolTopN 选号时从前 N 名中加权随机选择，N 越大分布越均匀。
func (s *SystemConfigService) PoolTopN(ctx context.Context) int64 {
	v := s.GetInt(ctx, SettingPoolTopN, 3)
	if v < 1 {
		return 1
	}
	return v
}

// PoolPrior 贝叶斯成功率估计的先验样本数。
func (s *SystemConfigService) PoolPrior(ctx context.Context) float64 {
	v := s.GetFloat(ctx, SettingPoolPrior, 5.0)
	if v < 0 {
		return 0
	}
	return v
}

// PoolPriorMean 贝叶斯成功率估计的先验均值（0-1）。
func (s *SystemConfigService) PoolPriorMean(ctx context.Context) float64 {
	v := s.GetFloat(ctx, SettingPoolPriorMean, 0.8)
	if v < 0 {
		v = 0
	}
	if v > 1 {
		v = 1
	}
	return v
}
```

Note: Check if `GetFloat` method exists in system_config_service.go. If not, add it following the `GetInt` pattern but parsing as float64.

- [ ] **Step 4: Verify `GetFloat` exists or add it**

Search `system_config_service.go` for a `GetFloat` method. If it does not exist, add it after the `GetInt` method:

```go
func (s *SystemConfigService) GetFloat(ctx context.Context, key string, defaultValue float64) float64 {
	v, err := s.repo.Get(ctx, key)
	if err != nil {
		return defaultValue
	}
	f, err := strconv.ParseFloat(v, 64)
	if err != nil {
		return defaultValue
	}
	return f
}
```

Also ensure `strconv` is in the import list.

- [ ] **Step 5: Commit**

```bash
git add backend/internal/service/system_config_service.go
git commit -m "feat: add pool_top_n/pool_prior/pool_prior_mean config + lower circuit threshold to 2"
```

---

### Task 2: Replace selectBestAccount with selectFromTopN and Bayesian successRate

**Files:**
- Modify: `backend/internal/service/account_pool.go:442-443` (replace `selectBestAccount` call)
- Modify: `backend/internal/service/account_pool.go:473-551` (replace `selectBestAccount` + `getSuccessRate` functions)

**Interfaces:**
- Consumes: `PoolTopN()`, `PoolPrior()`, `PoolPriorMean()` from Task 1 (via SystemConfigService injected into AccountPool)
- Produces: `selectFromTopN` method, `weightedRandomSelect` helper, updated `getSuccessRate` with Bayesian

- [ ] **Step 1: Add SystemConfigService dependency to AccountPool**

The AccountPool needs access to `SystemConfigService` for reading config values. Check how AccountPool is constructed (look for `NewAccountPool` or similar). Add a `cfgSvc *SystemConfigService` field to the pool struct and pass it in the constructor.

If the pool struct already has a config service dependency, skip this step. If not:

1. Add field to pool struct: `cfgSvc *SystemConfigService`
2. Update `NewAccountPool` constructor to accept and store it
3. Update any callers that create the pool to pass the service

- [ ] **Step 2: Replace `selectBestAccount` call with `selectFromTopN`**

Change line 442-443 from:
```go
	// 选择综合评分最高的账号（多维度评分策略）
	selected := p.selectBestAccount(candidates)
```
To:
```go
	// 从评分前 N 名中加权随机选择（多维度评分策略）
	selected := p.selectFromTopN(candidates)
```

- [ ] **Step 3: Replace `selectBestAccount` function with `selectFromTopN`**

Replace the entire `selectBestAccount` function (lines 473-491) with:

```go
// selectFromTopN 对候选账号评分后，从前 N 名中加权随机选择。
// N 由 config PoolTopN 控制，默认 3。
// 权重随机：得分越高的账号被选中概率越大，但不是总是选同一个。
func (p *AccountPool) selectFromTopN(candidates []*model.Account) *model.Account {
	if len(candidates) == 0 {
		return nil
	}
	if len(candidates) == 1 {
		return candidates[0]
	}

	// 计算每个账号的评分
	scores := make([]float64, len(candidates))
	for i, acc := range candidates {
		scores[i] = p.scoreAccount(acc)
	}

	// 按评分降序排序（保留原始索引）
	idx := make([]int, len(candidates))
	for i := range idx {
		idx[i] = i
	}
	sort.Slice(idx, func(a, b int) bool {
		return scores[idx[a]] > scores[idx[b]]
	})

	// 取前 N 名
	topN := int(p.cfgSvc.PoolTopN(context.Background()))
	if topN > len(idx) {
		topN = len(idx)
	}
	topIdx := idx[:topN]

	// 加权随机选择：权重=各自得分（确保权重非负）
	topScores := make([]float64, topN)
	for i, origIdx := range topIdx {
		s := scores[origIdx]
		if s < 0 {
			s = 0
		}
		topScores[i] = s
	}

	selectedIdx := weightedRandomSelect(topScores)
	return candidates[topIdx[selectedIdx]]
}
```

Also add the `sort` and `math/rand` imports if not already present.

- [ ] **Step 4: Add `weightedRandomSelect` helper**

Add after `selectFromTopN`:

```go
// weightedRandomSelect 按权重随机选择一个索引。
// weights[i] 越大，选中 i 的概率越高。
func weightedRandomSelect(weights []float64) int {
	total := 0.0
	for _, w := range weights {
		total += w
	}
	if total == 0 {
		return rand.Intn(len(weights)) // 全零权重时均匀随机
	}

	r := rand.Float64() * total
	cumulative := 0.0
	for i, w := range weights {
		cumulative += w
		if r <= cumulative {
			return i
		}
	}
	return len(weights) - 1 // 浮点精度兜底
}
```

Note: Use `math/rand/v2` (Go 1.22+) if available, or `math/rand` with a global source for Go 1.24 compatibility. Check the project's Go version and existing rand usage.

- [ ] **Step 5: Replace `getSuccessRate` with Bayesian average**

Replace the entire `getSuccessRate` function (lines 544-551) with:

```go
// getSuccessRate 用贝叶斯平均计算账号成功率估计。
// 先验 prior 和 priorMean 由 config 控制，默认 prior=5, priorMean=0.8。
// 新账号 (0成功+0失败) → (5*0.8)/(5) = 0.8，不再是满分1.0。
// 有实际数据的账号随数据量增大趋近真实成功率。
func (p *AccountPool) getSuccessRate(acc *model.Account) float64 {
	prior := p.cfgSvc.PoolPrior(context.Background())
	priorMean := p.cfgSvc.PoolPriorMean(context.Background())

	total := float64(acc.SuccessCount) + float64(acc.ErrorCount)
	return (float64(acc.SuccessCount) + prior*priorMean) / (total + prior)
}
```

- [ ] **Step 6: Build and verify compilation**

```bash
cd backend && go build ./cmd/api ./cmd/admin ./cmd/openai ./cmd/worker
```

Expected: clean compilation, no errors.

- [ ] **Step 7: Commit**

```bash
git add backend/internal/service/account_pool.go
git commit -m "feat: selectFromTopN weighted-random + Bayesian successRate in account pool"
```

---

### Task 3: Build backend Docker binaries + deploy and verify

**Files:**
- No file changes — build/deploy only

- [ ] **Step 1: Build backend binaries with CGO_ENABLED=0**

```bash
cd /vol3/1000/workspace/gpt/gpt2api/backend
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o bin/docker/api ./cmd/api
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o bin/docker/admin ./cmd/admin
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o bin/docker/openai ./cmd/openai
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o bin/docker/worker ./cmd/worker
```

- [ ] **Step 2: Docker build --no-cache + restart backend containers**

```bash
cd /vol3/1000/workspace/gpt/gpt2api
docker compose -f deploy/docker-compose.local-runtime.yml build --no-cache api admin openai worker
docker compose -f deploy/docker-compose.local-runtime.yml up -d api admin openai worker
```

- [ ] **Step 3: Verify containers stable**

```bash
sleep 5
docker compose -f deploy/docker-compose.local-runtime.yml ps --format "table {{.Name}}\t{{.Status}}"
```

Expected: all containers `Up` with no `Restarting`.

- [ ] **Step 4: Verify API returns mode field in history**

Check that the backend is running with the new code by testing a generation history call (requires auth token). The key behavior change is that account distribution should be more even — this can be observed over time in the `success_count` and `error_count` columns in the `account` table.

---

## Self-Review

**1. Spec coverage:**
- ✅ Top-N weighted random selection (spec section 1) → Task 2
- ✅ Bayesian successRate (spec section 2) → Task 2
- ✅ Circuit threshold from 3→2 (spec section 3) → Task 1
- ✅ New config keys: pool_top_n, pool_prior, pool_prior_mean → Task 1
- ✅ No DB changes → confirmed
- ✅ YAGNI items respected → confirmed

**2. Placeholder scan:** No TBDs, TODOs. All code blocks complete with exact values.

**3. Type consistency:**
- `PoolTopN() int64`, `PoolPrior() float64`, `PoolPriorMean() float64` — defined in Task 1, consumed in Task 2
- `selectFromTopN([]*model.Account) *model.Account` — replaces `selectBestAccount` signature (same)
- `weightedRandomSelect([]float64) int` — internal helper
- `getSuccessRate(*model.Account) float64` — same signature, different internals
