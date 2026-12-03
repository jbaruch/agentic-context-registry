#!/usr/bin/python3
"""Run native Go tests or a build in the ACR Mini capacity pool."""

import argparse
from contextlib import contextmanager
import fcntl
import os
from pathlib import Path
import pwd
import stat
import sys
import time
from typing import Generator


MINI_JOB = "/usr/local/libexec/mini-job"
LEASED = "--inside-mini-job"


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


def run_go(pool: Path, args: list[str], cold: bool) -> None:
    # mini-job has already set TMPDIR, MINI_SCRATCH and the per-run GOCACHE.
    os.environ["GOTMPDIR"] = os.environ["TMPDIR"]
    private_dir(pool)
    with slot(pool) as fd:
        if not cold:
            cache = pool / "go-build"
            private_dir(cache)
            os.environ["GOCACHE"] = str(cache)
        # The Go process itself holds the slot even if mini-job is killed.
        os.set_inheritable(fd, True)
        os.execvp("go", ["go", args[0], "-p", "4", *args[1:]])


def main(argv: list[str]) -> int:
    leased = argv[:1] == [LEASED]
    if leased:
        argv = argv[1:]
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--cold-cache", action="store_true", help="use Mini's per-run Go cache")
    parser.add_argument("command", choices=("test", "build"))
    parser.add_argument("args", nargs=argparse.REMAINDER, help="arguments to go test or go build")
    options = parser.parse_args(argv)
    args: list[str] = options.args
    if any(arg.split("=", 1)[0] in ("-p", "--p") for arg in args):
        parser.error("the Mini capacity pool fixes Go package parallelism at -p 4")
    try:
        if leased:
            # Use the account record, not HOME or the checkout, to find the pool.
            home = Path(pwd.getpwuid(os.getuid()).pw_dir)
            run_go(home / ".local/state/acr-mini-go", [options.command, *args], options.cold_cache)
        else:
            os.execv(
                MINI_JOB,
                [MINI_JOB, "run", "--", sys.executable, str(Path(__file__).resolve()), LEASED, *argv],
            )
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
