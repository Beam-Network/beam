"""The synthetic stage and auditor programs of @beam/py-synthetic-stage and -audit (beam-sandbox/v1).

Python 3.12 standard library only; copied with beam_seat.py into both packages by
scripts/py-synthetic-sync.py. No model and no network: the stage program moves pseudo-random bytes
along the shards of a pipeline over a stream lane, through the seat socket, and the auditor recomputes the transform for sampled frames.

Stage (a session program, member-run/v3, § 4.4). `init` must list the `seat-socket` feature; the
program connects to the socket and reads its shard from the directory, as the pair function reads
it (§ 2.13.2): the entry of `seats` (`{seat_id, role, shard, groups}`) whose `seat_id` is
`init.seat_id`, and its role's shard count in `shards`. On each `step.open`
`compute` of round `r`, with `frames` and `frameBytes` from its slot config:

- shard 0 generates frame `i` (0 <= i < frames) as `source(seed, r, i, frameBytes)`; every other shard
  reads `frames` frames of its lane from the previous shard, granting read credits `window` at a time;
- each shard sends `transform(shard, payload)` on its lane to the next shard (the lane's pair rule,
  `shard: next`, and its chooser pick the peer), with routing key `i`, cause the frame it read,
  commit bytes `commitment(payload)` and one unit;
- the last shard sends nothing.

Every shard answers `step.result` with a JSON `report` (shard, shards, round, lane, frames, bytes and
`digest`, the SHA-256 of `u64 i || SHA-256(output_i)` over its outputs in key order) and the metrics
`frames`, `bytes`, `shard` and `seconds`; units = frames. The last shard's digest is the pipeline's
`checksum`, also reported as the metric `checksum48` (its first 6 bytes as an integer), so a pipeline
is checkable end to end (`pipeline_checksum`).

Both programs run in the jail, their working directory (`/workspace` in an OCI sandbox); frame and
socket paths are relative to it.

Auditor (task or session lifetime). Its `samples` input is a JSON document `{format:
"beam-synthetic-stage-samples/v1", lane, frames: [{from, to, seq, shard, input_sha256,
output_sha256, commit?}]}`: frames a shard sent (`output`) and the frame it computed them from
(`input`), staged in its `frames` input as files named by their sha256. It recomputes every sample:
the digests, `transform(shard, input) == output` and `commit == commitment(input)`. Its report gives
the verdict a host appends as `stream.audit`: `pass`, `fail` (a mismatch) or `unavailable` (a frame
not staged); metrics `audit.checked`, `audit.failed`, `audit.unavailable`, `audit.pass`.
"""

from __future__ import annotations

import base64
import hashlib
import json
import os
import re
import signal
import struct
import sys
import time

import beam_seat

sys.dont_write_bytecode = True

PROTOCOL = "member-run/v3"
MAX_FRAME_BYTES = 64 * 1024
MAX_TEXT = 2048
EXIT_RETRYABLE = 75
REPORT_FORMAT = "beam-synthetic-stage/v1"
SAMPLES_FORMAT = "beam-synthetic-stage-samples/v1"
AUDIT_FORMAT = "beam-synthetic-stage-audit/v1"
SOURCE_DOMAIN = b"beam-synthetic-stage/v1 source\n"
TRANSFORM_DOMAIN = b"beam-synthetic-stage/v1 transform\n"
COMMIT_BYTES = 16
MAX_FRAMES = 1_000_000
MAX_SAMPLES = 4096
SHA256 = re.compile(r"^[0-9a-f]{64}$")
LANE = re.compile(r"^[a-z][a-z0-9-]{0,31}$")
DEFAULTS = {"seed": "stage", "frames": 16, "frameBytes": 65536, "lane": "fwd", "window": 8, "timeoutSeconds": 600}


# --- the transform ----------------------------------------------------------------------------

def source(seed: str, round_: int, index: int, size: int) -> bytes:
    """Frame `index` of round `round_` on shard 0: `size` pseudo-random bytes of the seed."""
    return hashlib.shake_256(SOURCE_DOMAIN + seed.encode("utf-8") + struct.pack(">QQ", round_, index)).digest(size)


def transform(shard: int, payload: bytes) -> bytes:
    """What shard `shard` sends for `payload`: SHAKE-256 of the domain, the shard index (u32) and
    SHA-256(payload), as long as the payload."""
    return hashlib.shake_256(TRANSFORM_DOMAIN + struct.pack(">I", shard) + hashlib.sha256(payload).digest()).digest(len(payload))


def commitment(payload: bytes) -> bytes:
    """The commit bytes of a frame: the first 16 bytes of the SHA-256 of the payload it was computed from."""
    return hashlib.sha256(payload).digest()[:COMMIT_BYTES]


def checksum(digests: dict) -> str:
    """SHA-256 of `u64 key || digest` over {key: SHA-256 of an output} in key order."""
    total = hashlib.sha256()
    for key in sorted(digests):
        total.update(struct.pack(">Q", key) + digests[key])
    return total.hexdigest()


def checksum48(hex_digest: str) -> int:
    """The first 6 bytes of a checksum as an integer: exact as a float metric."""
    return int(hex_digest[:12], 16)


def pipeline_checksum(seed: str, round_: int, frames: int, size: int, shards: int) -> str:
    """The digest shard `shards - 1` reports for one round: the checksum of a pipeline of `shards` shards."""
    digests = {}
    for index in range(frames):
        payload = source(seed, round_, index, size)
        for shard in range(shards):
            payload = transform(shard, payload)
        digests[index] = hashlib.sha256(payload).digest()
    return checksum(digests)


# --- the session loop ---------------------------------------------------------------------------

class SessionFailure(Exception):
    """Ends the seat: a `failed` frame with `cause` (a run failure cause), then exit."""

    def __init__(self, cause: str, message: str, retryable: bool = False):
        super().__init__(message)
        self.cause = cause
        self.retryable = retryable


def ascii_text(text: str, limit: int = MAX_TEXT) -> str:
    text = text.encode("ascii", "replace").decode("ascii")
    return "".join(character if character.isprintable() else " " for character in text)[:limit]


def int_config(config: dict, name: str, low: int, high: int) -> int:
    value = config.get(name, DEFAULTS[name])
    if not isinstance(value, int) or isinstance(value, bool) or not low <= value <= high:
        raise SessionFailure("action_exit_nonzero", f"config_invalid: {name} must be an integer in [{low}, {high}]")
    return value


def write_file(path: str, data: bytes) -> None:
    os.makedirs(os.path.dirname(path) or ".", exist_ok=True)
    with open(path, "wb") as handle:
        handle.write(data)


def report_bytes(report: dict) -> bytes:
    return (json.dumps(report, sort_keys=True, separators=(",", ":")) + "\n").encode("utf-8")


class Session:
    """A member-run/v3 session program: `init` → `ready`, `step.open` `compute` → `step.result`,
    `version.available` → `version.installed`, `shutdown` → exit; other frames need no answer."""

    def __init__(self, role: str, stdin, stdout, workspace: str | None = None):
        self.role = role
        self.stdin = stdin
        self.stdout = stdout
        self.workspace = workspace or os.getcwd()
        self.started = False
        self.init: dict = {}
        self.configs: dict = {}
        self.overlay: dict = {}
        self.output_directory = "outputs"
        self.seat: beam_seat.SeatSocket | None = None

    def jail(self, path: str) -> str:
        if not isinstance(path, str) or not path or path.startswith("/") or ".." in path.split("/"):
            raise SessionFailure("program_protocol_error", f"frame path {path!r} is not a jail path")
        return os.path.join(self.workspace, path)

    def send(self, frame: dict) -> None:
        line = json.dumps(frame, separators=(",", ":"), ensure_ascii=True, allow_nan=False).encode("ascii")
        if len(line) > MAX_FRAME_BYTES:
            raise SessionFailure("internal_error", f"a {frame.get('type')} frame exceeds {MAX_FRAME_BYTES} bytes")
        self.stdout.write(line + b"\n")
        self.stdout.flush()

    def log(self, level: str, message: str) -> None:
        self.send({"type": "log", "level": level, "message": ascii_text(message)})

    def serve(self) -> int:
        while True:
            line = self.stdin.readline(MAX_FRAME_BYTES + 2)
            if not line:
                return 0
            if len(line) > MAX_FRAME_BYTES + 1:
                raise SessionFailure("program_protocol_error", f"a host frame exceeds {MAX_FRAME_BYTES} bytes")
            line = line.strip()
            if not line:
                continue
            try:
                frame = json.loads(line)
            except (UnicodeDecodeError, json.JSONDecodeError) as error:
                raise SessionFailure("program_protocol_error", f"a host frame is not JSON: {error}") from error
            if not isinstance(frame, dict) or not isinstance(frame.get("type"), str):
                raise SessionFailure("program_protocol_error", "a host frame is not an object with a type")
            kind = frame["type"]
            if kind == "shutdown":
                return 0
            if not self.started and kind != "init":
                raise SessionFailure("program_protocol_error", f"a {kind} frame came before init")
            if kind == "init":
                self.on_init(frame)
            elif kind == "step.open" and frame.get("duty") == "compute":
                self.on_compute(frame)
            elif kind == "version.available":
                self.send({"type": "version.installed", "object": frame.get("object"), "version": frame.get("version")})
            elif kind == "control" and frame.get("kind") == "config" and isinstance(frame.get("values"), dict):
                self.overlay.update(frame["values"])

    def on_init(self, frame: dict) -> None:
        if self.started:
            raise SessionFailure("program_protocol_error", "a second init frame")
        if frame.get("protocol") != PROTOCOL:
            raise SessionFailure("program_protocol_error", f"protocol {frame.get('protocol')!r}, this program speaks {PROTOCOL}")
        try:
            with open(self.jail(frame.get("config_path") or "config.json"), "rb") as handle:
                configs = json.load(handle)
        except (OSError, json.JSONDecodeError) as error:
            raise SessionFailure("input_unavailable", f"cannot read the config file: {error}") from error
        if not isinstance(configs, dict) or not all(value is None or isinstance(value, dict) for value in configs.values()):
            raise SessionFailure("action_exit_nonzero", "config_invalid: the config file is not {<slot>: config}")
        self.configs = {slot: value or {} for slot, value in configs.items()}
        self.init = frame
        self.output_directory = frame.get("output_directory") or "outputs"
        os.makedirs(self.jail(self.output_directory), exist_ok=True)
        if self.role == "stage":
            try:
                self.seat = beam_seat.SeatSocket.from_init(frame, self.workspace)
            except beam_seat.SeatSocketError as error:
                raise SessionFailure("program_protocol_error", f"the stage program needs the seat socket: {error}") from error
        self.started = True
        self.send({"type": "ready", "protocol": PROTOCOL})
        self.log("info", f"py-synthetic-{self.role} session: seat {frame.get('seat_id')}, role {frame.get('role')}")

    def config_of(self, slot) -> dict:
        config = dict(DEFAULTS)
        config.update(self.configs.get(slot) or {})
        config.update(self.overlay)
        return config

    def on_compute(self, frame: dict) -> None:
        config = self.config_of(frame.get("slot"))
        directory = f"{self.output_directory}/{frame['step_id']}-{frame['round']}"
        if self.role == "stage":
            report, metrics, units = self.stage(frame, config)
        else:
            report, metrics, units = audit(self.step_inputs(frame), config)
        path = f"{directory}/report"
        write_file(self.jail(path), report_bytes(report))
        result = {"type": "step.result", "phase": frame["phase"], "round": frame["round"], "step_id": frame["step_id"],
                  "outputs": [{"port": "report", "path": path}], "metrics": metrics, "units": units, "base_version": 0}
        if isinstance(frame.get("part"), dict):
            result["part"] = {"index": frame["part"]["index"], "count": frame["part"]["count"]}
        self.send(result)

    def step_inputs(self, frame: dict) -> dict:
        """step.open inputs by port, as paths of this program."""
        inputs: dict = {}
        for entry in frame.get("inputs") or []:
            inputs.setdefault(entry.get("port"), []).extend(self.jail(path) for path in entry.get("paths") or [])
        return inputs

    # --- the stage ----------------------------------------------------------------------------

    def stage(self, frame: dict, config: dict) -> tuple:
        seat = self.seat
        frames = int_config(config, "frames", 1, MAX_FRAMES)
        size = int_config(config, "frameBytes", 0, beam_seat.MAX_PAYLOAD_BYTES)
        window = int_config(config, "window", 1, 64)
        timeout = int_config(config, "timeoutSeconds", 1, 86_400)
        lane, seed = config.get("lane"), config.get("seed")
        if not isinstance(lane, str) or not LANE.match(lane):
            raise SessionFailure("action_exit_nonzero", "config_invalid: lane must be a lane name")
        if not isinstance(seed, str) or len(seed) > 128:
            raise SessionFailure("action_exit_nonzero", "config_invalid: seed must be a string of at most 128 characters")
        try:
            shard, shards = self.shard_of(seat.wait_directory(timeout))
        except beam_seat.SeatSocketTimeout as error:
            raise SessionFailure("deadline_expired", f"no directory on the seat socket within {timeout} s") from error
        round_ = frame["round"]
        started = time.monotonic()
        deadline = started + timeout
        digests: dict = {}
        total = 0
        granted = 0
        if shard > 0:
            granted = min(window, frames)
            seat.read(granted)
        for count in range(frames):
            if shard == 0:
                index, payload, cause = count, source(seed, round_, count, size), None
            else:
                message = self.next_input(lane, deadline)
                index, payload, cause = message.key, message.payload, [{"lane": lane, "seq": message["seq"]}]
                if granted < frames:
                    seat.read(1)
                    granted += 1
            output = transform(shard, payload)
            total += len(output)
            if index in digests:
                raise SessionFailure("program_protocol_error", f"frame {index} of round {round_} came twice")
            digests[index] = hashlib.sha256(output).digest()
            if shard < shards - 1:
                try:
                    seat.send(lane, output, index, cause=cause, commit=commitment(payload), units=1,
                              timeout=max(0.0, deadline - time.monotonic()))
                except beam_seat.SeatSocketTimeout as error:
                    raise SessionFailure("deadline_expired", f"no credit to send frame {index} on {lane} within {timeout} s") from error
        seconds = time.monotonic() - started
        report = {"format": REPORT_FORMAT, "shard": shard, "shards": shards, "round": round_, "lane": lane,
                  "frames": frames, "bytes": total, "digest": checksum(digests)}
        metrics = {"frames": float(frames), "bytes": float(total), "shard": float(shard), "seconds": seconds}
        if shard == shards - 1:
            report["checksum"] = report["digest"]
            metrics["checksum48"] = float(checksum48(report["checksum"]))
        return report, metrics, frames

    def next_input(self, lane: str, deadline: float) -> beam_seat.Message:
        """The next frame of `lane`; a loss of incoming frames fails the step."""
        while True:
            try:
                message = self.seat.next_event(max(0.0, deadline - time.monotonic()))
            except beam_seat.SeatSocketTimeout as error:
                raise SessionFailure("deadline_expired", f"no frame on {lane} in time") from error
            if message.type == "frame" and message["lane"] == lane:
                return message
            if message.type == "lost" and message["lane"] == lane and message["dir"] == "in":
                raise SessionFailure("transfer_failed", f"frames {message['seq']} from {message['peer']} were lost ({message['reason']})", True)

    def shard_of(self, directory: dict) -> tuple:
        """This seat's shard and its role's shard count: the directory's `seats` entry of this seat
        and `shards[role]`."""
        document = directory.get("document")
        seats = document.get("seats") if isinstance(document, dict) else None
        if not isinstance(seats, list) or not isinstance(document.get("shards"), dict):
            raise SessionFailure("program_protocol_error", "the directory lists no seats and shards")
        own = next((entry for entry in seats if isinstance(entry, dict) and entry.get("seat_id") == self.init.get("seat_id")), None)
        if own is None or not isinstance(own.get("shard"), int):
            raise SessionFailure("program_protocol_error", f"the directory names no shard for seat {self.init.get('seat_id')}")
        shards = document["shards"].get(own.get("role"))
        if not isinstance(shards, int) or not 0 <= own["shard"] < shards:
            raise SessionFailure("program_protocol_error", f"the directory gives role {own.get('role')} no shard count above {own['shard']}")
        return own["shard"], shards


# --- the auditor ------------------------------------------------------------------------------

def audit(inputs: dict, _config: dict) -> tuple:
    """Recomputes the sampled frames: the report, its metrics and the units (frames checked)."""
    samples_paths = inputs.get("samples") or []
    if len(samples_paths) != 1:
        raise SessionFailure("input_unavailable", "the auditor reads exactly one samples document")
    try:
        with open(samples_paths[0], encoding="utf-8") as handle:
            samples = json.load(handle)
    except (OSError, json.JSONDecodeError, UnicodeDecodeError) as error:
        raise SessionFailure("input_unavailable", f"cannot read the samples: {error}") from error
    if not isinstance(samples, dict) or samples.get("format") != SAMPLES_FORMAT or not isinstance(samples.get("frames"), list):
        raise SessionFailure("action_exit_nonzero", f"samples_invalid: not a {SAMPLES_FORMAT} document")
    if len(samples["frames"]) > MAX_SAMPLES:
        raise SessionFailure("action_exit_nonzero", f"samples_invalid: at most {MAX_SAMPLES} frames")
    staged = {os.path.basename(path): path for path in inputs.get("frames") or [] if SHA256.match(os.path.basename(path))}
    failed, unavailable = [], []
    for sample in samples["frames"]:
        if not isinstance(sample, dict) or not isinstance(sample.get("shard"), int):
            raise SessionFailure("action_exit_nonzero", "samples_invalid: a sample names its shard")
        name = {key: sample.get(key) for key in ("from", "to", "seq")}
        outcome = check_sample(sample, staged)
        if outcome == "unavailable":
            unavailable.append(name)
        elif outcome != "pass":
            failed.append({**name, "reason": outcome})
    checked = len(samples["frames"]) - len(unavailable)
    verdict = "fail" if failed else "unavailable" if unavailable else "pass"
    report = {"format": AUDIT_FORMAT, "lane": samples.get("lane"), "verdict": verdict, "checked": checked,
              "failed": failed[:64], "unavailable": unavailable[:64]}
    metrics = {"audit.checked": float(checked), "audit.failed": float(len(failed)),
               "audit.unavailable": float(len(unavailable)), "audit.pass": 1.0 if verdict == "pass" else 0.0}
    return report, metrics, checked


def check_sample(sample: dict, staged: dict) -> str:
    """`pass`, `unavailable` (a frame not staged), or why the sample fails: `input_digest`,
    `output_digest`, `transform`, `commit`."""
    payloads = {}
    for side in ("input", "output"):
        sha = sample.get(f"{side}_sha256")
        path = staged.get(sha) if isinstance(sha, str) else None
        if path is None:
            return "unavailable"
        with open(path, "rb") as handle:
            payloads[side] = handle.read()
        if hashlib.sha256(payloads[side]).hexdigest() != sha:
            return f"{side}_digest"
    if transform(sample["shard"], payloads["input"]) != payloads["output"]:
        return "transform"
    if sample.get("commit") is not None and base64.b64decode(sample["commit"]) != commitment(payloads["input"]):
        return "commit"
    return "pass"


# --- entry points -----------------------------------------------------------------------------

def request_path() -> str:
    """request.json of a task, in the jail (the working directory: /workspace in an OCI sandbox)."""
    return os.path.join(os.getcwd(), "request.json")


def write_result(value: dict) -> None:
    path = os.path.join(os.getcwd(), "result.json")
    temporary = path + ".tmp"
    with open(temporary, "w", encoding="utf-8") as handle:
        json.dump(value, handle, sort_keys=True, separators=(",", ":"))
    os.replace(temporary, path)


def run_audit_task() -> None:
    """The auditor's task lifetime: request.json in, outputs/report and result.json out."""
    try:
        with open(request_path(), encoding="utf-8") as handle:
            request = json.load(handle)
        given = request.get("input") or {}
        inputs = {port: value if isinstance(value, list) else [value] for port, value in given.items()
                  if port in ("samples", "frames") and value}
        report, metrics, units = audit(inputs, request.get("config") or {})
        write_file(os.path.join(os.getcwd(), "outputs", "report"), report_bytes(report))
        write_result({"ok": True, "result": {"report": report, "metrics": metrics, "units": units}})
    except SessionFailure as failure:
        sys.stderr.write(f"{failure.cause}: {failure}\n")
        write_result({"ok": False, "error": {"retryable": failure.retryable, "code": failure.cause, "message": ascii_text(str(failure))}})
        sys.exit(EXIT_RETRYABLE if failure.retryable else 1)
    except (OSError, ValueError) as error:
        sys.stderr.write(f"request_invalid: {error}\n")
        write_result({"ok": False, "error": {"retryable": False, "code": "request_invalid", "message": ascii_text(str(error))}})
        sys.exit(1)


def _stopped(signum, _frame):
    os._exit(128 + signum)


def serve(role: str) -> None:
    """Runs the session program of `role` (stage or audit) on stdin and stdout; exits."""
    signal.signal(signal.SIGTERM, _stopped)
    stdout = sys.stdout.buffer
    sys.stdout = sys.stderr  # stdout carries frames only
    session = Session(role, sys.stdin.buffer, stdout)
    try:
        code = session.serve()
    except SessionFailure as failure:
        code = fail(session, failure.cause, str(failure), failure.retryable)
    except beam_seat.SeatSocketError as error:
        code = fail(session, "program_protocol_error", f"seat socket: {error}", False)
    except Exception as error:  # noqa: BLE001 - every failure must reach the host
        code = fail(session, "internal_error", f"internal error: {error!r}", False)
    if session.seat is not None:
        session.seat.close()
    sys.stderr.flush()
    os._exit(code)


def fail(session: Session, cause: str, message: str, retryable: bool) -> int:
    sys.stderr.write(f"{cause}: {message}\n")
    try:
        session.send({"type": "failed", "code": cause, "message": ascii_text(message)})
    except Exception:  # noqa: BLE001 - the host may be gone
        pass
    return EXIT_RETRYABLE if retryable else 1


def main(role: str) -> None:
    """The program of both packages (`python3 /action/main.py`): the auditor's task lifetime when
    the host wrote request.json, else the member-run/v3 session program of `role`."""
    if role == "audit" and os.path.exists(request_path()):
        run_audit_task()
        return
    serve(role)
