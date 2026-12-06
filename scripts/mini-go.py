#!/usr/bin/python3
"""Run native Go tests or a build in the ACR Mini capacity pool.

--json emits one result on stdout with exit_code (integer), stdout and stderr
(UTF-8 text, replacing invalid bytes). A nonzero exit has a stderr diagnostic.
Usage or capture setup errors may exit nonzero without a result.
"""

import argparse
from contextlib import contextmanager
import fcntl
import json
import os
from pathlib import Path
import pwd
import signal
import stat
import subprocess
import sys
import tempfile
import time
from typing import Generator, Optional


MINI_JOB = "/usr/local/libexec/mini-job"
LEASED = "--inside-mini-job"
CHDIR_FLAGS = ("-C", "--C")
# Match cmd/go's value-taking flags so a value like "-args" isn't a delimiter.
BUILD_VALUE_FLAGS = frozenset("""
    C asmflags buildmode compiler covermode coverpkg debug-actiongraph
    debug-runtime-trace debug-trace gcflags gccgoflags installsuffix ldflags mod
    modfile o overlay pgo pkgdir tags toolexec
""".split())
TEST_BINARY_VALUE_FLAGS = frozenset("""
    bench benchtime blockprofile blockprofilerate count coverprofile cpu cpuprofile
    fuzz fuzzminimizetime fuzztime list memprofile memprofilerate mutexprofile
    mutexprofilefraction outputdir parallel run shuffle skip timeout trace
""".split())
TEST_VALUE_FLAGS = (
    BUILD_VALUE_FLAGS | TEST_BINARY_VALUE_FLAGS | {"exec", "vet"}
    | {f"test.{name}" for name in TEST_BINARY_VALUE_FLAGS}
)
TEST_BUILD_BOOL_FLAGS = frozenset("""
    a asan buildvcs c cover json linkshared modcacherw msan n race trimpath work x
""".split())
TEST_FORWARDED_BOOL_FLAGS = frozenset("artifacts benchmem failfast fullpath short v".split())
TEST_BOOL_FLAGS = TEST_BUILD_BOOL_FLAGS | TEST_FORWARDED_BOOL_FLAGS | {
    f"test.{name}" for name in TEST_FORWARDED_BOOL_FLAGS
}


def private_dir(path: Path) -> None:
    path.mkdir(mode=0o700, parents=True, exist_ok=True)
    entry = path.lstat()
    if (
        not stat.S_ISDIR(entry.st_mode)
        or entry.st_uid != os.getuid()
        or entry.st_mode & 0o077
    ):
        raise ValueError(f"expected an owner-only directory at {path}")


@contextmanager
def slot(pool: Path) -> Generator[int, None, None]:
    while True:
        for name in ("slot-1", "slot-2"):
            fd = os.open(pool / name, os.O_CREAT | os.O_RDWR | os.O_NOFOLLOW, 0o600)
            try:
                entry = os.fstat(fd)
                if not stat.S_ISREG(entry.st_mode) or entry.st_uid != os.getuid():
                    raise ValueError(f"expected an owned lock file at {pool / name}")
                try:
                    fcntl.flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
                except BlockingIOError:
                    continue
                yield fd
                return
            finally:
                os.close(fd)
        time.sleep(0.25)


def has_parallelism_override(command: str, args: list[str]) -> bool:
    test = command == "test"
    value_flags = TEST_VALUE_FLAGS if test else BUILD_VALUE_FLAGS
    saw_packages = in_packages = after_unknown = False
    tokens = iter(args)
    for arg in tokens:
        if arg == "--" or (test and arg in ("-args", "--args")):
            break
        flag, equals, _ = arg.partition("=")
        name = flag[2:] if flag.startswith("--") else flag[1:]
        if not arg.startswith("-") or not name or name.startswith("-"):
            if not test:
                break
            if saw_packages and not in_packages:
                # Go forwards a later positional argument and the rest of argv
                # unless that argument might be the value of an unknown flag.
                if not after_unknown:
                    break
            else:
                saw_packages = in_packages = True
            after_unknown = False
            continue
        in_packages = after_unknown = False
        if name == "p":
            return True
        if name in value_flags:
            if not equals:
                next(tokens, None)
        elif test and name not in TEST_BOOL_FLAGS:
            saw_packages = True
            after_unknown = not equals
    return False


def check_cold_cache(chdir: list[str]) -> None:
    # Emptying the process variable would still let Go read its persisted setting.
    # Query in the same directory so Go selects the same toolchain as the run.
    result = subprocess.run(["go", "env", *chdir, "GOCACHEPROG"], stdout=subprocess.PIPE)
    if result.returncode != 0:
        raise ValueError("cannot verify cold-cache isolation; fix the error from go env GOCACHEPROG and retry")
    if result.stdout != b"\n":
        raise ValueError(
            "cold-cache mode requires GOCACHEPROG to be unset; remove it from the shell "
            "or Go environment configuration (go env -u GOCACHEPROG for a user setting)"
        )


def run_go(pool: Path, command: str, chdir: list[str], args: list[str], cold: bool) -> None:
    # mini-job has already set TMPDIR, MINI_SCRATCH and the per-run GOCACHE.
    os.environ["GOTMPDIR"] = os.environ["TMPDIR"]
    private_dir(pool)
    with slot(pool) as fd:
        if cold:
            check_cold_cache(chdir)
        else:
            cache = pool / "go-build"
            private_dir(cache)
            os.environ["GOCACHE"] = str(cache)
        # The Go process itself holds the slot even if mini-job is killed.
        os.set_inheritable(fd, True)
        os.execvp("go", ["go", command, *chdir, "-p", "4", *args])


def read_capture(fd: int, size: int) -> str:
    data = bytearray()
    while len(data) < size:
        chunk = os.pread(fd, min(size - len(data), 64 * 1024), len(data))
        if not chunk:
            break
        data.extend(chunk)
    return data.decode("utf-8", errors="replace")


def run_json(command: list[str]) -> int:
    # Capture outside the lease so mini-job and Go retain their existing exec
    # and lock lifetimes. Regular files don't wait for a detached writer's EOF.
    with tempfile.TemporaryFile() as stdout, tempfile.TemporaryFile() as stderr:
        job: Optional[subprocess.Popen[bytes]] = None
        pending: list[int] = []

        def relay(signum: int, _frame: object) -> None:
            if job is None:
                pending.append(signum)
                return
            try:
                os.killpg(job.pid, signum)
            except ProcessLookupError:
                return  # The job group has already exited.

        previous = {
            sig: signal.signal(sig, relay)
            for sig in (signal.SIGHUP, signal.SIGINT, signal.SIGTERM)
        }
        try:
            with subprocess.Popen(
                command, stdout=stdout, stderr=stderr, start_new_session=True,
            ) as job:
                for signum in pending:
                    relay(signum, None)
                status = job.wait()
        finally:
            for sig, handler in previous.items():
                signal.signal(sig, handler)
        exit_code = status if status >= 0 else 128 - status
        # Snapshot both lengths before reading. A remaining writer can append
        # to either file, and pread leaves its shared file offset untouched.
        stdout_fd, stderr_fd = stdout.fileno(), stderr.fileno()
        stdout_size = os.fstat(stdout_fd).st_size
        stderr_size = os.fstat(stderr_fd).st_size
        output = read_capture(stdout_fd, stdout_size)
        diagnostic = read_capture(stderr_fd, stderr_size)
        if exit_code:
            print(
                diagnostic or f"mini-go: exited {exit_code}; inspect the JSON stdout field for Go output.",
                file=sys.stderr,
                end="" if diagnostic.endswith("\n") else "\n",
            )
        print(json.dumps({"exit_code": exit_code, "stdout": output, "stderr": diagnostic}))
        return exit_code


def main(argv: list[str]) -> int:
    leased = argv[:1] == [LEASED]
    if leased:
        argv = argv[1:]
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--cold-cache", action="store_true", help="use Mini's per-run Go cache")
    parser.add_argument("--json", action="store_true", help="emit a structured result for agents")
    parser.add_argument("command", choices=("test", "build"))
    parser.add_argument("args", nargs=argparse.REMAINDER, help="arguments to go test or go build")
    options = parser.parse_args(argv)
    # Wrapper options take no values, so the first command token marks the
    # boundary. argparse can consume an immediate "--" even with REMAINDER.
    args = argv[argv.index(options.command) + 1:]
    chdir: list[str] = []
    if args and args[0].partition("=")[0] in CHDIR_FLAGS:
        width = 2 if args[0] in CHDIR_FLAGS else 1
        if len(args) < width:
            parser.error("Go's leading -C requires a directory")
        chdir, args = args[:width], args[width:]
    if has_parallelism_override(options.command, args):
        parser.error("the Mini capacity pool fixes Go package parallelism at -p 4")
    try:
        if leased:
            # Use the account record, not HOME or the checkout, to find the pool.
            home = Path(pwd.getpwuid(os.getuid()).pw_dir)
            run_go(home / ".local/state/acr-mini-go", options.command, chdir, args, options.cold_cache)
        else:
            command = [
                MINI_JOB, "run", "--", sys.executable, str(Path(__file__).resolve()), LEASED, *argv,
            ]
            if options.json:
                return run_json(command)
            os.execv(MINI_JOB, command)
    except (OSError, ValueError) as error:
        print(
            f"mini-go: {error}. Check the Mini job helper, Go on PATH, and pool permissions.",
            file=sys.stderr,
        )
        return 1
    except KeyboardInterrupt:
        return 130
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
