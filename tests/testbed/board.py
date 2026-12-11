#!/usr/bin/env python3
"""PTY-backed fake serial board for SerialGateway integration tests.

The script allocates a PTY pair with ``os.openpty()``, keeps the master side
open, and writes the slave device path (``/dev/pts/N``) to ``--path-file``.
The test harness then creates a ``COM3 -> /dev/pts/N`` symlink in the gateway
working directory because SerialGateway's PortMapping only parses the COM
name and ``serial.Open`` opens the device path verbatim.

The board speaks a tiny newline-delimited line protocol:

    help            list commands
    status          one-line status
    uname           fake kernel identification
    echo <text>     echo the text back

Behaviour knobs are meant to exercise a client's stream parser:

    --slow-ms N     sleep N ms before the response and between response lines
    --silent        consume input but never write a response
    --noise         emit an extra noisy line (ANSI colour, kernel-like) first
    --crlf          terminate lines with CRLF instead of LF
    --banner        emit a boot banner as soon as the PTY is created

The board tolerates the gateway closing and reopening the slave: reads return
EIO while no slave is open and the process simply waits for the next open.
"""

from __future__ import annotations

import argparse
import errno
import os
import select
import signal
import sys
import time

ANSI_NOISE = "\x1b[32m[noise]\x1b[0m spurious irq on uart1, no action taken"
KERNEL_NOISE = "[noise] sg-testbed: link flap detected, retrying autoneg"


class Board:
    def __init__(self, args: argparse.Namespace) -> None:
        self.args = args
        self.master_fd = -1
        self.slave_path = ""
        self.buffer = bytearray()
        self.started = time.monotonic()
        self.commands = 0
        self.noise_seq = 0
        self.stopping = False

    # -- setup -----------------------------------------------------------
    def open_pty(self) -> None:
        master_fd, slave_fd = os.openpty()
        self.master_fd = master_fd
        self.slave_path = os.ttyname(slave_fd)
        # Do not keep the slave open: the gateway must be the only slave
        # holder so closing it produces the same EIO/"disconnect" behaviour
        # as a real COM port disappearing.
        os.close(slave_fd)
        os.set_blocking(master_fd, False)

    def write_path_file(self) -> None:
        tmp = self.args.path_file + ".tmp"
        with open(tmp, "w", encoding="utf-8") as fh:
            fh.write(self.slave_path + "\n")
            fh.flush()
            os.fsync(fh.fileno())
        os.replace(tmp, self.args.path_file)

    # -- output ----------------------------------------------------------
    def emit(self, lines: list[str]) -> None:
        if self.args.silent or not lines:
            return
        sep = "\r\n" if self.args.crlf else "\n"
        for line in lines:
            if self.stopping:
                return
            if self.args.slow_ms > 0:
                time.sleep(self.args.slow_ms / 1000.0)
            try:
                os.write(self.master_fd, (line + sep).encode("utf-8", "replace"))
            except OSError as exc:
                if exc.errno in (errno.EIO, errno.EBADF):
                    return
                raise

    def emit_noise(self) -> None:
        if not self.args.noise:
            return
        self.noise_seq += 1
        self.emit([
            f"{KERNEL_NOISE} seq={self.noise_seq}",
            f"{ANSI_NOISE} seq={self.noise_seq}",
        ])

    # -- protocol --------------------------------------------------------
    def respond(self, line: str) -> None:
        self.commands += 1
        self.emit_noise()
        cmd, _, rest = line.partition(" ")
        rest = rest.strip()
        if cmd == "help":
            self.emit([
                "help - list available commands",
                "status - show board status",
                "uname - print kernel identification",
                "echo <text> - echo text back",
            ])
        elif cmd == "status":
            uptime = int(time.monotonic() - self.started)
            mode = []
            if self.args.slow_ms:
                mode.append(f"slow={self.args.slow_ms}ms")
            if self.args.silent:
                mode.append("silent")
            if self.args.noise:
                mode.append("noise")
            if self.args.crlf:
                mode.append("crlf")
            self.emit([
                f"{self.args.name} status: uptime={uptime}s commands={self.commands} "
                f"baud=115200 mode={','.join(mode) or 'normal'}"
            ])
        elif cmd == "uname":
            self.emit([f"Linux {self.args.name} 6.1.0-sgtestbed #1 SMP PREEMPT_DYNAMIC x86_64 GNU/Linux"])
        elif cmd == "echo":
            self.emit([rest])
        elif cmd == "":
            return
        else:
            self.emit([f"ERR unknown command: {line}"])

    def feed(self, data: bytes) -> None:
        self.buffer.extend(data)
        while True:
            idx = self.buffer.find(b"\n")
            if idx < 0:
                break
            raw = bytes(self.buffer[:idx])
            del self.buffer[: idx + 1]
            line = raw.decode("utf-8", "replace").rstrip("\r")
            if line.strip() == "":
                continue
            self.respond(line)

    # -- main loop -------------------------------------------------------
    def run(self) -> int:
        self.open_pty()
        self.write_path_file()
        print(
            f"board {self.args.name} ready on {self.slave_path} "
            f"(slow_ms={self.args.slow_ms} silent={self.args.silent} "
            f"noise={self.args.noise} crlf={self.args.crlf})",
            file=sys.stderr,
            flush=True,
        )
        if self.args.banner:
            self.emit([f"{self.args.name} boot: sg-testbed uart ready, baud=115200"])

        while not self.stopping:
            try:
                readable, _, _ = select.select([self.master_fd], [], [], 0.2)
            except InterruptedError:
                continue
            except OSError as exc:
                if exc.errno == errno.EBADF:
                    break
                raise
            if not readable:
                continue
            try:
                data = os.read(self.master_fd, 4096)
            except BlockingIOError:
                continue
            except OSError as exc:
                if exc.errno in (errno.EIO, errno.EBADF):
                    # No slave open (gateway closed / not started yet).
                    time.sleep(0.05)
                    continue
                raise
            if not data:
                time.sleep(0.05)
                continue
            if self.args.verbose:
                print(f"rx {data!r}", file=sys.stderr, flush=True)
            self.feed(data)

        try:
            os.close(self.master_fd)
        except OSError:
            pass
        return 0

    def stop(self, *_: object) -> None:
        self.stopping = True


def parse_args(argv: list[str]) -> argparse.Namespace:
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    parser.add_argument("--name", default="srv-a", help="board name used in status/uname output")
    parser.add_argument("--path-file", required=True, help="write the PTY slave path to this file")
    parser.add_argument("--slow-ms", type=int, default=0, help="delay before each response line")
    parser.add_argument("--silent", action="store_true", help="never write a response")
    parser.add_argument("--noise", action="store_true", help="emit ANSI/kernel-looking noise before responses")
    parser.add_argument("--crlf", action="store_true", help="terminate output lines with CRLF")
    parser.add_argument("--banner", action="store_true", help="emit a boot banner once at startup")
    parser.add_argument("--verbose", action="store_true", help="log received bytes to stderr")
    return parser.parse_args(argv)


def main(argv: list[str]) -> int:
    args = parse_args(argv)
    if args.slow_ms < 0:
        print("--slow-ms must be >= 0", file=sys.stderr)
        return 2
    board = Board(args)
    signal.signal(signal.SIGTERM, board.stop)
    signal.signal(signal.SIGINT, board.stop)
    return board.run()


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
