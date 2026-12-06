#!/usr/bin/env python3
"""Lightweight Mini pool contract checks. Never executes the real Go tool."""

from __future__ import annotations

from contextlib import ExitStack, redirect_stderr, redirect_stdout
import io
import json
import os
from pathlib import Path
import runpy
import select
import signal
import subprocess
import sys
import tempfile
from typing import BinaryIO
import unittest
from unittest.mock import patch


ENTRY = Path(__file__).with_name("mini-go.py").resolve()
FAKE_GO = """#!/bin/sh
exec "$PILOT_PYTHON" -c '
import json, os, sys
from pathlib import Path
if sys.argv[1] == "env":
    args = sys.argv[2:]
    if args[:1] == ["-C"]:
        os.chdir(args[1])
        args = args[2:]
    assert args == ["GOCACHEPROG"], args
    config = Path("fake-go-env")
    print(os.environ["GOCACHEPROG"] or (config.read_text() if config.exists() else ""))
    sys.exit(0)
keys = ("TMPDIR", "GOTMPDIR", "MINI_SCRATCH", "GOCACHE")
print(json.dumps([sys.argv[1:], *[os.environ[key] for key in keys]]), flush=True)
sys.exit(int(sys.stdin.readline()))
' "$@"
"""
RUN = """
import runpy, sys, time
from types import SimpleNamespace
from unittest.mock import patch
main = runpy.run_path(sys.argv[1])["main"]
sleep = time.sleep
def waiting(seconds):
    print("waiting", flush=True)
    time.sleep = sleep
    sleep(seconds)
time.sleep = waiting
with patch("pwd.getpwuid", return_value=SimpleNamespace(pw_dir=sys.argv[2])):
    sys.exit(main(["--inside-mini-job", *sys.argv[3:]]))
"""
RUN_JSON = """
import runpy, sys
main = runpy.run_path(sys.argv[1])["main"]
main.__globals__["MINI_JOB"] = sys.argv[2]
sys.exit(main(sys.argv[3:]))
"""


def install_fake_go(root: Path) -> None:
    fake_go = root / "go"
    fake_go.write_text(FAKE_GO, encoding="utf-8")
    fake_go.chmod(0o700)


class MiniGoTest(unittest.TestCase):
    def test_json_capture_preserves_shared_offset_and_bounds_late_output(self) -> None:
        diagnostic = b"fixture diagnostic\n"
        late = b"late output\n"
        stderr_fd = -1
        pread = os.pread

        def read(fd: int, size: int, offset: int) -> bytes:
            if fd != stderr_fd:
                # Model a writer sharing the open file offset while stdout is read.
                self.assertEqual(os.lseek(stderr_fd, 0, os.SEEK_CUR), len(diagnostic))
                os.write(stderr_fd, late)
            result = pread(fd, size, offset)
            self.assertEqual(os.lseek(stderr_fd, 0, os.SEEK_CUR), len(diagnostic + late))
            return result

        run_json = runpy.run_path(str(ENTRY))["run_json"]
        with ExitStack() as stack:
            launch = stack.enter_context(patch("subprocess.Popen"))
            job = launch.return_value.__enter__.return_value

            def wait() -> int:
                nonlocal stderr_fd
                stdout_file: BinaryIO = launch.call_args.kwargs["stdout"]
                stderr_file: BinaryIO = launch.call_args.kwargs["stderr"]
                os.write(stdout_file.fileno(), b"fixture output\n")
                stderr_fd = stderr_file.fileno()
                os.write(stderr_fd, diagnostic)
                return 23

            job.wait.side_effect = wait
            reads = stack.enter_context(patch("os.pread", side_effect=read))
            stdout = stack.enter_context(redirect_stdout(io.StringIO()))
            stderr = stack.enter_context(redirect_stderr(io.StringIO()))
            self.assertEqual(run_json(["inert fixture"]), 23)
        self.assertTrue(reads.called)
        self.assertEqual(json.loads(stdout.getvalue()), {
            "exit_code": 23, "stdout": "fixture output\n", "stderr": diagnostic.decode(),
        })
        self.assertEqual(stderr.getvalue(), diagnostic.decode())

    def test_json_result_keeps_status_and_streams_separate(self) -> None:
        with tempfile.TemporaryDirectory() as directory:
            helper = Path(directory) / "mini-job"
            helper.write_text(
                '#!/bin/sh\nexec "$PILOT_PYTHON" -c \'\n'
                'import os, signal, sys\n'
                'assert sys.argv[1:3] == ["run", "--"]\n'
                'assert sys.argv[-4:-2] == ["--inside-mini-job", "--json"]\n'
                'mode = sys.argv[-1]\n'
                'if mode == "signal":\n'
                '    os.kill(os.getppid(), signal.SIGTERM)\n'
                '    signal.pause()\n'
                'print("fixture output")\n'
                'if mode == "stderr":\n'
                '    print("fixture diagnostic", file=sys.stderr)\n'
                'sys.exit(0 if mode == "pass" else 23)\n'
                '\' "$@"\n',
                encoding="utf-8",
            )
            helper.chmod(0o700)
            for mode, status, stdout, stderr in (
                ("pass", 0, "fixture output\n", ""),
                ("stderr", 23, "fixture output\n", "fixture diagnostic\n"),
                ("stdout", 23, "fixture output\n", ""),
                ("signal", 143, "", ""),
            ):
                with self.subTest(mode=mode):
                    result = subprocess.run(
                        [sys.executable, "-c", RUN_JSON, str(ENTRY), str(helper),
                         "--json", "test", mode],
                        env={**os.environ, "PILOT_PYTHON": sys.executable},
                        capture_output=True, timeout=5,
                    )
                    self.assertEqual(result.returncode, status)
                    self.assertEqual(json.loads(result.stdout), {
                        "exit_code": status, "stdout": stdout, "stderr": stderr,
                    })
                    if status and not stderr:
                        self.assertIn(f"mini-go: exited {status}".encode(), result.stderr)
                    else:
                        self.assertEqual(result.stderr.decode(), stderr)

    def test_public_entry_uses_mini_job(self) -> None:
        main = runpy.run_path(str(ENTRY))["main"]
        arguments = ["--cold-cache", "test", "-race", "./..."]
        with patch("os.execv") as launch:
            self.assertEqual(main(arguments), 0)
        helper = "/usr/local/libexec/mini-job"
        launch.assert_called_once_with(
            helper, [helper, "run", "--", sys.executable, str(ENTRY), "--inside-mini-job", *arguments],
        )
        for args in (
            ["test", "./...", "--p=9"],
            ["build", "-p", "9", "./..."],
            ["test", "-C=subdir", "-p=9", "./...", "-args", "-p=fixture"],
            ["test", "-run", "-args", "./...", "-p=9"],
            ["test", "./...", "-run", "--", "-p=9"],
            ["test", "./...", "-buildvcs", "-p=9"],
            ["test", "./...", "-fixture", "value", "-p=9"],
        ):
            with self.subTest(args=args), redirect_stderr(io.StringIO()) as stderr:
                with self.assertRaises(SystemExit) as failure:
                    main(args)
                self.assertEqual(failure.exception.code, 2)
                self.assertIn("fixes Go package parallelism at -p 4", stderr.getvalue())

    def test_cold_cache_refuses_effective_external_cache(self) -> None:
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            install_fake_go(root)
            subdir = root / "subdir"
            subdir.mkdir()
            for source in ("process", "persisted"):
                with self.subTest(source=source):
                    if source == "persisted":
                        (subdir / "fake-go-env").write_text("fixture-cache", encoding="utf-8")
                    result = subprocess.run(
                        [sys.executable, "-c", RUN, str(ENTRY), str(root),
                         "--cold-cache", "test", "-C", "subdir", "./..."],
                        cwd=root, input=b"0\n", capture_output=True, timeout=5,
                        env={
                            **os.environ, "PATH": str(root), "PILOT_PYTHON": sys.executable,
                            "TMPDIR": str(root), "MINI_SCRATCH": str(root), "GOCACHE": str(root),
                            "GOCACHEPROG": "fixture-cache" if source == "process" else "",
                        },
                    )
                    self.assertEqual(result.returncode, 1)
                    self.assertEqual(result.stdout, b"")
                    self.assertIn(b"go env -u GOCACHEPROG", result.stderr)

    def test_two_shared_slots_and_lease_environment(self) -> None:
        with tempfile.TemporaryDirectory() as directory, ExitStack() as cleanup:
            root = Path(directory)
            install_fake_go(root)
            for name in ("checkout-a", "checkout-b"):
                (root / name).mkdir()

            def start(name: str, checkout: str, *args: str) -> subprocess.Popen[bytes]:
                scratch = root / name
                for kind in ("tmp", "scratch", "cache"):
                    (scratch / kind).mkdir(parents=True)
                process = cleanup.enter_context(subprocess.Popen(
                    [sys.executable, "-c", RUN, str(ENTRY), str(root), *args],
                    cwd=root / checkout,
                    env={
                        **os.environ, "PATH": str(root), "PILOT_PYTHON": sys.executable,
                        "GOCACHEPROG": "",
                        "TMPDIR": str(scratch / "tmp"),
                        "MINI_SCRATCH": str(scratch / "scratch"), "GOCACHE": str(scratch / "cache"),
                    },
                    stdin=subprocess.PIPE, stdout=subprocess.PIPE, bufsize=0,
                ))
                cleanup.callback(self.stop, process)
                return process

            test_args = ["-race", "./...", "-args", "-p=fixture"]
            first = start("first", "checkout-a", "test", "-C", "subdir", *test_args)
            self.assert_run(first, root, "first", ["test", "-C", "subdir", "-p", "4", *test_args])
            test_args = ["./...", "--args", "--p", "fixture"]
            second = start("second", "checkout-b", "test", "--C=subdir", *test_args)
            self.assert_run(second, root, "second", ["test", "--C=subdir", "-p", "4", *test_args])
            third = start("third", "checkout-b", "--cold-cache", "build", "./cmd/acr")
            self.assertEqual(self.line(third), b"waiting\n")

            assert first.stdin is not None
            first.stdin.write(b"23\n")
            self.assertEqual(first.wait(timeout=5), 23)
            self.assert_run(third, root, "third", ["build", "-p", "4", "./cmd/acr"], cold=True)
            self.assertIsNone(second.poll())
            third.send_signal(signal.SIGTERM)
            self.assertEqual(third.wait(timeout=5), -signal.SIGTERM)

            for name, test_args in (
                ("fourth", ["./...", "-short", "fixture", "-p=fixture"]),
                ("fifth", ["--", "-p=fixture"]),
            ):
                with self.subTest(args=test_args):
                    # JSON capture belongs outside Mini. Its leased re-entry
                    # still execs the same Go command with the same slot.
                    process = start(name, "checkout-a", "--json", "test", *test_args)
                    self.assert_run(process, root, name, ["test", "-p", "4", *test_args])
                    assert process.stdin is not None
                    process.stdin.write(b"0\n")
                    self.assertEqual(process.wait(timeout=5), 0)

    @staticmethod
    def stop(process: subprocess.Popen[bytes]) -> None:
        if process.poll() is None:
            process.kill()
        process.wait(timeout=5)

    @staticmethod
    def line(process: subprocess.Popen[bytes]) -> bytes:
        assert process.stdout is not None
        if not select.select([process.stdout], [], [], 5)[0]:
            raise AssertionError("inert process did not report its state")
        return process.stdout.readline()

    def assert_run(
        self, process: subprocess.Popen[bytes], root: Path, name: str, args: list[str],
        cold: bool = False,
    ) -> None:
        expected_cache = root / name / "cache" if cold else root / ".local/state/acr-mini-go/go-build"
        self.assertEqual(json.loads(self.line(process)), [
            args, str(root / name / "tmp"), str(root / name / "tmp"), str(root / name / "scratch"),
            str(expected_cache),
        ])


if __name__ == "__main__":
    unittest.main()
