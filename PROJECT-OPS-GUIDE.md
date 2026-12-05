# KleinAI (gpt2api) 项目运维手册

> ⚠️ **跨会话提醒**：每次新会话开始时，优先阅读本文档，了解服务器连接方式、项目结构和操作流程。

---

## 1. 服务器连接信息

| 项目 | 值 |
|------|-----|
| 主机名 | jingqi-nas |
| IP | 192.168.0.105 |
| SSH 端口 | 1022 |
| 用户名 | jingqi |
| 密码 | djsy666. |
| 操作系统 | Debian GNU/Linux 12 (bookworm) |
| 内核 | 6.12.18-trim (x86_64) |
| 网络 | 有线 192.168.0.105 / WiFi 192.168.0.111 / ZeroTier 10.147.17.100 |

### SSH 连接方式

```bash
ssh -p 1022 jingqi@192.168.0.105
# 密码: djsy666.
```

### Python paramiko 连接模板

```python
import paramiko

client = paramiko.SSHClient()
client.set_missing_host_key_policy(paramiko.AutoAddPolicy())
client.connect(hostname='192.168.0.105', port=1022, username='jingqi', password='djsy666.', timeout=15)

# 执行命令
stdin, stdout, stderr = client.exec_command('your-command', timeout=30)
print(stdout.read().decode())

# 读写文件（SFTP）
sftp = client.open_sftp()
content = sftp.open('/path/to/file', 'r').read().decode()
sftp.open('/path/to/file', 'w').write(new_content)

client.close()
```

---

## 2. 项目概览

| 项目 | 值 |
|------|-----|
| 项目名 | KleinAI (gpt2api) |
| 项目路径 | `/vol3/1000/workspace/gpt/gpt2api/` |
| 项目描述 | AIGC 聚合网关，将 GPT / GROK 账号封装为 OpenAI 兼容协议 |
| 后端技术栈 | Go 1.26.2 |
| 前端技术栈 | React 18 + TypeScript + Vite + TailwindCSS |
| 包管理 | pnpm (monorepo) |
| 数据库 | MySQL 8.0 (1Panel 管理, 端口 1314) |
| 缓存 | Redis 7 (端口 6379, 密码 djsy666) |

### 目录结构

```
/vol3/1000/workspace/gpt/gpt2api/
├── backend/                    # Go 后端
│   ├── cmd/                    # 入口: api, admin, openai, worker
│   ├── internal/
│   │   ├── model/              # 数据模型 (account.go 等)
│   │   ├── dto/                # 请求/响应 DTO
│   │   ├── handler/            # HTTP Handler
│   │   ├── service/            # 业务逻辑
│   │   ├── repo/               # 数据库操作
│   │   ├── router/             # 路由注册
│   │   └── provider/           # GPT/GROK 提供者实现
│   ├── bin/docker/             # 编译输出 (Docker 镜像使用)
│   ├── configs/                # 配置文件
│   ├── migrations/             # 数据库迁移
│   └── storage/                # 存储目录
├── frontend/                   # 前端 (pnpm monorepo)
│   ├── apps/admin/             # 管理后台
│   │   └── src/pages/accounts/TokenAccountsPage.tsx  # Token 管理页面
│   ├── apps/user/              # 用户前台
│   └── packages/theme/         # 共享主题
├── deploy/                     # 部署配置
│   ├── docker-compose.local-runtime.yml  # 本机运行配置 (当前使用)
│   ├── docker-compose.yml               # 生产配置
│   ├── docker-compose.server.yml        # 服务器配置
│   ├── .env.local-runtime               # 环境变量 (当前使用)
│   ├── docker/                          # Dockerfile 目录
│   │   ├── backend-runtime.Dockerfile
│   │   ├── admin-web-runtime.Dockerfile
│   │   └── user-web-runtime.Dockerfile
│   ├── nginx/                           # Nginx 配置
│   └── env/                             # 环境变量示例
├── scripts/                    # 脚本
└── docs/                       # 文档
```

### 关键端口

| 服务 | 端口 | 说明 |
|------|------|------|
| API | 17180 | 主 API 服务 |
| Admin | 17188 | 管理后台 API |
| OpenAI | 17200 | OpenAI 兼容接口 |
| User Web | 5173 | 用户前台 |
| Admin Web | 5174 | 管理后台 |
| MySQL | 1314 | 数据库 (1Panel) |
| Redis | 6379 | 缓存 |

### 认证类型 (auth_type) 体系

| auth_type | 说明 | 适用 Provider |
|-----------|------|-------------|
| `api_key` | API Key 模式 | GPT |
| `oauth` | OAuth 模式 (AT + RT + ST + ClientID) | GPT |
| `at` | Access Token 模式 (name@accessToken) | GPT |
| `cookie` | Grok SSO Token 模式 | GROK |

---

## 3. 编译流程

### 3.1 后端编译 (Go)

```bash
cd /vol3/1000/workspace/gpt/gpt2api/backend

# 编译 4 个二进制（Docker 镜像使用）
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o bin/docker/api ./cmd/api
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o bin/docker/admin ./cmd/admin
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o bin/docker/openai ./cmd/openai
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o bin/docker/worker ./cmd/worker

# 或一行搞定
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o bin/docker/api ./cmd/api && \
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o bin/docker/admin ./cmd/admin && \
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o bin/docker/openai ./cmd/openai && \
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o bin/docker/worker ./cmd/worker
```

编译产物位置: `backend/bin/docker/` (api, admin, openai, worker, ca-certificates.crt)

### 3.2 前端编译 (pnpm)

```bash
cd /vol3/1000/workspace/gpt/gpt2api/frontend
pnpm build
```

编译产物位置:
- `frontend/apps/admin/dist/` — 管理后台
- `frontend/apps/user/dist/` — 用户前台

### 3.3 仅编译后端

修改了 Go 代码后，只需编译后端 + 重建后端容器：

```bash
# 编译
cd /vol3/1000/workspace/gpt/gpt2api/backend
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o bin/docker/api ./cmd/api && \
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o bin/docker/admin ./cmd/admin && \
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o bin/docker/openai ./cmd/openai && \
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o bin/docker/worker ./cmd/worker

# 重建后端容器
cd /vol3/1000/workspace/gpt/gpt2api/deploy
docker compose -f docker-compose.local-runtime.yml up -d --build
```

### 3.4 仅编译前端

修改了前端代码后，只需编译前端 + 重建前端容器：

```bash
# 编译
cd /vol3/1000/workspace/gpt/gpt2api/frontend
pnpm build

# 重建前端容器
cd /vol3/1000/workspace/gpt/gpt2api/deploy
docker compose -f docker-compose.local-runtime.yml up -d --build
```

---

## 4. 容器管理

### 4.1 当前使用的 Compose 配置

```bash
# 配置文件
/vol3/1000/workspace/gpt/gpt2api/deploy/docker-compose.local-runtime.yml

# 环境变量
/vol3/1000/workspace/gpt/gpt2api/deploy/.env.local-runtime

# 工作目录（执行 docker compose 命令时需要在此目录下）
/vol3/1000/workspace/gpt/gpt2api/deploy/
```

### 4.2 容器列表

| 容器名 | 镜像 | 说明 |
|--------|------|------|
| klein-api-local | kleinai/backend:local-runtime | 主 API 服务 |
| klein-admin-local | kleinai/backend:local-runtime | 管理后台 API |
| klein-openai-local | kleinai/backend:local-runtime | OpenAI 兼容接口 |
| klein-worker-local | kleinai/backend:local-runtime | 后台任务 Worker |
| klein-admin-web-local | kleinai/admin-web:local-runtime | 管理后台前端 |
| klein-user-web-local | kleinai/user-web:local-runtime | 用户前台前端 |

### 4.3 常用操作

```bash
# 重建并启动（编译后）
cd /vol3/1000/workspace/gpt/gpt2api/deploy
docker compose -f docker-compose.local-runtime.yml up -d --build

# 查看容器状态
docker ps --filter 'name=klein' --format 'table {{.Names}}\t{{.Image}}\t{{.Status}}'

# 查看日志
docker logs klein-api-local --tail 50 -f
docker logs klein-admin-local --tail 50 -f
docker logs klein-worker-local --tail 50 -f

# 重启单个服务
docker compose -f docker-compose.local-runtime.yml restart api

# 停止所有服务
docker compose -f docker-compose.local-runtime.yml down

# 仅重建后端服务
docker compose -f docker-compose.local-runtime.yml up -d --build api admin openai worker

# 仅重建前端服务
docker compose -f docker-compose.local-runtime.yml up -d --build admin-web user-web
```

### 4.4 完整编译 + 重建流程（一键）

```bash
# 后端编译
cd /vol3/1000/workspace/gpt/gpt2api/backend && \
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o bin/docker/api ./cmd/api && \
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o bin/docker/admin ./cmd/admin && \
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o bin/docker/openai ./cmd/openai && \
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o bin/docker/worker ./cmd/worker && \

# 前端编译
cd /vol3/1000/workspace/gpt/gpt2api/frontend && pnpm build && \

# 重建容器
cd /vol3/1000/workspace/gpt/gpt2api/deploy && \
docker compose -f docker-compose.local-runtime.yml up -d --build
```

---

## 5. 关键代码文件索引

### 后端

| 文件 | 说明 |
|------|------|
| `backend/internal/model/account.go` | Account 实体、AuthType 常量、Provider 常量 |
| `backend/internal/dto/account.go` | 请求/响应 DTO (AccountBatchImportReq 等) |
| `backend/internal/service/account_admin_service.go` | 账号管理核心逻辑 (CRUD、导入、探测) |
| `backend/internal/service/account_pool.go` | 账号池调度 |
| `backend/internal/service/grok_token.go` | Grok Token 标准化 |
| `backend/internal/handler/admin_account_handler.go` | 账号管理 HTTP Handler |
| `backend/internal/repo/account_repo.go` | 账号数据库操作 |
| `backend/internal/router/admin.go` | 管理后台路由 |

### 前端

| 文件 | 说明 |
|------|------|
| `frontend/apps/admin/src/pages/accounts/TokenAccountsPage.tsx` | Token 账号管理页面 (含导入对话框) |
| `frontend/apps/admin/src/lib/services.ts` | API 服务层 |
| `frontend/apps/admin/src/lib/types.ts` | TypeScript 类型定义 |
| `frontend/apps/admin/src/lib/api.ts` | Axios 客户端 + Token 管理 |

### 部署

| 文件 | 说明 |
|------|------|
| `deploy/docker-compose.local-runtime.yml` | 本机运行 Compose 配置 (当前使用) |
| `deploy/.env.local-runtime` | 环境变量 |
| `deploy/docker/backend-runtime.Dockerfile` | 后端 Dockerfile (scratch, COPY 预编译二进制) |
| `deploy/docker/admin-web-runtime.Dockerfile` | 管理后台 Dockerfile (nginx + dist) |
| `deploy/docker/user-web-runtime.Dockerfile` | 用户前台 Dockerfile (nginx + dist) |

---

## 6. 变更历史

### 2026-05-16: 新增 AT (Access Token) 认证类型

**需求**: Token 管理页面的文本导入功能新增 AT 认证类型，格式为 `name@accessToken`

**修改文件**:
- `backend/internal/model/account.go` — 新增 `AuthTypeAT = "at"` 常量 + `IsAT()` 方法
- `backend/internal/dto/account.go` — auth_type 校验新增 `at` 选项 (2 处 oneof)
- `backend/internal/service/account_admin_service.go` — 新增 `parseATImportLine()` 函数 + BatchImport 中新增 AT 分支
- `frontend/apps/admin/src/pages/accounts/TokenAccountsPage.tsx` — AuthType 类型新增 `'at'`、下拉框新增选项、placeholder 新增 case

**AT 导入格式**:
- `name@accessToken` — 带名称（单个 `@` 分隔）
- 纯 `accessToken` — 自动命名为 `at-xxxxxx`（取前 6 位）
