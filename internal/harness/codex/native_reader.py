"""Standalone stdlib projection sent as a one-shot command to the sandbox.

Native events define public items. Model-facing results enrich command output
only with an exact ID or explicit process binding; completion events alone can
contain just the last stdout chunk. Keep this script compatible with Python 3.10.
"""

import datetime
import functools
import json
import math
import re
import sys

TOOL_TYPES = {
    "CommandExecution",
    "FileChange",
    "McpToolCall",
    "DynamicToolCall",
    "CollabAgentToolCall",
    "WebSearch",
    "ImageView",
    "ImageGeneration",
}
ITEM_TYPES = TOOL_TYPES | {
    "UserMessage",
    "AgentMessage",
    "Reasoning",
    "Plan",
    "EnteredReviewMode",
    "ExitedReviewMode",
}
VISIBLE_TYPES = TOOL_TYPES | {"UserMessage", "AgentMessage"}


def item_time(record, fallback=None):
    started = record["payload"].get("started_at_ms")
    if started is not None:
        return started
    timestamp = record.get("timestamp")
    if timestamp:
        # Python 3.10 requires an explicit UTC offset instead of Z.
        return round(
            datetime.datetime.fromisoformat(
                timestamp.replace("Z", "+00:00")
            ).timestamp()
            * 1000
        )
    return fallback


def bounded(value, limit):
    raw = (
        value
        if isinstance(value, str)
        else json.dumps(value, ensure_ascii=False, separators=(",", ":"))
    ).encode()
    incomplete = isinstance(value, str) and (
        "tokens truncated" in value or "Warning: truncated output" in value
    )
    size = None if incomplete else len(raw)
    if len(raw) > limit:
        return (
            {
                "type": "truncated_text",
                "head": raw[: limit // 2].decode("utf-8", "ignore"),
                "tail": raw[-(limit - limit // 2) :].decode("utf-8", "ignore"),
                "original_bytes": size,
                "source_type": "text" if isinstance(value, str) else "json",
            },
            "truncated",
            "orpheus_limit",
        )
    result = (
        {"type": "text", "text": value, "original_bytes": size}
        if isinstance(value, str)
        else {"type": "json", "value": value, "original_bytes": size}
    )
    return (
        result,
        "truncated" if incomplete else "complete",
        "harness_limit" if incomplete else None,
    )


def output(item, limit):
    if item["type"] not in TOOL_TYPES:
        return None
    value = item.get("aggregated_output")
    if value is None:
        value = item.get("result")
    if value is None and item["type"] == "FileChange" and "stdout" in item:
        value = {"stdout": item["stdout"], "stderr": item.get("stderr", "")}
    if value is None:
        return None
    result, completeness, reason = bounded(value, limit)
    if item["type"] == "CommandExecution":
        # Native completion records may contain only the final stdout chunk.
        # Only correlated model-facing results prove the complete output.
        if reason != "orpheus_limit":
            completeness, reason = "truncated", "harness_limit"
        if result["type"] != "json":
            result["original_bytes"] = None
    return {
        "type": "output",
        "id": item["id"],
        "result": result,
        "completeness": completeness,
        "reason": reason,
    }


def finite_number(text):
    value = float(text)
    if not math.isfinite(value):
        raise ValueError("non-finite number")
    return value


def load_json(text):
    value = json.loads(text, parse_float=finite_number, parse_constant=finite_number)
    # Strict byte decoding cannot catch unpaired surrogates in JSON escapes.
    if "\\u" in text:
        json.dumps(value, ensure_ascii=False).encode()
    return value


def decode_record(line):
    # Callers keep an unterminated tail for the next poll. A damaged complete
    # line must still consume its bytes in every scan, including index rebuilds.
    try:
        record = load_json(line.decode("utf-8"))
        if valid_record(record):
            return record
    except (ValueError, RecursionError, OverflowError, OSError):
        # JSON limits, encoding errors and timestamps outside the OS range.
        pass
    return {"type": "invalid"}


def valid_record(record):
    if not isinstance(record, dict):
        return False
    kind = record.get("type")
    payload = record.get("payload")
    if not isinstance(kind, str) or not kind or not isinstance(payload, dict):
        return False
    turn = payload.get("turn_id")
    if turn is not None and not isinstance(turn, str):
        return False
    event = payload.get("type")
    if kind == "response_item":
        if event == "function_call":
            return isinstance(payload.get("name", ""), str) and isinstance(
                payload.get("call_id", ""), str
            )
        if event in ("function_call_output", "custom_tool_call_output"):
            return isinstance(payload.get("call_id"), str)
    if kind == "event_msg":
        if not isinstance(event, str) or not event:
            return False
        if event == "task_started":
            return bool(turn)
        if event in ("item_started", "item_completed"):
            return valid_time(record) and valid_item(payload.get("item"), event)
    return kind != "compacted" or valid_time(record)


def valid_item(item, event):
    if not isinstance(item, dict) or not isinstance(item.get("type"), str):
        return False
    kind = item["type"]
    if kind not in ITEM_TYPES:
        return True
    if not isinstance(item.get("id"), str) or not item["id"]:
        return False
    if kind == "CommandExecution" and event == "item_completed":
        command = item.get("command")
        if not isinstance(command, str) and not (
            isinstance(command, list) and all(isinstance(v, str) for v in command)
        ):
            return False
    for field in ("status", "text", "phase", "tool"):
        if item.get(field) is not None and not isinstance(item[field], str):
            return False
    if item.get("exit_code") is not None and not signed_int(item["exit_code"]):
        return False
    if "content" in item:
        content = item["content"]
        if not isinstance(content, list) or not all(
            isinstance(part, dict) and isinstance(part.get("text", ""), str)
            for part in content
        ):
            return False
    if kind == "FileChange":
        changes = item.get("changes", {})
        return isinstance(changes, dict) and all(
            isinstance(change, dict) and isinstance(change.get("type"), str)
            for change in changes.values()
        )
    return True


def signed_int(value):
    return type(value) is int and -(2**63) <= value < 2**63


def valid_time(record):
    if not isinstance(record.get("timestamp") or "", str):
        return False
    started = item_time(record)
    return started is None or signed_int(started)


def records_before(path, stop):
    with open(path, "rb") as stream:
        while stream.tell() < stop:
            line = stream.readline()
            if not line or not line.endswith(b"\n"):
                break
            end = stream.tell()
            if end > stop:
                break
            yield end - len(line), end, decode_record(line)


def command_outputs(path, stop, changed, limit):
    """Recover selected completed commands, including earlier/polled chunks.

    The scan stays inside the sandbox and returns bounded outputs only. No
    assumed equivalence between model call IDs and native execution IDs:
    exact identity or an explicit process/session ID establishes a binding.
    Unrelated control calls are ignored, never cursor barriers.
    """
    commands, processes, polls = set(), {}, {}
    current = None
    for _, _, record in records_before(path, stop):
        p = record.get("payload", {})
        if record.get("type") == "event_msg":
            if p.get("type") == "task_started":
                current = p.get("turn_id")
            item = p.get("item", {})
            if (
                p.get("type") == "item_completed"
                and item.get("type") == "CommandExecution"
            ):
                commands.add(item["id"])
                if item.get("process_id") is not None:
                    processes[
                        (p.get("turn_id") or current, str(item["process_id"]))
                    ] = item["id"]
        elif (
            record.get("type") == "response_item"
            and p.get("type") == "function_call"
            and p.get("name", "").split(".")[-1] == "write_stdin"
        ):
            try:
                args = load_json(p["arguments"])
                polls[p["call_id"]] = (current, str(args["session_id"]))
            except (KeyError, ValueError, TypeError, RecursionError) as _error:
                continue
        elif (
            record.get("type") == "response_item"
            and p.get("type") in ("function_call_output", "custom_tool_call_output")
            and isinstance(p.get("output"), str)
        ):
            header = p["output"].split("\nOutput:\n", 1)[0]
            match = re.search(r"Process running with session ID (\d+)", header)
            if match:
                polls[p["call_id"]] = (current, match.group(1))
    bindings = {ident: ident for ident in commands}
    bindings.update(
        {call: processes[key] for call, key in polls.items() if key in processes}
    )
    targets = {bindings[ident] for ident in changed if ident in bindings}
    if not targets:
        return {}
    buffers = {}
    for _, _, record in records_before(path, stop):
        p = record.get("payload", {})
        if record.get("type") != "response_item" or p.get("type") not in (
            "function_call_output",
            "custom_tool_call_output",
        ):
            continue
        ident = bindings.get(p.get("call_id"))
        if ident not in targets:
            continue
        value = p.get("output")
        if not isinstance(value, str):
            continue
        incomplete = "tokens truncated" in value or "Warning: truncated output" in value
        running = "Process running with session ID" in value.split("\nOutput:\n", 1)[0]
        if "\nOutput:\n" in value:
            value = value.split("\nOutput:\n", 1)[1]
        else:
            try:
                decoded = load_json(value)
                if isinstance(decoded, dict) and isinstance(decoded.get("output"), str):
                    value = decoded["output"]
            except (ValueError, RecursionError):
                pass
        raw = value.encode()
        state = buffers.setdefault(
            ident, {"head": b"", "tail": b"", "size": 0, "incomplete": False}
        )
        state["head"] = (state["head"] + raw)[:limit]
        state["tail"] = (state["tail"] + raw)[-limit:]
        state["size"] += len(raw)
        state["incomplete"] |= incomplete
        state["running"] = running
    results = {}
    for ident, state in buffers.items():
        incomplete = state["incomplete"] or state["running"]
        size = None if incomplete else state["size"]
        if state["size"] > limit:
            result = {
                "type": "truncated_text",
                "head": state["head"][: limit // 2].decode("utf-8", "ignore"),
                "tail": state["tail"][-(limit - limit // 2) :].decode(
                    "utf-8", "ignore"
                ),
                "original_bytes": size,
                "source_type": "text",
            }
            completeness, reason = "truncated", "orpheus_limit"
        else:
            result = {
                "type": "text",
                "text": state["head"].decode(),
                "original_bytes": size,
            }
            completeness, reason = (
                ("truncated", "harness_limit") if incomplete else ("complete", None)
            )
        results[ident] = {
            "type": "output",
            "id": ident,
            "result": result,
            "completeness": completeness,
            "reason": reason,
        }
    return results


def project(item):
    typ = item["type"]
    out = {"id": item["id"], "type": typ[0].lower() + typ[1:]}
    for key, value in item.items():
        if key in (
            "id",
            "type",
            "stdout",
            "stderr",
            "aggregated_output",
            "formatted_output",
            "result",
            "raw_content",
        ):
            continue
        parts = key.split("_")
        out[parts[0] + "".join(p.title() for p in parts[1:])] = value
    if typ == "AgentMessage":
        out["text"] = "".join(x.get("text", "") for x in item.get("content", []))
    elif typ == "FileChange":
        out["changes"] = [
            {
                "path": path,
                "kind": (
                    {"type": "update", "move_path": change.get("move_path")}
                    if change["type"] == "update"
                    else {"type": change["type"]}
                ),
                "diff": change.get("unified_diff", change.get("content", "")),
            }
            for path, change in sorted(item.get("changes", {}).items())
        ]
    return out


@functools.lru_cache(maxsize=1)
def paginated_history(path):
    with open(path, "rb") as f:
        line = f.readline()
    if not line.endswith(b"\n"):
        return False
    record = decode_record(line)
    return (
        record.get("type") == "session_meta"
        and record.get("payload", {}).get("history_mode") == "paginated"
    )


class Compactions:
    def __init__(self, path):
        self.path = path
        self.turn = None
        self.number = 0

    def observe(self, record, offset):
        payload = record.get("payload", {})
        if record["type"] == "event_msg" and payload.get("type") == "task_started":
            self.turn = payload["turn_id"]
            self.number = 0
        if record["type"] != "compacted" or self.turn is None:
            return None
        # Codex preserves committed compactions in order when rewriting a rollout.
        self.number += 1
        return {
            "type": "compaction",
            "turn_id": self.turn,
            "position_unknown": not paginated_history(self.path),
            "offset": offset,
            "id": f"compacted-{self.turn}-{self.number}",
            "started_at_ms": item_time(record),
        }


def lifecycle(record, offset, current, previous):
    kind = record.get("type")
    payload = record.get("payload", {})
    if not isinstance(payload, dict):
        return None
    explicit = payload.get("turn_id")
    owner = explicit or current
    event = payload.get("type") if kind == "event_msg" else None
    status = {
        "task_started": "inProgress",
        "task_complete": "completed",
        "turn_aborted": "interrupted",
        "error": "failed",
    }.get(event)
    if not status:
        # A committed record with an explicit turn ID, including provider
        # usage, is activity even when its live notification is missing.
        if (
            not explicit
            and kind not in ("compacted", "response_item", "turn_context")
            and event not in ("item_started", "item_completed", "token_count")
        ):
            return None
        if previous and (previous["id"] != owner or previous["status"] != "inProgress"):
            return None
        return {"id": owner, "status": "inProgress", "offset": offset}
    turn = {"id": owner, "status": status, "offset": offset}
    if status == "completed" and payload.get("error") is not None:
        turn["status"] = "failed"
        turn["error"] = payload["error"]
    elif status == "failed":
        turn["error"] = payload
    return turn


def journal():
    path, offset, limit = sys.argv[1], int(sys.argv[2]), int(sys.argv[3])
    items = []
    exhausted = False
    size = 0
    changed = set()
    compactions = Compactions(path)
    turn = None
    with open(path, "rb") as f:
        f.seek(offset)
        for _ in range(128):
            line = f.readline()
            if not line or not line.endswith(b"\n"):
                exhausted = True
                break
            record = decode_record(line)
            p = record.get("payload", {})
            if record["type"] == "compacted" and compactions.turn is None:
                # A batch starting inside a turn needs its owner and prior count.
                for earlier_offset, _, earlier in records_before(path, offset):
                    compactions.observe(earlier, earlier_offset)
            marker = compactions.observe(record, offset)
            turn = lifecycle(record, offset, compactions.turn, turn) or turn
            if marker:
                items.append(marker)
            if record.get("type") == "event_msg" and p.get("type") in (
                "item_started",
                "item_completed",
            ):
                item = p["item"]
                started = item_time(record)
                if item["type"] in ITEM_TYPES and started is not None:
                    items.append(
                        {
                            "type": "order",
                            "offset": offset,
                            "id": item["id"],
                            "started_at_ms": started,
                        }
                    )
                if p["type"] == "item_completed" and item["type"] in VISIBLE_TYPES:
                    if item["type"] == "CommandExecution":
                        changed.add(item["id"])
                        items.append(
                            {
                                "type": "command",
                                "id": item["id"],
                                "argv": item["command"],
                            }
                        )
                    items.append(
                        {
                            "type": "completed",
                            "turn_id": p.get("turn_id"),
                            "id": item["id"],
                        }
                    )
                    result = output(item, limit)
                    if result:
                        items.append(result)
                        size += len(json.dumps(result))
            elif record.get("type") == "response_item" and p.get("type") in (
                "function_call_output",
                "custom_tool_call_output",
            ):
                changed.add(p["call_id"])
                size += min(limit, len(json.dumps(p.get("output", ""))))
            offset = f.tell()
            if size > 2 * 1024 * 1024:
                break
    if changed:
        items.extend(command_outputs(path, offset, changed, limit).values())
    print(
        json.dumps(
            {"offset": offset, "items": items, "exhausted": exhausted, "turn": turn}
        )
    )


def index():
    """Read committed identity/order/argv once, without replaying tool results."""
    path, stop = sys.argv[1], int(sys.argv[2])
    orders, commands, completed = {}, {}, []
    compactions = []
    tracker = Compactions(path)
    end = 0
    turn = None
    for offset, end, record in records_before(path, stop):
        marker = tracker.observe(record, offset)
        turn = lifecycle(record, offset, tracker.turn, turn) or turn
        if marker:
            compactions.append(marker)
        payload = record.get("payload", {})
        if record.get("type") != "event_msg" or payload.get("type") not in (
            "item_started",
            "item_completed",
        ):
            continue
        item = payload["item"]
        started = item_time(record)
        if item["type"] in ITEM_TYPES and started is not None:
            order = (started, offset)
            orders[item["id"]] = min(orders.get(item["id"], order), order)
        if payload["type"] != "item_completed":
            continue
        if item["type"] in VISIBLE_TYPES:
            completed.append(item["id"])
        if item["type"] == "CommandExecution":
            commands[item["id"]] = item["command"]
    print(
        json.dumps(
            {
                "orders": orders,
                "commands": commands,
                "completed": completed,
                "compactions": compactions,
                "turn": turn,
                "offset": end,
            }
        )
    )


def offline():
    path, offset, limit = sys.argv[1], 0, int(sys.argv[3])
    turns, orders, outputs, completed = {}, {}, {}, set()
    tracker = Compactions(path)
    current = None
    latest = None
    with open(path, "rb") as f:
        for sequence, line in enumerate(iter(f.readline, b"")):
            if not line.endswith(b"\n"):
                break
            record = decode_record(line)
            p = record.get("payload", {})
            marker = tracker.observe(record, offset)
            event = lifecycle(record, offset, current, latest)
            if event:
                latest = event
            if marker and current in turns:
                ident = marker["id"]
                orders[(current, ident)] = (item_time(record, sequence), offset)
                turns[current]["items"][ident] = marker
            if record.get("type") == "event_msg":
                tid = p.get("turn_id") or current
                kind = p.get("type")
                if kind == "task_started":
                    current = tid
                    turns.setdefault(
                        tid, {"id": tid, "status": "inProgress", "items": {}}
                    )
                elif kind in ("item_started", "item_completed") and tid in turns:
                    item = p["item"]
                    if item["type"] in ITEM_TYPES:
                        ident = item["id"]
                        key = (tid, ident)
                        order = (item_time(record, sequence), offset)
                        orders[key] = min(orders.get(key, order), order)
                        turns[tid]["items"][ident] = project(item)
                        if kind == "item_completed":
                            completed.add(ident)
                            result = output(item, limit)
                            if result:
                                outputs[ident] = result
                elif event and event["status"] != "inProgress" and tid in turns:
                    turns[tid]["status"] = event["status"]
                    if "error" in event:
                        turns[tid]["error"] = event["error"]
                    else:
                        turns[tid].pop("error", None)
            offset = f.tell()
    for tid, turn in turns.items():
        turn["items"] = sorted(
            turn["items"].values(), key=lambda i: orders[(tid, i["id"])]
        )
    outputs.update(command_outputs(path, offset, completed, limit))
    print(
        json.dumps(
            {
                "turns": list(turns.values()),
                "turn": latest,
                "completed": sorted(completed),
                "outputs": outputs,
                "offset": offset,
            }
        )
    )
