"""密码哈希、会话、凭据加密、登录限速。只用 cryptography + 标准库。

密码：PBKDF2-HMAC-SHA256 260k 轮（与参考项目同口径）。
凭据：AES-GCM，主密钥 32 字节存 data/master.key，丢了无法解密 AK Secret。
会话：32 字节随机 token，内存表 + 过期时间；登录失败 5 次锁定 15 分钟。
"""
from __future__ import annotations

import base64
import hashlib
import hmac
import os
import secrets
import threading
import time

from cryptography.hazmat.primitives.ciphers.aead import AESGCM

from . import settings

PBKDF2_ROUNDS = 260_000
SESSION_TTL = 14 * 24 * 3600
MAX_FAILS = 5
LOCK_SECONDS = 15 * 60

_sessions: dict[str, float] = {}
_sessions_lock = threading.Lock()
_fails: dict[str, list[float]] = {}
_fails_lock = threading.Lock()


def hash_password(password: str) -> str:
    salt = os.urandom(16)
    digest = hashlib.pbkdf2_hmac("sha256", password.encode(), salt, PBKDF2_ROUNDS)
    return "pbkdf2_sha256${}${}${}".format(
        PBKDF2_ROUNDS,
        base64.b64encode(salt).decode(),
        base64.b64encode(digest).decode(),
    )


def verify_password(password: str, stored: str) -> bool:
    try:
        algo, rounds, salt_b64, digest_b64 = stored.split("$")
        if algo != "pbkdf2_sha256":
            return False
        salt = base64.b64decode(salt_b64)
        expected = base64.b64decode(digest_b64)
        actual = hashlib.pbkdf2_hmac("sha256", password.encode(), salt, int(rounds))
        return hmac.compare_digest(expected, actual)
    except Exception:
        return False


_master_key_lock = threading.Lock()


def write_master_key_atomic(key: bytes) -> None:
    """原子写主密钥：先写同目录临时文件（0o600）再 os.replace。

    直接 write_bytes 一旦写一半（进程被杀、磁盘满）就会留下一个
    长度不足 32 字节的 master.key，旧 get_master_key 会静默覆盖它
    （H3）。临时文件 + 原子重命名保证 master.key 要么是旧的完整密钥，
    要么是新的完整密钥，不会出现半截文件。备份恢复（backup.py）复用。
    """
    path = settings.MASTER_KEY_PATH
    settings.ensure_dirs()
    tmp = path.with_name(f".{path.name}.tmp-{os.getpid()}")
    fd = os.open(tmp, os.O_WRONLY | os.O_CREAT | os.O_TRUNC, 0o600)
    try:
        os.write(fd, key)
        os.fsync(fd)
    finally:
        os.close(fd)
    try:
        os.chmod(tmp, 0o600)
    except OSError:
        pass
    os.replace(tmp, path)


def get_master_key() -> bytes:
    path = settings.MASTER_KEY_PATH
    with _master_key_lock:
        if path.exists():
            raw = path.read_bytes()
            if len(raw) >= 32:
                return raw[:32]
            # H3：文件存在但长度不足 32 字节（写一半、磁盘损坏、备份恢复写坏）。
            # 旧写法静默生成新密钥覆盖，之后全部 AES-GCM 加密的 AK Secret
            # 都解不开，等于永久丢失。绝不自动覆盖：先把损坏文件留档，
            # 再拒绝启动；损坏文件本身已无法解密，请用备份恢复主密钥。
            try:
                path.with_name(
                    f"{path.name}.corrupt-{int(time.time())}").write_bytes(raw)
            except OSError:
                pass
            raise RuntimeError(
                f"主密钥文件 {path} 已损坏（仅 {len(raw)} 字节，需要 32 字节），"
                "已拒绝自动生成新密钥覆盖它（否则全部加密 AK 将永久无法解密）。"
                "请用备份恢复主密钥；若确认不再需要旧的加密 AK，"
                "可删除该文件后重启生成新密钥。"
            )
        settings.ensure_dirs()
        key = os.urandom(32)
        try:
            # O_EXCL + 0o600：多进程首次启动时只有一个能建文件，其余进程
            # 读到已建好的密钥，不会互相覆盖；权限一步到位，没有
            # “先按默认 umask 落盘、再 chmod”的窗口。
            fd = os.open(path, os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600)
        except FileExistsError:
            raw = path.read_bytes()
            if len(raw) >= 32:
                return raw[:32]
            raise RuntimeError(
                f"主密钥文件 {path} 已损坏（仅 {len(raw)} 字节，需要 32 字节），"
                "已拒绝自动生成新密钥覆盖它。请用备份恢复主密钥。"
            )
        try:
            os.write(fd, key)
            os.fsync(fd)
        finally:
            os.close(fd)
        return key


def encrypt_secret(plain: str) -> str:
    if not plain:
        return ""
    nonce = os.urandom(12)
    ct = AESGCM(get_master_key()).encrypt(nonce, plain.encode(), None)
    return "aesgcm$" + base64.b64encode(nonce + ct).decode()


def decrypt_secret(stored: str) -> str:
    if not stored:
        return ""
    if not stored.startswith("aesgcm$"):
        return stored  # 旧明文兼容：读出后由调用方重新加密
    try:
        raw = base64.b64decode(stored[len("aesgcm$"):])
        return AESGCM(get_master_key()).decrypt(raw[:12], raw[12:], None).decode()
    except Exception:
        return ""


def new_session() -> str:
    token = secrets.token_urlsafe(32)
    with _sessions_lock:
        _sessions[token] = time.time() + SESSION_TTL
    return token


def check_session(token: str | None) -> bool:
    if not token:
        return False
    with _sessions_lock:
        exp = _sessions.get(token)
        if exp and exp > time.time():
            return True
        _sessions.pop(token, None)
    return False


def revoke_session(token: str | None) -> None:
    if token:
        with _sessions_lock:
            _sessions.pop(token, None)


def record_login_fail(key: str) -> None:
    now = time.time()
    with _fails_lock:
        lst = [t for t in _fails.get(key, []) if now - t < LOCK_SECONDS]
        lst.append(now)
        _fails[key] = lst


def login_locked(key: str) -> bool:
    now = time.time()
    with _fails_lock:
        lst = [t for t in _fails.get(key, []) if now - t < LOCK_SECONDS]
        _fails[key] = lst
        return len(lst) >= MAX_FAILS


def clear_login_fails(key: str) -> None:
    with _fails_lock:
        _fails.pop(key, None)
