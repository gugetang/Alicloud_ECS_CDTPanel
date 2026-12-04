#!/bin/sh
# 容器入口：先以 root 身份把数据目录改属主为 cdt（UID 10001），
# 再切到 cdt 用户启动服务。
#
# 为什么需要这一步：宿主机上 Docker 自动创建的挂载目录属主是 root，
# 若容器直接以 UID 10001 启动，写 /data/cdt.db 会报
# sqlite3 OperationalError: unable to open database file。
# 入口脚本在启动时自动修好属主，`docker compose pull && docker compose up -d`
# 就能直接起来，不用手动 chown。
set -e

DATA_DIR="${CDT_DATA_DIR:-/data}"
mkdir -p "$DATA_DIR"
# 目录里已有 root 属主的文件（如旧版以 root 运行留下的）也一并改过来；
# 只读挂载等修不好的场景下不退出，由应用启动时的可写性检查报错。
chown -R 10001:10001 "$DATA_DIR" 2>/dev/null || true

# Docker socket 属组：宿主机上 socket 一般是 root:docker、660，docker 组
# 的 gid 因主机而异（如 989/999）。面板以 cdt（10001）运行时若不在该组，
# 连不上 socket，在线更新第一步拉镜像就报 permission denied。
# 这里以 root 读 socket 的 gid，并在容器内给 cdt 加上该组（组名不存在时
# 建一个 dockersock 组）；取不到 gid 或 socket 未挂载时保持原有行为。
# 注意：入口脚本降权时会重设附加组，编排里 group_add 加的组会被清掉，
# 所以必须在这里处理，不能只靠 group_add。
SOCK_GROUP=""
if [ -S /var/run/docker.sock ]; then
  SOCK_GID="$(stat -c %g /var/run/docker.sock 2>/dev/null || true)"
  if [ -n "$SOCK_GID" ]; then
    _line="$(getent group "$SOCK_GID" 2>/dev/null || true)"
    SOCK_GROUP="${_line%%:*}"
    if [ -z "$SOCK_GROUP" ]; then
      if printf 'dockersock:x:%s:cdt\n' "$SOCK_GID" >> /etc/group 2>/dev/null; then
        SOCK_GROUP="dockersock"
      fi
    fi
  fi
fi

# 以 cdt 用户执行命令（默认 /app/cdt-server；传了参数就用参数）。
# runuser / setpriv / su 按顺序取第一个可用的；都没有时退回 root 启动。
# 有 socket 组时用 -g cdt -G <组>：主组保持 cdt，socket 组只作附加组。
drop_privs() {
  if command -v runuser >/dev/null 2>&1; then
    if [ -n "$SOCK_GROUP" ]; then
      exec runuser -u cdt -g cdt -G "$SOCK_GROUP" -- "$@"
    fi
    exec runuser -u cdt -- "$@"
  elif command -v setpriv >/dev/null 2>&1; then
    if [ -n "$SOCK_GROUP" ]; then
      exec setpriv --reuid=10001 --regid=10001 --groups="$SOCK_GROUP" "$@"
    fi
    exec setpriv --reuid=10001 --regid=10001 --clear-groups "$@"
  elif command -v su >/dev/null 2>&1; then
    if [ -n "$SOCK_GROUP" ]; then
      exec su -g cdt -G "$SOCK_GROUP" cdt -s /bin/sh -c 'exec "$@"' sh "$@"
    fi
    exec su cdt -s /bin/sh -c 'exec "$@"' sh "$@"
  else
    echo "警告：容器内没有 runuser/setpriv/su，改以 root 身份启动（数据目录权限已修好）" >&2
    exec "$@"
  fi
}

if [ "$#" -gt 0 ]; then
  drop_privs "$@"
else
  drop_privs /app/cdt-server
fi
