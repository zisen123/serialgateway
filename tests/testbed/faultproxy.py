#!/usr/bin/env python3
"""Optional HTTP fault-injection proxy for SerialGateway client tests.

It sits between the client CLI and one gateway instance and can:

  --delay-ms N          delay every response chunk by N milliseconds
  --status CODE         answer matching requests with a fixed error status
                        (default path filter: /exec)
  --fail-path PREFIX    path prefix that --status applies to (repeatable)
  --drop-after BYTES    abruptly reset the connection once N response body
                        bytes have been forwarded (tests truncation/断流)
  --drop-prob F         reset the connection with probability F at each chunk
  --malformed-sse       corrupt text/event-stream frames: truncated payloads,
                        merged events, invalid UTF-8, no "event: done"

Examples:

  # 500 for /exec on a proxy that fronts srv-a
  python3 faultproxy.py --listen 127.0.0.1:19180 \
      --target 127.0.0.1:19080 --status 500 --fail-path /exec

  # slow, then cut the stream after 64 body bytes
  python3 faultproxy.py --listen 127.0.0.1:19181 \
      --target 127.0.0.1:19080 --delay-ms 120 --drop-after 64

  # malformed SSE frames
  python3 faultproxy.py --listen 127.0.0.1:19182 \
      --target 127.0.0.1:19080 --malformed-sse

Only standard-library modules are used so the script also runs inside the
test image.
"""

from __future__ import annotations

import argparse
import random
import socket
import socketserver
import struct
import sys
import time
from typing import Iterable

MAX_HEAD = 64 * 1024
CHUNK = 4096


def log(verbose: bool, msg: str) -> None:
    if verbose:
        print(f"faultproxy: {msg}", file=sys.stderr, flush=True)


class ConnectionReset(Exception):
    """Raised internally to stop forwarding and RST the client socket."""


class ProxyHandler(socketserver.BaseRequestHandler):
    def setup(self) -> None:
        self.request.setsockopt(socket.IPPROTO_TCP, socket.TCP_NODELAY, 1)
        self.request.settimeout(30)

    # -- helpers ---------------------------------------------------------
    def recv_head(self, sock: socket.socket) -> bytes:
        data = bytearray()
        while b"\r\n\r\n" not in data:
            chunk = sock.recv(CHUNK)
            if not chunk:
                break
            data.extend(chunk)
            if len(data) > MAX_HEAD:
                raise ValueError("request head too large")
        return bytes(data)

    def send_head(self, data: bytes) -> None:
        if self.server.args.delay_ms > 0:
            time.sleep(self.server.args.delay_ms / 1000.0)
        self.request.sendall(data)

    def send_all(self, data: bytes) -> None:
        opts = self.server.args
        if opts.delay_ms > 0:
            time.sleep(opts.delay_ms / 1000.0)
        if opts.drop_prob > 0 and random.random() < opts.drop_prob:
            self.reset()
        if opts.drop_after > 0:
            remaining = opts.drop_after - self.sent_body
            if len(data) > remaining:
                if remaining > 0:
                    self.request.sendall(data[:remaining])
                self.sent_body = opts.drop_after
                log(opts.verbose, f"drop-after reached ({opts.drop_after} bytes), resetting")
                self.reset()
        self.request.sendall(data)
        self.sent_body += len(data)

    def reset(self) -> None:
        # SO_LINGER with zero timeout turns close() into an RST, which is what
        # a client sees when the peer vanishes mid-stream. Close here directly:
        # socketserver's shutdown_request() would otherwise send FIN first,
        # making the truncation look like a clean end of a close-delimited body.
        try:
            self.request.setsockopt(
                socket.SOL_SOCKET, socket.SO_LINGER, struct.pack("ii", 1, 0)
            )
            self.request.close()
        except OSError:
            pass
        raise ConnectionReset()

    # -- response injection ----------------------------------------------
    def inject_status(self, path: str) -> bool:
        opts = self.server.args
        if opts.status <= 0:
            return False
        route = path.split("?", 1)[0]
        if not any(pattern in route for pattern in opts.fail_path):
            return False
        reason = {400: "Bad Request", 500: "Internal Server Error", 502: "Bad Gateway", 503: "Service Unavailable"}.get(
            opts.status, "Injected"
        )
        body = b'{"error":"injected fault","source":"faultproxy"}'
        head = (
            f"HTTP/1.1 {opts.status} {reason}\r\n"
            "Content-Type: application/json\r\n"
            f"Content-Length: {len(body)}\r\n"
            "Connection: close\r\n\r\n"
        ).encode("ascii")
        log(opts.verbose, f"inject {opts.status} for {path}")
        self.request.sendall(head + body)
        return True

    # -- body forwarding -------------------------------------------------
    def dechunk(self, upstream: socket.socket, initial: bytes = b"") -> Iterable[bytes]:
        """Yield decoded chunked body bytes, starting from ``initial``."""
        buf = bytearray(initial)
        while True:
            while b"\r\n" not in buf:
                data = upstream.recv(CHUNK)
                if not data:
                    if buf:
                        yield bytes(buf)
                    return
                buf.extend(data)
            line, _, rest = bytes(buf).partition(b"\r\n")
            buf = bytearray(rest)
            try:
                size = int(line.split(b";")[0].strip(), 16)
            except ValueError:
                # Framing was not what we expected; pass the rest through.
                yield line + b"\r\n"
                yield bytes(buf)
                return
            if size == 0:
                # Consume trailing headers up to the blank line.
                while b"\r\n\r\n" not in buf and not buf.startswith(b"\r\n"):
                    data = upstream.recv(CHUNK)
                    if not data:
                        return
                    buf.extend(data)
                return
            while len(buf) < size + 2:
                data = upstream.recv(CHUNK)
                if not data:
                    return
                buf.extend(data)
            yield bytes(buf[:size])
            del buf[: size + 2]

    def stream_raw(self, upstream: socket.socket, initial: bytes = b"") -> None:
        if initial:
            self.send_all(initial)
        while True:
            data = upstream.recv(CHUNK)
            if not data:
                return
            self.send_all(data)

    def stream_mutated_sse(self, upstream: socket.socket, initial: bytes, chunked: bool) -> None:
        opts = self.server.args
        pending = bytearray()
        line_no = 0
        event_no = 0
        if chunked:
            chunks: Iterable[bytes] = self.dechunk(upstream, initial)
        else:
            chunks = self._chain([initial] if initial else [], upstream)
        for chunk in chunks:
            pending.extend(chunk)
            while b"\n" in pending:
                idx = pending.find(b"\n")
                raw = bytes(pending[:idx])
                del pending[: idx + 1]
                line = raw.rstrip(b"\r")
                line_no += 1
                if line == b"":
                    event_no += 1
                    # Merge every second event by dropping its separator.
                    if event_no % 2 == 0:
                        continue
                    self.send_all(b"\n\n")
                    continue
                if line.startswith(b"event: done"):
                    log(opts.verbose, "malformed-sse: rewriting event: done")
                    self.send_all(b'event: garbage\ndata: {"reason":"\n\n')
                    continue
                if line.startswith(b"data:") and line_no % 3 == 0:
                    self.send_all(line[: max(6, len(line) // 2)] + b"\n")
                    continue
                if line.startswith(b"data:") and line_no % 5 == 0:
                    self.send_all(b'data: {"weird": "\xff"\n')
                    continue
                self.send_all(line + b"\n")
        if pending:
            self.send_all(bytes(pending))

    @staticmethod
    def _chain(first: Iterable[bytes], upstream: socket.socket) -> Iterable[bytes]:
        yield from first
        while True:
            data = upstream.recv(CHUNK)
            if not data:
                return
            yield data

    # -- request dispatch ------------------------------------------------
    def handle(self) -> None:
        opts = self.server.args
        self.sent_body = 0
        try:
            head = self.recv_head(self.request)
            if not head:
                return
            first_line, _, rest = head.partition(b"\r\n")
            parts = first_line.split()
            method = parts[0].decode("latin-1") if parts else ""
            path = parts[1].decode("latin-1") if len(parts) > 1 else "/"
            request_parts = rest.split(b"\r\n\r\n", 1)
            body = request_parts[1] if len(request_parts) > 1 else b""
            log(opts.verbose, f"{method} {path} ({len(body)} body bytes)")
            if self.inject_status(path):
                return

            with socket.create_connection(opts.target, timeout=5) as upstream:
                upstream.settimeout(30)
                upstream.sendall(head)
                if body:
                    upstream.sendall(body)

                resp_head = self.recv_head(upstream)
                if not resp_head:
                    return
                status_line, _, resp_rest = resp_head.partition(b"\r\n")
                resp_headers, _, resp_body = resp_rest.partition(b"\r\n\r\n")
                lower = resp_headers.lower()
                is_sse = b"text/event-stream" in lower
                chunked = b"transfer-encoding:" in lower and b"chunked" in lower

                mutate = is_sse and opts.malformed_sse
                if mutate or opts.delay_ms > 0 or opts.drop_after > 0 or opts.drop_prob > 0:
                    # Rewrite the head so the body can be close-delimited after
                    # dechunking/mutation. resp_body is the start of the body.
                    cleaned = [
                        h
                        for h in resp_headers.split(b"\r\n")
                        if not h.lower().startswith(b"transfer-encoding:")
                        and not h.lower().startswith(b"content-length:")
                    ]
                    if mutate:
                        cleaned.append(b"Connection: close")
                    self.send_head(status_line + b"\r\n" + b"\r\n".join(cleaned) + b"\r\n\r\n")
                    if mutate:
                        self.stream_mutated_sse(upstream, resp_body, chunked)
                    elif chunked:
                        for piece in self.dechunk(upstream, resp_body):
                            self.send_all(piece)
                    else:
                        self.stream_raw(upstream, resp_body)
                    return

                # Plain pass-through: headers and body exactly as received.
                # resp_head already contains the first bytes of the body.
                self.send_head(resp_head)
                self.stream_raw(upstream)
        except ConnectionReset:
            log(opts.verbose, "connection reset by injection")
        except (BrokenPipeError, ConnectionResetError, TimeoutError, socket.timeout) as exc:
            log(opts.verbose, f"client/upstream closed: {exc}")
        except Exception as exc:  # noqa: BLE001 - proxy must never crash the server
            log(opts.verbose, f"error: {exc}")


class ThreadingProxy(socketserver.ThreadingTCPServer):
    allow_reuse_address = True
    daemon_threads = True


def parse_args(argv: list[str]) -> argparse.Namespace:
    parser = argparse.ArgumentParser(
        description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter
    )
    parser.add_argument("--listen", default="127.0.0.1:19180", help="listen address host:port")
    parser.add_argument("--target", required=True, help="upstream gateway host:port")
    parser.add_argument("--delay-ms", type=int, default=0, help="delay each response chunk")
    parser.add_argument("--status", type=int, default=0, help="inject this status code")
    parser.add_argument(
        "--fail-path",
        action="append",
        default=None,
        help="path substring for --status (repeatable, default: /exec)",
    )
    parser.add_argument("--drop-after", type=int, default=0, help="RST after N body bytes")
    parser.add_argument("--drop-prob", type=float, default=0.0, help="per-chunk RST probability")
    parser.add_argument("--malformed-sse", action="store_true", help="corrupt SSE frames")
    parser.add_argument("--verbose", action="store_true")
    args = parser.parse_args(argv)
    if args.fail_path is None:
        args.fail_path = ["/exec"]
    for path in args.fail_path:
        if not path.startswith("/"):
            parser.error(f"--fail-path must start with '/': {path}")
    if not 0.0 <= args.drop_prob <= 1.0:
        parser.error("--drop-prob must be within [0, 1]")
    if args.delay_ms < 0 or args.drop_after < 0:
        parser.error("--delay-ms/--drop-after must be >= 0")
    return args


def split_hostport(value: str) -> tuple[str, int]:
    host, sep, port = value.rpartition(":")
    if not sep or not host or not port.isdigit():
        raise SystemExit(f"invalid host:port {value!r}")
    return host, int(port)


def main(argv: list[str]) -> int:
    args = parse_args(argv)
    listen = split_hostport(args.listen)
    args.target = split_hostport(args.target)
    ThreadingProxy.request_queue_size = 32
    with ThreadingProxy(listen, ProxyHandler) as server:
        server.args = args
        print(
            f"faultproxy listening on {listen[0]}:{listen[1]} -> "
            f"{args.target[0]}:{args.target[1]} "
            f"(status={args.status or '-'} delay={args.delay_ms}ms "
            f"drop_after={args.drop_after} drop_prob={args.drop_prob} "
            f"malformed_sse={args.malformed_sse})",
            file=sys.stderr,
            flush=True,
        )
        try:
            server.serve_forever()
        except KeyboardInterrupt:
            pass
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
