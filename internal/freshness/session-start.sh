#!/usr/bin/env bash
set -euo pipefail

# A launcher on PATH can be missing, old, broken or stalled. Ask it for its
# interpreter and run that directly.
interpreter=
for python in python3 /usr/bin/python3; do
  exec 3< <(exec /bin/sh -c 'echo $$; exec "$0" -I -' "$python" 2>/dev/null \
    <<<'import sys; print("acr:" + sys.executable if sys.version_info >= (3, 9) else "")')
  if read -r probe <&3 && ! read -r -t 5 interpreter <&3; then
    interpreter=
    # It may exit before the signal. Report only one that is still running.
    if ! kill "$probe" 2>/dev/null && kill -0 "$probe" 2>/dev/null; then
      printf 'Could not stop %s (process %s)\n' "$python" "$probe" >&2
    fi
  fi
  exec 3<&-
  # The prefix tells an answer from a broken launcher's output.
  if [[ "$interpreter" == acr:/* && -x "${interpreter#acr:}" ]]; then break; fi
  interpreter=
done
if [[ -z "$interpreter" ]]; then
  trap 'exit 0' PIPE ERR
  printf '%s\n' '{"hookSpecificOutput":{"hookEventName":"SessionStart","additionalContext":"Session-start status — Freshness could not run Python 3.9 or later. Check python3 on the agent PATH or run acr freshness run directly."}}'
  exit 0
fi
{ exec 4<&0; } 2>/dev/null || exec 4</dev/null
exec "${interpreter#acr:}" -I - "$0" "$@" <<'PY'
from contextlib import suppress
import fcntl
import hashlib
import json
import os
from pathlib import Path
import select
import shlex
import signal
import subprocess
import sys

HOOK_TIMEOUT = 3
CHECK_TIMEOUT = 60
CANCEL_GRACE = 5

# Bound slow state access and output. The forked worker inherits no timer.
signal.signal(signal.SIGALRM, lambda *_: os._exit(0))
signal.setitimer(signal.ITIMER_REAL, HOOK_TIMEOUT)

root = Path(sys.argv[1]).absolute().parents[3].resolve()
acr = os.environ.get("ACR_BIN") or "acr"
args = [acr, "freshness", "run", "--project", str(root), *sys.argv[2:]]
cache = (Path.home() / "Library/Caches" if sys.platform == "darwin"
         else Path(os.environ.get("XDG_CACHE_HOME") or Path.home() / ".cache"))
base = Path(os.environ.get("ACR_STATE_HOME") or cache / "acr")
key = hashlib.sha256(os.fsencode(root) + b"\0" + b"\0".join(map(os.fsencode, sys.argv[2:]))).hexdigest()
directory = base / "freshness" / "delivery-v4" / key
pending = directory / "notice"

def check_project():
    try:
        check = subprocess.Popen(args, stdin=subprocess.DEVNULL, stdout=subprocess.PIPE,
                                 stderr=subprocess.STDOUT, start_new_session=True)
    except OSError as error:
        return f"Could not run {acr}: {error.strerror}. Please install acr or set ACR_BIN to its executable path."
    timed_out = False
    try:
        output, _ = check.communicate(timeout=max(0, CHECK_TIMEOUT - CANCEL_GRACE))
    except subprocess.TimeoutExpired:
        timed_out = True
        # Give acr time to finish its transaction and save the throttle
        # record. The unreaped leader pins the group until cleanup ends.
        with suppress(ProcessLookupError):  # The group may already be gone.
            os.killpg(check.pid, signal.SIGTERM)
        try:
            output, _ = check.communicate(timeout=CANCEL_GRACE)
        except subprocess.TimeoutExpired as timeout:
            with suppress(ProcessLookupError):  # The group may already be gone.
                os.killpg(check.pid, signal.SIGKILL)
            check.wait()
            if check.stdout.closed:
                # communicate reached EOF before timing out on the process.
                output, _ = check.communicate()
            else:
                # An escaped descendant may still hold a copy of the pipe.
                os.set_blocking(check.stdout.fileno(), False)
                output = (timeout.output or b"") + (check.stdout.read() or b"")
                check.stdout.close()
    failed = check.returncode != 0
    message = output.decode(errors="replace").rstrip("\n")
    if timed_out and (failed or not message):
        failed = True
        advice = f"The update check timed out. Check now with `{shlex.join([acr, 'outdated', '--project', str(root)])}`."
        message = "\n".join(filter(None, (advice, message)))
    elif failed and not message:
        message = f"The update check exited {check.returncode} without details. Retry with `{shlex.join(args)}`."
    if timed_out and failed and sys.argv[2:] != ["--policy", "outdated"]:
        message += f"\nIf an install was interrupted, recover with `{shlex.join([acr, 'realize', '--project', str(root)])}`."
    if not failed and message.startswith("freshness_busy: ") and "\n" not in message:
        return ""
    return message

def notice_lock():
    # Serialize showing and removing a notice with replacing it.
    lock = (directory / "notice.lock").open("a")
    fcntl.flock(lock, fcntl.LOCK_EX)
    return lock

def worker(done):
    os.setsid()
    null = os.open(os.devnull, os.O_RDWR)
    for fd in range(3):
        os.dup2(null, fd)
    # Only the private completion pipe survives detachment. Python opens
    # both it and the worker lock non-inheritable by the check.
    os.closerange(3, done)
    # An unlimited limit does not fit closerange.
    os.closerange(done + 1, min(os.sysconf("SC_OPEN_MAX"), 65536))
    with (directory / "worker.lock").open("a") as lock:
        try:
            fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
        except BlockingIOError:
            return
        message = check_project()
        if message:
            staged = directory / "notice.tmp"
            staged.write_text(json.dumps({"schema_version": 4, "message": message}))
            with notice_lock():
                staged.replace(pending)

attempted = False

def runs_in_grok():
    env = os.environ.get
    agent = Path(sys.argv[1]).absolute().parents[2].name
    # Grok imports only these agents' hooks.
    if agent not in (".claude", ".cursor") or not env("GROK_HOOK_EVENT"):
        return False
    if not (env("CLAUDECODE") or env("CURSOR_VERSION")):
        return True
    # One agent started the other. Claude Code can reuse Grok's session_id, but
    # only Grok sends sessionId to its hooks. Cursor's hooks get session_id.
    field = "session_id" if agent == ".cursor" else "sessionId"
    try:
        with open(4, "rb") as payload:
            return json.load(payload).get(field) == env("GROK_SESSION_ID")
    except (OSError, ValueError, AttributeError) as error:
        print(f"ACR could not identify the hook host: {error}. Check the hook's JSON input.", file=sys.stderr)
        return True  # Keep the notice for a session that can show it.

def emit(message):
    global attempted
    attempted = True
    if sys.stdout is None:
        raise BrokenPipeError
    context = "Session-start status — freshness:\n" + message
    print(json.dumps({"hookSpecificOutput": {"hookEventName": "SessionStart",
                                            "additionalContext": context}}), flush=True)

def deliver(earlier):
    try:
        record = json.loads(pending.read_bytes())
        message = record.get("message") if isinstance(record, dict) and record.get("schema_version") == 4 else None
        if not isinstance(message, str) or not message:
            return
        if earlier:
            message = "From an earlier session's check. The project may have changed since:\n" + message
        emit(message)
        pending.unlink()
    except (OSError, ValueError, RecursionError):
        return  # Nothing saved, or not shown: the next session reads it again.

try:
    mask = os.umask(0o077)
    directory.mkdir(parents=True, exist_ok=True)
    os.umask(mask)
    with notice_lock():
        read, done = os.pipe()
        # Start the check first, so that slow output cannot skip it.
        if os.fork() == 0:
            try:
                worker(done)
            except OSError:
                os.write(done, b"x")  # Let the waiting hook report it.
            os._exit(0)
        os.close(done)
        # Grok runs Claude Code's hook but ignores its output. Keep the notice.
        grok = runs_in_grok()
        if not grok:
            deliver(earlier=True)
    if not (grok or attempted):
        poll = select.poll()
        poll.register(read, select.POLLIN)
        if poll.poll(2000) and os.read(read, 1):
            raise OSError("worker could not use its state")
        with notice_lock():
            deliver(earlier=False)
except OSError:
    if not attempted:
        with suppress(OSError):  # The host may also have closed its output.
            emit("Freshness could not deliver its result. Check ACR_STATE_HOME permissions and run acr freshness run directly.")
os._exit(0)  # Never retry a failed stdout flush during interpreter shutdown.
PY
