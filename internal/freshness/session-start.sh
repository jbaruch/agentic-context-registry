#!/usr/bin/env bash
set -euo pipefail

# Bound the host's wait, including executable lookup and state access. The
# background check has a separate deadline after the host closes its pipe.
run_check() {
  exec 2>/dev/null
  local python=python3
  if ! command -v "$python" >/dev/null; then
    python=/usr/bin/python3
  fi
  if ! command -v "$python" >/dev/null; then
    printf '%s\n' '{"hookSpecificOutput":{"hookEventName":"SessionStart","additionalContext":"Session-start status — Freshness needs python3 on the agent PATH. Run acr freshness run directly to check this project."}}'
    exit 0
  fi
  if ! "$python" -I - "$0" "$@" <<'PY'
import fcntl
import hashlib
import json
import os
from pathlib import Path
import shlex
import signal
import stat
import subprocess
import sys
import tempfile
import time

CHECK_TIMEOUT = 60
CANCEL_GRACE = 5
# Apple Python 3.9 has a process-local monotonic origin. Read kernel uptime.
UPTIME_CLOCK = getattr(time, "CLOCK_UPTIME_RAW", time.CLOCK_MONOTONIC)

os.setsid()
root = Path(sys.argv[1]).absolute().parents[3].resolve()
acr = os.environ.get("ACR_BIN") or "acr"
args = [acr, "freshness", "run", "--project", str(root), *sys.argv[2:]]
cache = (Path.home() / "Library/Caches" if sys.platform == "darwin"
         else Path(os.environ.get("XDG_CACHE_HOME") or Path.home() / ".cache"))
base = Path(os.environ.get("ACR_STATE_HOME") or cache / "acr")
key = hashlib.sha256(os.fsencode(root) + b"\0" + b"\0".join(map(os.fsencode, sys.argv[2:]))).hexdigest()
directory = base / "freshness" / "delivery-v2" / key
original_mask = os.umask(0o077)
directory.mkdir(parents=True, exist_ok=True)
os.umask(original_mask)
lock = os.open(directory, os.O_RDONLY)
pending = directory / "notice"

def read_record():
    try:
        record = json.loads(pending.read_bytes())
    except (FileNotFoundError, UnicodeDecodeError, json.JSONDecodeError):
        return {}
    return record if isinstance(record, dict) and record.get("schema_version") in (2, 3) else {}

def publish(version, **fields):
    with tempfile.NamedTemporaryFile(dir=directory, delete=False) as staged:
        staged.write(json.dumps(dict(schema_version=version, **fields)).encode())
    os.replace(staged.name, pending)

def entry(path):
    try:
        st = path.lstat()
    except OSError as error:
        return {"errno": error.errno}
    return [st.st_dev, st.st_ino, st.st_mode, st.st_size, st.st_mtime_ns, st.st_ctime_ns]

def inputs():
    state = root / ".agents"
    try:
        mode = state.lstat().st_mode
    except OSError as error:
        directory_mode = {"errno": error.errno}
        lock_entry = None
    else:
        directory_mode = mode
        lock_entry = entry(state / "registry.lock") if stat.S_ISDIR(mode) else None
    return [entry(root / "agents.yaml"), directory_mode, lock_entry]

def declarations():
    try:
        return (root / "agents.yaml").read_bytes()
    except OSError:
        return None

def busy_notice(message):
    # Only the standalone CLI busy code means nothing ran. Keep any other
    # diagnostics that the executable returned alongside it.
    return message.startswith("freshness_busy: ") and "\n" not in message

def running(record):
    pid, start = record.get("pid"), record.get("start")
    if not (type(pid) is int and 0 < pid <= 2**31-1 and type(start) is int):
        return False
    deadline_ns = CHECK_TIMEOUT * 1_000_000_000
    if time.time_ns() - pending.stat().st_mtime_ns >= deadline_ns:
        age = time.clock_gettime_ns(UPTIME_CLOCK) - start
        if age < 0 or age >= deadline_ns:  # Lower uptime means a different boot.
            return False
    try:
        os.kill(pid, 0)
    except ProcessLookupError:
        return False
    except PermissionError:
        pass  # The holder exists but belongs to another uid.
    return True

# Hold the directory lock only while claiming or delivering. A replaced
# worker must prove it still owns the claim before publishing anything.
fcntl.flock(lock, fcntl.LOCK_EX)
record = read_record()
if running(record):
    sys.exit(0)
outdated = sys.argv[2:] == ["--policy", "outdated"]
fingerprint = inputs()
declared = declarations()
message = record.get("message")
bound_to_inputs = outdated or "inputs" in record
observed_inputs = record.get("inputs") if record.get("schema_version") == 3 else None
if not (isinstance(message, str) and message and not busy_notice(message) and
        (not bound_to_inputs or observed_inputs == fingerprint)):
    stale_update = (outdated and observed_inputs is not None and isinstance(message, str) and
                    message.startswith(("freshness_outdated: ", "dependency_hold_resumable: ")))
    previous_message = message if stale_update else None
    # Only the runner knows whether the replacement check was throttled.
    child_env = dict(os.environ, ACR_FRESHNESS_STALE_UPDATE="1" if stale_update else "")
    owner = {"pid": os.getpid(), "start": time.clock_gettime_ns(UPTIME_CLOCK)}
    publish(2, **owner)
    fcntl.flock(lock, fcntl.LOCK_UN)
    retry = " ".join(map(shlex.quote, args))
    failed = True
    try:
        check = subprocess.Popen(args, env=child_env, stdin=subprocess.DEVNULL, stdout=subprocess.PIPE,
                                 stderr=subprocess.STDOUT, start_new_session=True)
    except OSError as error:
        message = f"Could not run {acr}: {error.strerror}. Please install acr or set ACR_BIN to its executable path."
    else:
        timed_out = False
        try:
            output, _ = check.communicate(timeout=max(0, CHECK_TIMEOUT - CANCEL_GRACE))
        except subprocess.TimeoutExpired:
            timed_out = True
            # Give acr time to finish its transaction and save the throttle
            # record. The unreaped leader pins the group until cleanup ends.
            try:
                os.killpg(check.pid, signal.SIGTERM)
            except ProcessLookupError:
                pass  # The group already exited.
            try:
                output, _ = check.communicate(timeout=CANCEL_GRACE)
            except subprocess.TimeoutExpired:
                try:
                    os.killpg(check.pid, signal.SIGKILL)
                except ProcessLookupError:
                    pass  # The group already exited.
                check.stdout.close()
                check.wait()
                output = b""
        failed = check.returncode != 0
        message = output.decode(errors="replace").rstrip("\n")
        if timed_out and not message:
            failed = True
            message = f"The update check timed out. Check now with `{shlex.join([acr, 'outdated', '--project', str(root)])}`."
        elif timed_out and failed:
            message = "The update check timed out.\n" + message
        elif failed and not message:
            message = f"The update check exited {check.returncode} without details. Retry with `{retry}`."
        if failed and not outdated and declarations() == declared:
            # The install may have rewritten its own files before it failed.
            # Changed declarations mean someone else edited the project.
            fingerprint = inputs()
        if timed_out and failed and not outdated:
            message += f"\nIf an install was interrupted, recover with `{shlex.join([acr, 'realize', '--project', str(root)])}`."
    # Outdated advice describes an observation. A successful install reports
    # actions it already took, including any required restart.
    bound_to_inputs = failed or outdated
    fcntl.flock(lock, fcntl.LOCK_EX)
    record = read_record()
    if record.get("pid") != owner["pid"] or record.get("start") != owner["start"]:
        sys.exit(0)
    if not failed and busy_notice(message):
        if previous_message:
            publish(3, message=previous_message, inputs=observed_inputs)
            sys.exit(0)
        message = ""
    if not message:
        pending.unlink()
        sys.exit(0)

payload = (json.dumps({"hookSpecificOutput": {"hookEventName": "SessionStart",
               "additionalContext": "Session-start status — freshness:\n" + message}}) + "\n").encode()

try:
    sys.stdout.buffer.write(payload)
    sys.stdout.buffer.flush()
except BrokenPipeError:
    # An undelivered notice is already on disk. Keep its original inputs on
    # delivery retries. Only a new worker needs to replace its claim.
    if "pid" in record:
        publish(3, message=message, **({"inputs": fingerprint} if bound_to_inputs else {}))
    os._exit(0)

pending.unlink()
PY
  then
    printf '%s\n' '{"hookSpecificOutput":{"hookEventName":"SessionStart","additionalContext":"Session-start status — Freshness could not deliver its result. Check ACR_STATE_HOME permissions and run acr freshness run directly."}}'
  fi
}

if IFS= read -r -t 2 reply < <(run_check "$@"); then
  printf '%s\n' "$reply"
fi
exit 0
