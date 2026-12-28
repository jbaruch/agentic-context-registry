#!/usr/bin/env bash
set -euo pipefail

# Bound the host's wait, including executable lookup and state access. The
# worker owns only the pipe and can finish a transactional install after EOF.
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
import subprocess
import sys
import tempfile

os.setsid()
root = Path(sys.argv[1]).absolute().parents[3].resolve()
acr = os.environ.get("ACR_BIN") or "acr"
args = [acr, "freshness", "run", "--project", str(root), *sys.argv[2:]]
cache = (Path.home() / "Library/Caches" if sys.platform == "darwin"
         else Path(os.environ.get("XDG_CACHE_HOME") or Path.home() / ".cache"))
base = Path(os.environ.get("ACR_STATE_HOME") or cache / "acr")
key = hashlib.sha256(os.fsencode(root) + b"\0" + b"\0".join(map(os.fsencode, sys.argv[2:]))).hexdigest()
directory = base / "freshness" / "delivery-v1" / key
original_mask = os.umask(0o077)
directory.mkdir(parents=True, exist_ok=True)
os.umask(original_mask)
lock = os.open(directory, os.O_RDONLY)
try:
    fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
except BlockingIOError:
    sys.exit(0)

pending = directory / "notice"
try:
    record = json.loads(pending.read_bytes())
except (FileNotFoundError, UnicodeDecodeError, json.JSONDecodeError):
    record = None

if (isinstance(record, dict) and record.get("schema_version") == 1
        and isinstance(record.get("message"), str) and record["message"]):
    message = record["message"]
else:
    pending.unlink(missing_ok=True)
    try:
        check = subprocess.run(args, stdin=subprocess.DEVNULL, stdout=subprocess.PIPE,
                               stderr=subprocess.STDOUT)
        message = check.stdout.decode(errors="replace").rstrip("\n")
        if check.returncode and not message:
            retry = " ".join(map(shlex.quote, args))
            message = f"The update check exited {check.returncode} without details. Retry with `{retry}`."
    except OSError as error:
        message = f"Could not run {acr}: {error.strerror}. Please install acr or set ACR_BIN to its executable path."
    if not message:
        sys.exit(0)

payload = (json.dumps({"hookSpecificOutput": {"hookEventName": "SessionStart",
               "additionalContext": "Session-start status — freshness:\n" + message}}) + "\n").encode()

try:
    sys.stdout.buffer.write(payload)
    sys.stdout.buffer.flush()
except BrokenPipeError:
    # The host's deadline expired. Publish the completed notice atomically.
    with tempfile.NamedTemporaryFile(dir=directory, delete=False) as staged:
        staged.write(json.dumps({"schema_version": 1, "message": message}).encode())
    os.replace(staged.name, pending)
    os._exit(0)

if pending.exists():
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
