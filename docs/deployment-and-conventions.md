# KleinAI — Deployment & Conventions

## Deployment

**Local runtime:** `docker compose -f deploy/docker-compose.local-runtime.yml up -d --build`
- Pre-build Go binaries locally: `CGO_ENABLED=0 GOOS=linux GOARCH=amd64` → `bin/docker/`
- Dockerfile copies pre-built binaries (doesn't build in Docker)
- Base image: `curlimages/curl` (provides OpenSSL 3.5.6 for Cloudflare bypass)
- External MySQL/Redis (1Panel-managed containers)
- FlareSolverr container for CF challenge solving
- Env secrets from `deploy/.env.local-runtime`

**Ports:** api=17180, admin=17188, openai=17200, user-web=5173, admin-web=5174

### Rebuild pitfalls (this host)

- **`$HOME` is read-only.** buildx writes `~/.docker/buildx/activity/`, so a plain `docker compose --build` fails with `failed to update builder last activity time: ... read-only file system`. Redirect the state dirs: `export DOCKER_CONFIG=/tmp/docker-config BUILDX_CONFIG=/tmp/buildx-config`. No credentials live in `~/.docker` on this host, so this is safe.
- **`/tmp` is a per-invocation tmpfs.** A `mkdir -p` in one shell call is gone in the next; create `GOCACHE`/`GOTMPDIR` in the *same* shell as the `go build`, e.g. `export GOCACHE=/tmp/gc GOTMPDIR=/tmp/gt && mkdir -p $GOCACHE $GOTMPDIR && go build ...`. The default `~/.cache/go-build` is also read-only.
- **Verify what actually shipped**, not just that compose exited 0: `docker inspect -f '{{.State.StartedAt}} {{.Image}}' klein-api-local` must change, and `grep -ac <new-symbol> backend/bin/docker/api` must be ≥1. Compile-time constants may be link-trimmed out of binaries that never reach the code path (e.g. `admin`/`worker` do not link `provider/gpt`'s image2 path).
- **Inject the commit into the binary.** Always build with the version stamp so the running service can self-report what it is: `-ldflags="-s -w -X github.com/kleinai/backend/pkg/version.Build=$(git rev-parse --short HEAD) -X github.com/kleinai/backend/pkg/version.Time=$(date -u +%Y-%m-%dT%H:%M:%SZ)"`. `/healthz` then returns the sha instead of `"version":"dev"`; otherwise the only way to identify a deployed build is to hash `/app/*` inside the image.
- **Build one service, then start the rest with `--no-build`.** The four backend services share one `image:` tag in `x-backend-base`, so `up --build api admin openai worker` exports the tag four times in parallel and the last writer wins, leaving three dangling 95MB images. Use `docker compose ... build api` followed by `KLEIN_BACKEND_TAG=$(git rev-parse --short HEAD) docker compose ... up -d --no-build api admin openai worker` — one export, one image id, no garbage. This only stays harmless while all four services share the same Dockerfile and context; if they ever diverge, the tag race can silently ship an image missing another service's binary.
- **Tag with the commit, keep a rollback point.** `KLEIN_BACKEND_TAG=$(git rev-parse --short HEAD)`; never rely on the `local-runtime` default for anything you may need to roll back to, and don't re-tag an old image with a newer sha — the tag then lies about `vcs.revision`.

## Conventions

- **Error codes:** HTTP_STATUS + 3-digit sub-code (e.g., 400101=InvalidParam). `errcode.Error` struct with Wrap/WithMsg.
- **Response format:** `{"code":0,"msg":"ok","data":...}` or `{"code":400101,"msg":"参数错误","detail":"..."}` (detail only in dev).
- **Credential storage:** All tokens/keys encrypted with AES-256-GCM. Decrypted at service layer, never passed to providers as encrypted.
- **Config priority:** env vars > config.{env}.yaml > config.yaml. Prefix `KLEIN_`.
- **Provider selection:** `KLEIN_PROVIDER_GPT=real|mock`, `KLEIN_PROVIDER_GROK=real|mock`.
- **Account status:** 1=enabled, 0=disabled, 2=broken(circuit), -1=banned.
- **Gen task status:** 0=pending, 1=running, 2=succeeded, 3=failed, 4=refunded.
- **Billing:** Points system. 1 point = 100 units. Frozen on task create, settled on success, refunded on failure.
- **Routing:** User APIs use JWT auth (middleware.AuthJWT), OpenAI APIs use API Key auth (middleware.AuthAPIKey), Admin APIs use JWT with admin subject.
- **Docker rebuild:** Must rebuild Go binaries locally first, then `docker compose up -d --build`.