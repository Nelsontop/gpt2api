# 账号轮训与熔断机制优化

**日期**: 2026-06-25
**状态**: 设计评审

## 问题

当前 `PickConcurrent` 的选号逻辑**不是真正的轮训**，而是每次选得分最高的账号。这导致：

1. **请求集中在少数账号**：新账号（errorCount=0）默认 successRate=1.0 → 得分接近满分 → 总被优先选中
2. **一次失败就几乎被排除**：成功率低于 70% 时得分被乘以 0.5，低于 50% 时乘以 0.1 → 几乎不会再被选中
3. **轮训不均匀**：实际上不是"轮流使用"，而是"总是选最好的"

## 设计

### 1. 评分选号改为 Top-N 加权随机

当前 `selectBestAccount` 总是选最高分。改为 `selectFromTopN(N=3)`：

1. 对所有候选账号评分（公式不变）
2. 按得分降序排列
3. 取前 N 名
4. 从前 N 名中**加权随机选择**（权重=各自得分）

N=3 时：最高分账号约 60% 被选中，第二名约 30%，第三名约 10%。负载分散但仍倾向好账号。

N 值通过系统配置 `tolerance.pool_top_n` 控制，默认 3。

### 2. successRate 改用贝叶斯平均

当前新账号默认 successRate=1.0（满分），导致总被优先选中。

改为贝叶斯平均：
```
bayesianSuccessRate = (successCount + prior * priorMean) / (successCount + errorCount + prior)
prior = 5, priorMean = 0.8
```

| 场景 | successCount | errorCount | 贝叶斯 successRate | 旧逻辑 successRate |
|------|-------------|------------|--------------------|--------------------|
| 新账号 | 0 | 0 | 0.80 | 1.00 |
| 5次成功0失败 | 5 | 0 | 0.90 | 1.00 |
| 10次成功0失败 | 10 | 0 | 0.93 | 1.00 |
| 3次成功2次失败 | 3 | 2 | 0.70 | 0.60 |
| 8次成功1次失败 | 8 | 1 | 0.90 | 0.89 |

新账号不再是满分，有实际数据的账号随数据量增大趋近真实成功率。

prior 和 priorMean 通过系统配置 `tolerance.pool_prior` 和 `tolerance.pool_prior_mean` 控制。

### 3. 熔断阈值从 3 改为 2

`tolerance.circuit_failures` 默认值从 3 改为 2。

第一次失败：记录 error_count，不触发冷却。
第二次失败：触发熔断（status=Broken + cooldown_until）。

更快隔离问题账号，减少失败请求浪费。

### 4. 不改的部分

- 慢启动恢复机制（权重从 1 翻倍到原始值）
- suspect 机制（5 分钟 TTL、50 次重试上限）
- 冷却时长（403/CF=2h, 429=30min, 默认=10min）
- 评分权重比例（successRate 40% + load 30% + weight 20% + latency 10%）
- 健康检查 cron

## 改动范围

### 后端（3 个文件）

| 文件 | 改动 |
|------|------|
| `backend/internal/service/account_pool.go` | `selectBestAccount` → `selectFromTopN`；`scoreAccount` 中 successRate 改为贝叶斯平均 |
| `backend/internal/service/system_config_service.go` | 新增 `pool_top_n`（默认3）、`pool_prior`（默认5）、`pool_prior_mean`（默认0.8）配置项；`circuit_failures` 默认值从 3 改为 2 |
| `backend/internal/model/account.go` | 无改动（现有字段足够） |

### 数据库

无改动（新配置项通过 system_config 表的 KV 存储）。

## 不做的事（YAGNI）

- 不改为纯原子轮训（用户选择改进评分选号）
- 不去掉慢启动机制
- 不改动冷却时长
- 不改动 AccountGroup 模型（当前未接入，单独问题）
- 不改动健康检查 cron
