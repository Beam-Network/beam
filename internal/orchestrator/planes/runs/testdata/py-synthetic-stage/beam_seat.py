"""seat-socket/v1 client for session programs (beam-sandbox/v1), Python 3.12 standard library only.

Protocol: beam-core docs/distributed-run-contracts.md § 4.6 and packages/run-control/src/seat-socket.ts.
Copied into the packages that use it by scripts/py-synthetic-sync.py.

The seat socket is the data plane of a session seat whose role has stream lanes, next to the
member-run/v3 pipe on stdin and stdout: the host lists `seat-socket` in `init.features` and names
the socket in `init.seat_socket` (`.beam/seat.sock`, relative to the jail, the program's working
directory). The program has no network; the host carries every frame to the peer seat.

Each record is `u32 header_len | header | u32 payload_len | payload`, lengths big-endian. The header
is one UTF-8 JSON object (2..65,536 bytes) whose `type` names the message, written compact with sorted
keys; the payload carries a lane frame's bytes on `send` and `frame` (at most 16 MiB) and is empty on
every other record. `connected` and `accepted` carry one socket descriptor (SCM_RIGHTS) with their
first byte. The host answers `send`, `route` and `connect` in order; collective answers name their
call; events (frames, credits back, losses, membership, requests) interleave with answers.

    seat = SeatSocket.from_init(init)              # after member-run/v3 init lists seat-socket
    seat.read(8)                                   # read credits
    sent = seat.send("fwd", payload, key=7)        # waits for credit when blocked
    message = seat.next_frame()                    # Message: type "frame", header, payload
    seat.collective("cohort-avg", "r1", "delta.bin")  # with seat.on_combine(...) doing the arithmetic

A record the client refuses raises SeatSocketError: the program ends `program_protocol_error`.
"""

from __future__ import annotations

import base64
import collections
import errno
import json
import os
import socket
import struct
import time

PROTOCOL = "seat-socket/v1"
FEATURE = "seat-socket"
SOCKET_PATH = ".beam/seat.sock"
MAX_HEADER_BYTES = 65_536
MAX_PAYLOAD_BYTES = 16_777_216
MAX_KEY = 2**64 - 1
MAX_UNITS = 2**32 - 1
MAX_COMMIT_BYTES = 255
MAX_CAUSES = 255
MAX_READ_FRAMES = 65_536
RECV_BYTES = 1_048_576
MAX_DESCRIPTORS = 8

PROGRAM_TYPES = frozenset({"send", "read", "route", "bind", "replay", "release", "collective", "connect",
                           "combine.done", "export.done", "import.done"})
HOST_TYPES = frozenset({"directory", "frame", "sent", "blocked", "ready", "lost", "routed", "connected", "accepted",
                        "collective.done", "collective.failed", "seat.joined", "seat.lost", "route.moved",
                        "combine.request", "export.request", "import.request"})
PAYLOAD_TYPES = frozenset({"send", "frame"})
DESCRIPTOR_TYPES = frozenset({"connected", "accepted"})
# Answers to a program request; every other host message is an event.
ANSWER_TYPES = frozenset({"sent", "blocked", "routed", "connected", "collective.done", "collective.failed"})


class SeatSocketError(Exception):
    """A breach of seat-socket/v1 by either side: the program ends `program_protocol_error`."""


class SeatSocketClosed(SeatSocketError):
    """The host closed the socket."""


class SeatSocketTimeout(Exception):
    """Nothing the program waits for arrived in time."""


class CollectiveFailed(Exception):
    """A lane collective call did not complete (`collective.failed`): call it again once membership settles."""

    def __init__(self, name: str, tag: str, reason: str):
        super().__init__(f"collective {name} ({tag}) failed: {reason}")
        self.name, self.tag, self.reason = name, tag, reason


Sent = collections.namedtuple("Sent", "lane seq to")
Blocked = collections.namedtuple("Blocked", "lane to")


class Message:
    """One host record: its `type`, its header (a dict), its payload and, for `connected` and
    `accepted`, its socket descriptor."""

    __slots__ = ("type", "header", "payload", "fd")

    def __init__(self, header: dict, payload: bytes = b"", fd: int | None = None):
        self.type = header["type"]
        self.header = header
        self.payload = payload
        self.fd = fd

    def __getitem__(self, name: str):
        return self.header[name]

    def get(self, name: str, default=None):
        return self.header.get(name, default)

    @property
    def key(self) -> int | None:
        """The routing key as an integer (frames, routes, connections)."""
        return int(self.header["key"]) if "key" in self.header else None

    @property
    def commit(self) -> bytes | None:
        """A frame's commit bytes, decoded; None when the sender gave none."""
        value = self.header.get("commit")
        return base64.b64decode(value) if value else None

    def __repr__(self) -> str:
        return f"Message({self.header!r}, {len(self.payload)} bytes)"


# --- records ----------------------------------------------------------------------------------

def encode_header(header: dict) -> bytes:
    return json.dumps(header, sort_keys=True, separators=(",", ":"), ensure_ascii=False, allow_nan=False).encode("utf-8")


def encode_record(header: dict, payload: bytes = b"") -> bytes:
    """One record: the header as compact JSON with sorted keys, then the payload."""
    head = encode_header(header)
    if len(head) > MAX_HEADER_BYTES:
        raise ValueError(f"a {header.get('type')} header of {len(head)} bytes exceeds {MAX_HEADER_BYTES}")
    if len(payload) > MAX_PAYLOAD_BYTES:
        raise ValueError(f"a payload of {len(payload)} bytes exceeds {MAX_PAYLOAD_BYTES}")
    if payload and header.get("type") not in PAYLOAD_TYPES:
        raise ValueError(f"a {header.get('type')} record carries no payload")
    return struct.pack(">I", len(head)) + head + struct.pack(">I", len(payload)) + bytes(payload)


def parse_header(data: bytes, types: frozenset) -> dict:
    try:
        header = json.loads(data.decode("utf-8"))
    except (UnicodeDecodeError, json.JSONDecodeError) as error:
        raise SeatSocketError(f"a record header is not UTF-8 JSON: {error}") from error
    if not isinstance(header, dict) or not isinstance(header.get("type"), str):
        raise SeatSocketError("a record header is a JSON object with a type")
    if header["type"] not in types:
        raise SeatSocketError(f"{header['type']} is not a {'host' if types is HOST_TYPES else 'program'} message")
    return header


def decode_record(data: bytes, types: frozenset = HOST_TYPES) -> tuple[dict, bytes]:
    """One whole record (exactly its bytes) as its header and payload."""
    if len(data) < 4:
        raise SeatSocketError("a record starts with a u32 header length")
    (head_len,) = struct.unpack_from(">I", data, 0)
    if not 2 <= head_len <= MAX_HEADER_BYTES:
        raise SeatSocketError(f"a header is 2..{MAX_HEADER_BYTES} bytes, not {head_len}")
    if len(data) < 8 + head_len:
        raise SeatSocketError("the record is cut")
    (payload_len,) = struct.unpack_from(">I", data, 4 + head_len)
    if payload_len > MAX_PAYLOAD_BYTES:
        raise SeatSocketError(f"a payload is at most {MAX_PAYLOAD_BYTES} bytes, not {payload_len}")
    if len(data) != 8 + head_len + payload_len:
        raise SeatSocketError("the record is cut or followed by other bytes")
    header = parse_header(data[4:4 + head_len], types)
    payload = data[8 + head_len:]
    if payload and header["type"] not in PAYLOAD_TYPES:
        raise SeatSocketError(f"a {header['type']} record carries no payload")
    return header, payload


def key_text(key) -> str:
    """A routing key (an opaque u64) as its decimal string."""
    value = int(key)
    if not 0 <= value <= MAX_KEY:
        raise ValueError(f"a routing key is 0..2^64 - 1, not {key!r}")
    return str(value)


# --- the client -------------------------------------------------------------------------------

class SeatSocket:
    """The program side of one seat socket. Not thread-safe: one program thread uses it."""

    def __init__(self, sock: socket.socket, workspace: str | None = None):
        self.sock = sock
        self.workspace = workspace or os.getcwd()
        self.buffer = bytearray()
        self.descriptors: collections.deque = collections.deque()
        self.events: collections.deque = collections.deque()
        self.answers: collections.deque = collections.deque()
        self.directory: dict | None = None  # {epoch, path, document} of the latest directory
        self.handlers: dict = {}
        self.closed = False

    @classmethod
    def connect(cls, path: str = SOCKET_PATH, workspace: str | None = None, timeout: float = 30.0) -> "SeatSocket":
        """Connects to the socket at `path` (relative to `workspace`, by default the working
        directory, the jail), waiting up to `timeout` seconds for the host to listen."""
        workspace = workspace or os.getcwd()
        target = path if os.path.isabs(path) else os.path.join(workspace, path)
        if len(os.fsencode(target)) > 100:
            # sun_path holds about 104 bytes: connect relative to the working directory when shorter.
            relative = os.path.relpath(target)
            target = relative if len(os.fsencode(relative)) < len(os.fsencode(target)) else target
        deadline = time.monotonic() + timeout
        while True:
            sock = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
            try:
                sock.connect(target)
                return cls(sock, workspace)
            except OSError as error:
                sock.close()
                if error.errno not in (errno.ENOENT, errno.ECONNREFUSED) or time.monotonic() >= deadline:
                    raise SeatSocketError(f"cannot connect to the seat socket {path}: {error}") from error
                time.sleep(0.05)

    @classmethod
    def from_init(cls, init: dict, workspace: str | None = None, timeout: float = 30.0) -> "SeatSocket":
        """Connects to the socket a member-run/v3 `init` frame announces."""
        if FEATURE not in (init.get("features") or []) or not init.get("seat_socket"):
            raise SeatSocketError("init lists no seat-socket feature: the seat has no lanes")
        return cls.connect(init["seat_socket"], workspace, timeout)

    def close(self) -> None:
        if not self.closed:
            self.closed = True
            self.sock.close()
            while self.descriptors:
                os.close(self.descriptors.popleft())

    def __enter__(self) -> "SeatSocket":
        return self

    def __exit__(self, *_exc) -> None:
        self.close()

    def resolve(self, path: str) -> str:
        """A path a host message names (relative to the jail) as a path of this program."""
        if not isinstance(path, str) or not path or path.startswith("/") or ".." in path.split("/"):
            raise SeatSocketError(f"{path!r} is not a jail path")
        return os.path.join(self.workspace, path)

    # --- writing ------------------------------------------------------------------------------

    def write(self, header: dict, payload: bytes = b"") -> None:
        if header.get("type") not in PROGRAM_TYPES:
            raise ValueError(f"{header.get('type')} is not a program message")
        self.sock.sendall(encode_record(header, payload))

    # --- reading ------------------------------------------------------------------------------

    def _fill(self, deadline: float | None) -> None:
        if deadline is None:
            self.sock.settimeout(None)
        else:
            remaining = deadline - time.monotonic()
            if remaining <= 0:
                raise SeatSocketTimeout("timed out waiting for the host")
            self.sock.settimeout(remaining)
        try:
            data, fds, _flags, _address = socket.recv_fds(self.sock, RECV_BYTES, MAX_DESCRIPTORS)
        except TimeoutError as error:
            raise SeatSocketTimeout("timed out waiting for the host") from error
        self.descriptors.extend(fds)
        if not data:
            raise SeatSocketClosed("the host closed the seat socket")
        self.buffer += data

    def _need(self, size: int, deadline: float | None) -> None:
        while len(self.buffer) < size:
            self._fill(deadline)

    def _record(self, deadline: float | None) -> Message:
        """The next host record, in full."""
        self._need(4, deadline)
        (head_len,) = struct.unpack_from(">I", self.buffer, 0)
        if not 2 <= head_len <= MAX_HEADER_BYTES:
            raise SeatSocketError(f"a header is 2..{MAX_HEADER_BYTES} bytes, not {head_len}")
        self._need(8 + head_len, deadline)
        (payload_len,) = struct.unpack_from(">I", self.buffer, 4 + head_len)
        if payload_len > MAX_PAYLOAD_BYTES:
            raise SeatSocketError(f"a payload is at most {MAX_PAYLOAD_BYTES} bytes, not {payload_len}")
        end = 8 + head_len + payload_len
        self._need(end, deadline)
        header = parse_header(bytes(self.buffer[4:4 + head_len]), HOST_TYPES)
        payload = bytes(self.buffer[8 + head_len:end])
        del self.buffer[:end]
        if payload and header["type"] not in PAYLOAD_TYPES:
            raise SeatSocketError(f"a {header['type']} record carries no payload")
        fd = None
        if header["type"] in DESCRIPTOR_TYPES:
            if not self.descriptors:
                raise SeatSocketError(f"a {header['type']} record came without its descriptor")
            fd = self.descriptors.popleft()
        return Message(header, payload, fd)

    def _dispatch(self, message: Message) -> None:
        if message.type == "directory":
            with open(self.resolve(message["path"]), encoding="utf-8") as handle:
                document = json.load(handle)
            self.directory = {"epoch": message["epoch"], "path": message["path"], "document": document}
        handler = self.handlers.get(message.type)
        if handler is not None:
            handler(message)
        elif message.type in ANSWER_TYPES:
            self.answers.append(message)
        else:
            self.events.append(message)

    def _deadline(self, timeout: float | None) -> float | None:
        return None if timeout is None else time.monotonic() + timeout

    def _await(self, match, timeout: float | None, queue: str = "answers") -> Message:
        """The first message of `queue` (answers or events) that `match` accepts, reading as needed."""
        deadline = self._deadline(timeout)
        pending = self.answers if queue == "answers" else self.events
        while True:
            for index, message in enumerate(pending):
                if match(message):
                    del pending[index]
                    return message
            self._dispatch(self._record(deadline))

    def poll(self) -> None:
        """Reads every record already received, without waiting."""
        while True:
            self.sock.setblocking(False)
            try:
                data, fds, _flags, _address = socket.recv_fds(self.sock, RECV_BYTES, MAX_DESCRIPTORS)
            except BlockingIOError:
                break
            finally:
                self.sock.setblocking(True)
            self.descriptors.extend(fds)
            if not data:
                raise SeatSocketClosed("the host closed the seat socket")
            self.buffer += data
        while self._complete():
            self._dispatch(self._record(None))

    def _complete(self) -> bool:
        if len(self.buffer) < 4:
            return False
        (head_len,) = struct.unpack_from(">I", self.buffer, 0)
        if len(self.buffer) < 8 + head_len:
            return head_len > MAX_HEADER_BYTES  # let _record refuse it
        (payload_len,) = struct.unpack_from(">I", self.buffer, 4 + head_len)
        return len(self.buffer) >= 8 + head_len + payload_len or payload_len > MAX_PAYLOAD_BYTES

    # --- events -------------------------------------------------------------------------------

    def next_event(self, timeout: float | None = None) -> Message:
        """The next event in order: frame, ready, lost, directory, seat.joined, seat.lost,
        route.moved, accepted, and the requests no handler takes."""
        return self._await(lambda _message: True, timeout, "events")

    def next_frame(self, lane: str | None = None, timeout: float | None = None) -> Message:
        """The next frame (of `lane`), other events staying queued in order."""
        return self._await(lambda message: message.type == "frame" and (lane is None or message["lane"] == lane), timeout, "events")

    def take(self, kind: str) -> list:
        """Removes and returns the queued events of one type."""
        taken = [message for message in self.events if message.type == kind]
        for message in taken:
            self.events.remove(message)
        return taken

    def wait_directory(self, timeout: float | None = 30.0) -> dict:
        """The latest directory, waiting for the first one."""
        deadline = self._deadline(timeout)
        while self.directory is None:
            self._dispatch(self._record(deadline))
        return self.directory

    # --- lanes --------------------------------------------------------------------------------

    def read(self, frames: int) -> None:
        """Grants read credits: the host pushes at most `frames` more frames, all lanes together."""
        frames = int(frames)
        while frames > 0:
            count = min(frames, MAX_READ_FRAMES)
            self.write({"type": "read", "frames": count})
            frames -= count

    def send(self, lane: str, payload: bytes, key, *, to: str | None = None, cause: list | None = None,
             commit: bytes | None = None, units: int | None = None, wait: bool = True, timeout: float | None = None):
        """Sends one frame on `lane`. Returns Sent (its sequence number and peer). When the pair has
        no credit the host answers `blocked`: with `wait`, the frame is sent again once `ready`
        arrives (until `timeout`); without, Blocked is returned and the frame is not taken."""
        header = {"type": "send", "lane": lane, "key": key_text(key)}
        if to is not None:
            header["to"] = to
        if cause:
            if len(cause) > MAX_CAUSES:
                raise ValueError(f"at most {MAX_CAUSES} causes")
            header["cause"] = [{"lane": entry["lane"], "seq": int(entry["seq"])} for entry in cause]
        if commit:
            if len(commit) > MAX_COMMIT_BYTES:
                raise ValueError(f"commit bytes are at most {MAX_COMMIT_BYTES}")
            header["commit"] = base64.b64encode(bytes(commit)).decode("ascii")
        if units is not None:
            if not 0 <= int(units) <= MAX_UNITS:
                raise ValueError("units are a u32")
            header["units"] = int(units)
        deadline = self._deadline(timeout)
        while True:
            self.write(header, payload)
            answer = self._await(lambda message: message.type in ("sent", "blocked"), self._left(deadline))
            if answer.type == "sent":
                return Sent(answer["lane"], answer["seq"], answer["to"])
            blocked = Blocked(answer["lane"], answer["to"])
            if not wait:
                return blocked
            self.wait_ready(blocked, self._left(deadline))

    def wait_ready(self, blocked: Blocked, timeout: float | None = None) -> None:
        """Waits for the `ready` that follows a `blocked` of the same lane and peer."""
        self._await(lambda message: message.type == "ready" and message["lane"] == blocked.lane and message["to"] == blocked.to,
                    timeout, "events")

    @staticmethod
    def _left(deadline: float | None) -> float | None:
        return None if deadline is None else max(0.0, deadline - time.monotonic())

    def route(self, lane: str, key, timeout: float | None = None) -> str | None:
        """The peer the lane's chooser picks for `key` now; None when the lane has no live peer."""
        key = key_text(key)
        self.write({"type": "route", "lane": lane, "key": key})
        return self._await(lambda message: message.type == "routed" and message["lane"] == lane and message["key"] == key, timeout)["to"]

    def bind(self, lane: str, key, to: str) -> None:
        """Binds `key` to `to`, on a lane whose chooser is `program`."""
        self.write({"type": "bind", "lane": lane, "key": key_text(key), "to": to})

    def replay(self, lane: str, key, to: str) -> None:
        """Resends the frames retained for `key` to `to`, its new binding."""
        self.write({"type": "replay", "lane": lane, "key": key_text(key), "to": to})

    def release(self, lane: str, key) -> None:
        """Forgets the frames retained for `key`."""
        self.write({"type": "release", "lane": lane, "key": key_text(key)})

    def connect_bytes(self, lane: str, to: str, timeout: float | None = None):
        """Opens a bytes-mode connection to `to`: (socket, key), or Blocked when it cannot open now."""
        self.write({"type": "connect", "lane": lane, "to": to})
        answer = self._await(lambda message: message.type in ("connected", "blocked") and message["lane"] == lane and message["to"] == to, timeout)
        if answer.type == "blocked":
            return Blocked(answer["lane"], answer["to"])
        return socket.socket(fileno=answer.fd), answer.key

    # --- collectives and state handoff --------------------------------------------------------

    def on_combine(self, combine) -> None:
        """`combine(name, tag, chunks)` (chunk paths of this program) returns the jail path of the
        combined result; the client answers `combine.done`."""
        def handle(message: Message) -> None:
            path = combine(message["name"], message["tag"], [self.resolve(chunk) for chunk in message["chunks"]])
            self.write({"type": "combine.done", "name": message["name"], "tag": message["tag"], "path": path})
        self.handlers["combine.request"] = handle

    def on_export(self, export) -> None:
        """`export(request_id, for_seat)` returns the jail path of the exported state; the client
        answers `export.done`."""
        def handle(message: Message) -> None:
            path = export(message["request_id"], message["for_seat"])
            self.write({"type": "export.done", "request_id": message["request_id"], "path": path})
        self.handlers["export.request"] = handle

    def on_import(self, install) -> None:
        """`install(request_id, path)` installs a live peer's state (a path of this program); the
        client answers `import.done`."""
        def handle(message: Message) -> None:
            install(message["request_id"], self.resolve(message["path"]))
            self.write({"type": "import.done", "request_id": message["request_id"]})
        self.handlers["import.request"] = handle

    def collective(self, name: str, tag: str, path: str, timeout: float | None = None) -> str:
        """Runs one call of a lane collective on the file at `path` (a jail path) and returns the
        jail path of its result. Register `on_combine` first when the collective combines with
        the program's arithmetic. Raises CollectiveFailed."""
        self.write({"type": "collective", "name": name, "tag": tag, "path": path})
        answer = self._await(lambda message: message.type in ("collective.done", "collective.failed")
                             and message["name"] == name and message["tag"] == tag, timeout)
        if answer.type == "collective.failed":
            raise CollectiveFailed(name, tag, answer["reason"])
        return answer["path"]

    def combine_done(self, name: str, tag: str, path: str) -> None:
        self.write({"type": "combine.done", "name": name, "tag": tag, "path": path})

    def export_done(self, request_id: str, path: str) -> None:
        self.write({"type": "export.done", "request_id": request_id, "path": path})

    def import_done(self, request_id: str) -> None:
        self.write({"type": "import.done", "request_id": request_id})
