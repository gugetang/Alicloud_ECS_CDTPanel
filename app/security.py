"""密码哈希、会话、凭据加密、登录限速。只用 cryptography + 标准库。

密码：PBKDF2-HMAC-SHA256 260k 轮（与参考项目同口径）。
凭据：AES-GCM，主密钥 32 字节存 data/master.key，丢了无法解密 AK Secret。
主密钥备份（H3）：每次读到有效主密钥时，自动同步一份
 data/master.key.bak（0600，原子写入）。主文件损坏时先用备份恢复；
备份也没有/也损坏时生成新密钥继续启动，旧的加密 AK 无法解密，
需重新录入——面板不再因此拒绝启动。
会话：32 字节随机 token，内存表 + 过期时间；登录失败 5 次锁定 15 分钟。
"""
from __future__ import annotations

import base64
import hashlib
import hmac
import logging
import os
import secrets
import threading
import time

from cryptography.hazmat.primitives.ciphers.aead import AESGCM

from . import settings

log = logging.getLogger("cdt.security")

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

# 进程内主密钥状态：ok / restored_from_backup / regenerated。
# 一旦发生过恢复/重建就保持到进程结束——状态接口据此提示；
# “某个账户的 AK 是否失效”则由 secret_needs_reentry() 按实际解密
# 结果判断，重新录入 AK 后自动恢复，不依赖这个状态。
_master_key_status: dict[str, str] = {"status": "ok", "detail": ""}
_master_key_status_lock = threading.Lock()


def get_master_key_status() -> dict[str, str]:
    """当前进程的主密钥状态（不含任何密钥材料）。"""
    with _master_key_status_lock:
        return dict(_master_key_status)


def reset_master_key_status() -> None:
    """测试用：清空进程内主密钥状态。"""
    with _master_key_status_lock:
        _master_key_status.update({"status": "ok", "detail": ""})


def _set_master_key_status(status: str, detail: str) -> None:
    with _master_key_status_lock:
        _master_key_status.update({"status": status, "detail": detail})


def _backup_path():
    # 从当前 MASTER_KEY_PATH 派生（测试会 monkeypatch 它），不要在
    # 模块加载时写死路径。
    return settings.MASTER_KEY_PATH.with_name("master.key.bak")


def _read_raw(path):
    try:
        return path.read_bytes()
    except OSError:
        return None


def _read_valid_key(path) -> bytes | None:
    raw = _read_raw(path)
    if raw is None or len(raw) < 32:
        return None
    return raw[:32]


def _write_file_atomic_0600(path, key: bytes) -> None:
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


def ensure_master_key_backup(key: bytes | None = None) -> bool:
    """把主密钥同步到 master.key.bak（0600，原子写入）。

    备份已是同一把密钥时不写盘。备份写失败只记警告、不影响启动——
    备份是兜底，不是启动前置条件。key 为空时读当前主文件。
    """
    try:
        if key is None:
            key = _read_valid_key(settings.MASTER_KEY_PATH)
            if key is None:
                return False
        backup = _backup_path()
        if _read_valid_key(backup) == key:
            return True
        _write_file_atomic_0600(backup, key)
        return True
    except OSError as exc:
        log.warning("主密钥备份写入失败（%s）：%s", _backup_path(), exc)
        return False


def write_master_key_atomic(key: bytes) -> None:
    """原子写主密钥：先写同目录临时文件（0o600）再 os.replace。

    直接 write_bytes 一旦写一半（进程被杀、磁盘满）就会留下一个
    长度不足 32 字节的 master.key。临时文件 + 原子重命名保证
    master.key 要么是旧的完整密钥，要么是新的完整密钥，不会出现
    半截文件。写完后同步更新 master.key.bak，否则下次主文件损坏
    时会用旧备份恢复，恢复出来的是旧密钥，解不开新密钥加密的 AK。
    备份恢复（backup.py）复用。
    """
    path = settings.MASTER_KEY_PATH
    settings.ensure_dirs()
    _write_file_atomic_0600(path, key)
    ensure_master_key_backup(key)


def _recover_corrupt_key(raw: bytes | None) -> bytes:
    """主文件损坏时的处理（调用时已持 _master_key_lock）。

    1) 把损坏文件留档为 master.key.corrupt-<时间戳>（原文件不动，
       后续原子写会替换它）；
    2) 备份有效 → 用备份恢复主文件，正常启动；
    3) 备份无效/缺失 → 生成新密钥继续启动，不拒绝启动；旧的加密
       AK 无法解密，需重新录入（状态里记下来，面板据此提示）。
    """
    path = settings.MASTER_KEY_PATH
    if raw is not None:
        try:
            path.with_name(
                f"{path.name}.corrupt-{int(time.time())}"
            ).write_bytes(raw)
        except OSError:
            pass
    backup_key = _read_valid_key(_backup_path())
    if backup_key is not None:
        write_master_key_atomic(backup_key)
        _set_master_key_status(
            "restored_from_backup",
            "主密钥文件已损坏，已用备份 master.key.bak 恢复；请检查磁盘，并重新备份。",
        )
        log.warning(
            "主密钥文件已损坏（仅 %s 字节），已用备份恢复",
            len(raw) if raw is not None else 0,
        )
        return backup_key
    key = os.urandom(32)
    write_master_key_atomic(key)
    _set_master_key_status(
        "regenerated",
        "主密钥文件已损坏且无有效备份，已生成新密钥继续启动；"
        "旧的加密 AK 无法解密，请重新录入 AccessKey Secret。",
    )
    log.warning(
        "主密钥文件已损坏（仅 %s 字节）且无有效备份，已生成新密钥；"
        "旧的加密 AK 需重新录入",
        len(raw) if raw is not None else 0,
    )
    return key


def get_master_key() -> bytes:
    path = settings.MASTER_KEY_PATH
    with _master_key_lock:
        if path.exists():
            raw = _read_raw(path)
            if raw is not None and len(raw) >= 32:
                key = raw[:32]
                ensure_master_key_backup(key)
                return key
            # 文件存在但长度不足 32 字节（写一半、磁盘损坏、备份恢复写坏）。
            # 旧写法静默生成新密钥覆盖，之后全部 AES-GCM 加密的 AK Secret
            # 都解不开，等于永久丢失；PR #83 第一版改为拒绝启动。用户决定
            # 两种都保留：先用备份恢复，备份也没有时生成新密钥继续启动，
            # 旧 AK 标记失效、可重新录入。
            return _recover_corrupt_key(raw)
        # 主文件不存在：先看备份——数据目录被重建、主文件被误删时，
        # 用备份恢复比生成新密钥好（旧 AK 还能用）。
        backup_key = _read_valid_key(_backup_path())
        if backup_key is not None:
            write_master_key_atomic(backup_key)
            _set_master_key_status(
                "restored_from_backup",
                "主密钥文件缺失，已用备份 master.key.bak 恢复；请检查数据目录。",
            )
            log.warning("主密钥文件缺失，已用备份恢复")
            return backup_key
        settings.ensure_dirs()
        key = os.urandom(32)
        try:
            # O_EXCL + 0o600：多进程首次启动时只有一个能建文件，其余进程
            # 读到已建好的密钥，不会互相覆盖；权限一步到位，没有
            # “先按默认 umask 落盘、再 chmod”的窗口。
            fd = os.open(path, os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600)
        except FileExistsError:
            raw = _read_raw(path)
            if raw is not None and len(raw) >= 32:
                ensure_master_key_backup(raw[:32])
                return raw[:32]
            return _recover_corrupt_key(raw)
        try:
            os.write(fd, key)
            os.fsync(fd)
        finally:
            os.close(fd)
        ensure_master_key_backup(key)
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


def secret_needs_reentry(stored: str) -> bool:
    """存的 AK Secret 是否已无法解密、需要重新录入。

    只有 aesgcm$ 密文且用当前主密钥解不开时才为真；没存 Secret、
    或旧明文兼容值都不算“失效”。主密钥更换后，旧密文一律为真。
    """
    if not stored or not stored.startswith("aesgcm$"):
        return False
    try:
        raw = base64.b64decode(stored[len("aesgcm$"):])
        AESGCM(get_master_key()).decrypt(raw[:12], raw[12:], None)
        return False
    except Exception:
        return True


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
