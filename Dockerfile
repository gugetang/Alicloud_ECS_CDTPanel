# syntax=docker/dockerfile:1.7
# CDT 面板 Go 版镜像：前端（node）+ 后端（Go）多阶段构建。
#
# 构建：docker build --build-arg VERSION=$(git describe --tags --always) \
#         --build-arg COMMIT_SHA=$(git rev-parse HEAD) -t cdt-panel .
# 注意：构建上下文须包含 web/（前端源码）；若仓库里还没有 web/，
# 删掉 frontend 阶段与下方 COPY --from=frontend 那行，镜像仍可构建，
# 服务以仅 API 模式启动（main.go 未找到静态目录时只提供 API）。
ARG VERSION=dev
ARG COMMIT_SHA=dev

# ---- 前端 ----
FROM node:22-alpine AS frontend
WORKDIR /src/web
COPY web/package.json web/package-lock.json ./
RUN npm ci --ignore-scripts
COPY web ./
# vite outDir 为 ../app/static（见 web/vite.config.ts）
RUN npm run build

# ---- 后端 ----
FROM golang:1.23-alpine AS backend
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . ./
ARG VERSION
ARG COMMIT_SHA
RUN CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o /out/cdt-server ./cmd/server

# ---- 运行时 ----
FROM debian:bookworm-slim AS runtime
ARG VERSION
ARG COMMIT_SHA
ENV CDT_DATA_DIR=/data CDT_LISTEN_PORT=1999 TZ=Asia/Shanghai \
    CDT_VERSION=$VERSION CDT_COMMIT_SHA=$COMMIT_SHA
WORKDIR /app
# curl：HEALTHCHECK 用；ca-certificates：更新检查调 GitHub API（HTTPS）用。
RUN apt-get update \
    && apt-get install -y --no-install-recommends curl ca-certificates \
    && rm -rf /var/lib/apt/lists/* \
    && useradd --create-home --uid 10001 --shell /usr/sbin/nologin cdt \
    && mkdir -p /data /app \
    && chown -R cdt:cdt /data /app
COPY --from=backend /out/cdt-server /app/cdt-server
COPY --from=frontend /src/app/static ./app/static
# 入口脚本（现有 entrypoint.sh 的简化版）：先以 root 把宿主机挂载的
# /data 改属主为 cdt（否则 UID 10001 写 cdt.db 会报无法打开），再切
# 到 cdt 用户启动服务。默认启动 /app/cdt-server，传了参数就用参数。
RUN cat > /usr/local/bin/entrypoint.sh <<'EOS'
#!/bin/sh
set -e
DATA_DIR="${CDT_DATA_DIR:-/data}"
mkdir -p "$DATA_DIR"
# 目录里已有 root 属主的文件也一并改过来；只读挂载等修不好的场景
# 下不退出，由应用启动时的可写性检查报错。
chown -R 10001:10001 "$DATA_DIR" 2>/dev/null || true
if [ "$#" -eq 0 ]; then
  set -- /app/cdt-server
fi
if command -v runuser >/dev/null 2>&1; then
  exec runuser -u cdt -- "$@"
elif command -v setpriv >/dev/null 2>&1; then
  exec setpriv --reuid=10001 --regid=10001 --clear-groups "$@"
elif command -v su >/dev/null 2>&1; then
  exec su cdt -s /bin/sh -c 'exec "$@"' sh "$@"
else
  echo "警告：容器内没有 runuser/setpriv/su，改以 root 身份启动（数据目录权限已修好）" >&2
  exec "$@"
fi
EOS
RUN chmod +x /usr/local/bin/entrypoint.sh
# 注意：这里不设 USER——入口脚本必须先以 root 启动，把宿主机挂载的 /data
# 改属主为 cdt 后，再切到 cdt 用户运行服务。
VOLUME ["/data"]
# 1999 正常发布，反代不一定在本机；直接用 IP:端口访问会被应用层拦截
# （CDT_PROXY_ONLY，见 main.go），唯一入口是用户自己配的反代。
EXPOSE 1999
HEALTHCHECK --interval=30s --timeout=5s --start-period=20s --retries=3 \
  CMD ["curl", "-fsS", "http://127.0.0.1:1999/api/health"]
ENTRYPOINT ["/usr/local/bin/entrypoint.sh"]
CMD ["/app/cdt-server"]
