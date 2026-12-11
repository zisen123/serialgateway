# SerialGateway：回收被本机 adb fork-server 占用的远端回环端口。
#
# 在远端 Linux 上以 python3 -I -c 脚本 端口 的方式运行，由网关 go:embed 整体内嵌，
# 不是可导入的模块。
#
# 输出固定的单行 JSON：
#   {"state":"reclaimed"|"refused","reason":"枚举值"[,"pid":N]}
# 退出码：reclaimed 为 0，refused（含所有异常，一律 fail closed）为 3。
#
# 适用范围：只防止意外误占，不承诺抵御同 UID 下的恶意进程。
#
# 属主证明范围有限：只证明被发信号的进程通过可读 fd 表持有精确的 socket inode，
# 且所有可读的持有者就是它一个。读不到 fd 表的进程（其他用户、non-dumpable 进程）
# 不作为唯一性证明，也绝不会被发信号。
#
# 脚本不读环境变量，不使用 kill(2)、SIGKILL、sudo，只通过 pidfd 向唯一确认的属主发 SIGTERM。

import os
import re
import select
import signal
import socket
import struct
import sys
import time

REASONS = frozenset((
    "terminated",
    "unsupported_platform", "bad_args", "bad_port", "reserved_port",
    "bad_uid", "root_refused", "parent_gone", "parent_changed", "hangup",
    "no_pidfd", "proc_unreadable", "proc_parse",
    "no_listener", "conflicting_listener", "socket_uid_mismatch",
    "owner_unknown", "owner_ambiguous", "owner_unprovable",
    "process_gone", "target_is_ancestor", "identity_unreadable",
    "uid_mismatch", "exe_mismatch", "argv_mismatch", "state_changed",
    "signal_failed", "new_holder", "timeout", "internal_error",
))

ALARM_SECONDS = 4        # 兜底：无论如何脚本自己在此时限内结束
LATEST_SIGNAL = 2.0      # 启动后超过此时间不再发信号
WAIT_AFTER_SIGNAL = 1.8  # 发信号后等待监听消失的时长
SYS_PIDFD_SEND_SIGNAL = 424
SYS_PIDFD_OPEN = 434

STATE = {"sent": None}


class Refuse(Exception):
    def __init__(self, reason):
        Exception.__init__(self, reason)
        self.reason = reason


def emit(state, reason, pid=None):
    if reason not in REASONS:
        reason = "internal_error"
    out = "{" + "\"state\":\"%s\",\"reason\":\"%s\"" % (state, reason)
    if pid is not None:
        out += ",\"pid\":%d" % int(pid)
    out += "}\n"
    try:
        os.write(1, out.encode("ascii"))
    except BaseException:
        pass


def finish(code, state, reason, pid=None):
    emit(state, reason, pid)
    os._exit(code)


def on_alarm(signum, frame):
    finish(3, "refused", "timeout", STATE["sent"])


def on_hangup(signum, frame):
    # SSH 会话正在断开：立即停止，这里不发任何信号。
    finish(3, "refused", "hangup", STATE["sent"])


# ---------------------------------------------------------------- 参数

def parse_port(argv):
    if len(argv) != 2:
        raise Refuse("bad_args")
    text = argv[1]
    if re.fullmatch("[0-9]{1,5}", text) is None or text[0] == "0":
        raise Refuse("bad_port")
    port = int(text)
    if port > 65535:
        raise Refuse("bad_port")
    if port == 5037:
        raise Refuse("reserved_port")
    return port


def current_uid():
    if not hasattr(os, "getresuid"):
        raise Refuse("bad_uid")
    real, eff, saved = os.getresuid()
    if not (real == eff == saved == os.getuid() == os.geteuid()):
        raise Refuse("bad_uid")
    if real == 0:
        raise Refuse("root_refused")
    return real


# ------------------------------------------------------------------ procfs

def read_file(path, limit=16 * 1024 * 1024):
    with open(path, "rb") as handle:
        data = handle.read(limit + 1)
    if len(data) > limit:
        raise Refuse("proc_parse")
    return data


def net_listeners(port):
    """该本地端口上所有 LISTEN 的 socket：[(是否 127.0.0.1, uid, inode)]。"""
    loopback = struct.unpack("=I", socket.inet_aton("127.0.0.1"))[0]
    found = []
    for path, v6 in (("/proc/net/tcp", False), ("/proc/net/tcp6", True)):
        try:
            data = read_file(path)
        except FileNotFoundError:
            if v6:
                continue  # 主机未启用 IPv6
            raise Refuse("proc_unreadable")
        except OSError:
            raise Refuse("proc_unreadable")
        lines = data.decode("ascii", "replace").split("\n")
        try:
            for line in lines[1:]:
                if not line.strip():
                    continue
                fields = line.split()
                if len(fields) < 10:
                    raise Refuse("proc_parse")
                if fields[3] != "0A":
                    continue
                addr, sep, port_hex = fields[1].partition(":")
                if not sep or int(port_hex, 16) != port:
                    continue
                exact = (not v6) and len(addr) == 8 and int(addr, 16) == loopback
                item = (exact, int(fields[7]), int(fields[9]))
                # 分块读取 /proc/net/tcp 时 seq_file 可能把同一个 socket 重复输出；
                # inode 唯一标识 socket，完全相同的条目去重是安全的，不同 inode 仍然保留并拒绝。
                if item not in found:
                    found.append(item)
        except ValueError:
            raise Refuse("proc_parse")
    return found


def judge_listeners(found, uid):
    """必须只有一个属于当前 UID 的精确 127.0.0.1:PORT 监听；返回其 inode。"""
    if not found:
        raise Refuse("no_listener")
    if len(found) != 1 or not found[0][0]:
        raise Refuse("conflicting_listener")  # 通配、IPv6 或重复监听
    if found[0][1] != uid:
        raise Refuse("socket_uid_mismatch")
    if found[0][2] <= 0:
        raise Refuse("proc_parse")
    return found[0][2]


def status_uids(pid):
    text = read_file("/proc/%d/status" % pid, 65536).decode("ascii", "replace")
    for line in text.split("\n"):
        if line.startswith("Uid:"):
            parts = line.split()[1:]
            if len(parts) != 4:
                raise Refuse("proc_parse")
            return [int(x) for x in parts]
    raise Refuse("proc_parse")


def parent_of(pid):
    stat = read_file("/proc/%d/stat" % pid, 65536).decode("ascii", "replace")
    return int(stat[stat.rindex(")") + 1:].split()[1])


SOCKET_RE = re.compile(r"socket:\[([0-9]+)\]")


def scan_owners(inode):
    """返回可读 fd 表中持有该 socket inode 的 pid 集合。

    只证明返回的进程持有它。读不到 fd 表的进程（其他用户、non-dumpable 进程）被跳过，
    因此结果不等于“没有别人持有”（例如经 SCM_RIGHTS 传递）。隐藏进程绝不会被发信号。
    """
    holders = set()
    try:
        names = os.listdir("/proc")
    except OSError:
        raise Refuse("proc_unreadable")
    for name in names:
        if re.fullmatch("[0-9]+", name) is None:
            continue
        fd_dir = "/proc/%d/fd" % int(name)
        try:
            fds = os.listdir(fd_dir)
        except (FileNotFoundError, ProcessLookupError, PermissionError):
            continue
        except OSError:
            raise Refuse("owner_unprovable")
        for fd in fds:
            try:
                target = os.readlink(fd_dir + "/" + fd)
            except (FileNotFoundError, ProcessLookupError, PermissionError):
                continue
            except OSError:
                raise Refuse("owner_unprovable")
            match = SOCKET_RE.fullmatch(target)
            if match is not None and int(match.group(1)) == inode:
                holders.add(int(name))
    return holders


def locate_owner(port, uid):
    inode = judge_listeners(net_listeners(port), uid)
    holders = scan_owners(inode)
    if not holders:
        raise Refuse("owner_unknown")
    if len(holders) != 1:
        raise Refuse("owner_ambiguous")
    return inode, next(iter(holders))


def ancestors():
    chain = set([os.getpid()])
    pid = os.getppid()
    for _ in range(64):
        if pid <= 0 or pid in chain:
            break
        chain.add(pid)
        try:
            pid = parent_of(pid)
        except (OSError, ValueError, IndexError):
            break
    return chain


# ------------------------------------------------------------ 进程身份

def check_identity(pid, uid, port):
    try:
        if any(x != uid for x in status_uids(pid)):
            raise Refuse("uid_mismatch")
        exe = os.readlink("/proc/%d/exe" % pid)
        raw = read_file("/proc/%d/cmdline" % pid, 65536)
    except (FileNotFoundError, ProcessLookupError):
        raise Refuse("process_gone")
    except OSError:
        raise Refuse("identity_unreadable")
    except ValueError:
        raise Refuse("proc_parse")
    if os.path.basename(exe) != "adb":
        raise Refuse("exe_mismatch")
    if not raw.endswith(b"\x00"):
        raise Refuse("argv_mismatch")
    argv = raw[:-1].split(b"\x00")
    if os.path.basename(argv[0]) != b"adb":
        raise Refuse("argv_mismatch")
    rest = argv[1:]
    base = [b"-L", b"tcp:" + str(port).encode("ascii"), b"fork-server", b"server"]
    if rest == base:
        return
    if (len(rest) == 6 and rest[:4] == base and rest[4] == b"--reply-fd"
            and re.fullmatch(rb"[0-9]{1,10}", rest[5]) is not None):
        return
    raise Refuse("argv_mismatch")


# ------------------------------------------------------------------- pidfd

# 原始 syscall 回退只用于已确认 pidfd 系统调用号（424/434）的架构，其余一律拒绝。
KNOWN_SYSCALL_MACHINES = frozenset(("x86_64", "aarch64"))


def libc_syscall(number, *args):
    # 32 位 Python 跑在 64 位内核上时 uname 相同但 syscall ABI 不同，因此还要求 64 位指针。
    if (sys.platform != "linux" or os.uname().machine not in KNOWN_SYSCALL_MACHINES
            or struct.calcsize("P") != 8):
        raise Refuse("no_pidfd")
    try:
        import ctypes
        libc = ctypes.CDLL(None, use_errno=True)
        libc.syscall.restype = ctypes.c_long
        ret = libc.syscall(ctypes.c_long(number), *[ctypes.c_long(a) for a in args])
        err = ctypes.get_errno()
    except (ImportError, OSError, AttributeError, ValueError):
        raise Refuse("no_pidfd")
    if ret < 0:
        raise OSError(err, "syscall")
    return ret


def pidfd_open(pid):
    # os.pidfd_open 自 Python 3.9 起提供；旧解释器改用等价的原始 syscall，不支持时拒绝。
    try:
        opener = getattr(os, "pidfd_open", None)
        if opener is not None:
            return opener(pid)
        return libc_syscall(SYS_PIDFD_OPEN, pid, 0)
    except OSError as exc:
        if exc.errno == 3:  # ESRCH
            raise Refuse("process_gone")
        raise Refuse("no_pidfd")


def pidfd_terminate(pidfd):
    try:
        sender = getattr(signal, "pidfd_send_signal", None)
        if sender is not None:
            sender(pidfd, signal.SIGTERM)
        else:
            libc_syscall(SYS_PIDFD_SEND_SIGNAL, pidfd, int(signal.SIGTERM), 0, 0)
    except OSError as exc:
        if exc.errno == 3:  # ESRCH：进程已不存在
            raise Refuse("process_gone")
        raise Refuse("signal_failed")


def require_alive(pidfd):
    poller = select.poll()
    poller.register(pidfd, select.POLLIN)
    if poller.poll(0):
        raise Refuse("process_gone")


def check_pidfd_pid(pidfd, pid):
    try:
        text = read_file("/proc/self/fdinfo/%d" % pidfd, 65536).decode("ascii", "replace")
    except OSError:
        return
    for line in text.split("\n"):
        if line.startswith("Pid:"):
            try:
                if int(line.split()[1]) != pid:
                    raise Refuse("process_gone")
            except (IndexError, ValueError):
                raise Refuse("proc_parse")


# --------------------------------------------------------------------- 主流程

def check_stdout():
    """承载结果的 SSH 通道必须仍有读端。

    对端关闭时，fd 1 会出现 POLLERR（管道）或 POLLHUP（socketpair）。
    不能用 stdin 判断：网关可能一开始就关闭它。
    """
    poller = select.poll()
    poller.register(1, select.POLLOUT)
    for _fd, event in poller.poll(0):
        if event & (select.POLLERR | select.POLLHUP | select.POLLNVAL):
            raise Refuse("hangup")


def check_parent(parent):
    """启动本脚本的进程（SSH 会话）必须仍然存在。"""
    if parent <= 1 or os.getppid() != parent:
        raise Refuse("parent_changed")
    try:
        text = read_file("/proc/%d/status" % parent, 65536).decode("ascii", "replace")
    except OSError:
        raise Refuse("parent_changed")
    for line in text.split("\n"):
        if line.startswith("State:"):
            if line.split()[1] in ("Z", "X"):
                raise Refuse("parent_changed")
            return
    raise Refuse("parent_changed")


def run(start):
    if not sys.platform.startswith("linux"):
        raise Refuse("unsupported_platform")
    port = parse_port(sys.argv)
    uid = current_uid()
    parent = os.getppid()
    if parent <= 1:
        raise Refuse("parent_gone")

    inode, pid = locate_owner(port, uid)
    if pid in ancestors():
        raise Refuse("target_is_ancestor")

    pidfd = pidfd_open(pid)
    try:
        check_pidfd_pid(pidfd, pid)
        require_alive(pidfd)
        check_identity(pid, uid, port)
        require_alive(pidfd)

        # 持有同一个 pidfd 的前提下，在发信号前独立再确认一次，避免误中被复用的 PID。
        inode2, pid2 = locate_owner(port, uid)
        if inode2 != inode or pid2 != pid:
            raise Refuse("state_changed")

        # 紧贴发信号的最后复验：先核身份，再核会话、截止时间与存活，
        # 保证身份检查之后不再夹带耗时步骤，也不会迟到发信号。
        if judge_listeners(net_listeners(port), uid) != inode:
            raise Refuse("state_changed")
        check_identity(pid, uid, port)
        check_parent(parent)
        check_stdout()
        if time.monotonic() - start > LATEST_SIGNAL:
            raise Refuse("timeout")
        require_alive(pidfd)

        STATE["sent"] = pid
        pidfd_terminate(pidfd)
    finally:
        try:
            os.close(pidfd)
        except OSError:
            pass

    deadline = time.monotonic() + WAIT_AFTER_SIGNAL
    while True:
        found = net_listeners(port)
        if not found:
            return "reclaimed", "terminated"
        if any(item[2] != inode for item in found):
            raise Refuse("new_holder")
        if time.monotonic() >= deadline:
            raise Refuse("timeout")
        time.sleep(0.05)


def main():
    start = time.monotonic()
    try:
        signal.signal(signal.SIGALRM, on_alarm)
        signal.alarm(ALARM_SECONDS)
        for name in ("SIGHUP", "SIGTERM", "SIGINT", "SIGQUIT"):
            signal.signal(getattr(signal, name), on_hangup)
        state, reason = run(start)
    except Refuse as exc:
        finish(3, "refused", exc.reason, STATE["sent"])
    except BaseException:
        finish(3, "refused", "internal_error", STATE["sent"])
    finish(0, state, reason, STATE["sent"])


main()
