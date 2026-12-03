#!/usr/bin/env python3
"""Lightweight Mini pool contract checks. Never executes the real Go tool."""

from __future__ import annotations

from contextlib import ExitStack, redirect_stderr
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
import unittest
from unittest.mock import patch


ENTRY = Path(__file__).with_name("mini-go.py").resolve()
FAKE_GO = """#!/bin/sh
exec "$PILOT_PYTHON" -c '
import json, os, sys
keys = ("TMPDIR", "GOTMPDIR", "MINI_SCRATCH", "GOCACHE")
print(json.dumps([sys.argv[1:], *[os.environ[key] for key in keys]]), flush=True)
sys.exit(int(sys.stdin.readline()))
' "$@"
"""
RUN = """
from pathlib import Path
import runpy, sys, time
run = runpy.run_path(sys.argv[1])["run_go"]
sleep = time.sleep
def waiting(seconds):
    print("waiting", flush=True)
    time.sleep = sleep
    sleep(seconds)
time.sleep = waiting
run(Path(sys.argv[2]), sys.argv[4:], sys.argv[3] == "cold")
"""


class MiniGoTest(unittest.TestCase):
    def test_public_entry_uses_mini_job(self) -> None:
        main = runpy.run_path(str(ENTRY))["main"]
        arguments = ["--cold-cache", "test", "-race", "./..."]
        with patch("os.execv") as launch:
            self.assertEqual(main(arguments), 0)
        helper = "/usr/local/libexec/mini-job"
        launch.assert_called_once_with(
            helper, [helper, "run", "--", sys.executable, str(ENTRY), "--inside-mini-job", *arguments],
        )
        for command in ("test", "build"):
            with self.subTest(command=command), redirect_stderr(io.StringIO()) as stderr:
                with self.assertRaises(SystemExit) as failure:
                    main([command, "./...", "--p=9"])
                self.assertEqual(failure.exception.code, 2)
                self.assertIn("fixes Go package parallelism at -p 4", stderr.getvalue())

    def test_two_shared_slots_and_lease_environment(self) -> None:
        with tempfile.TemporaryDirectory() as directory, ExitStack() as cleanup:
            root = Path(directory)
            fake_go = root / "go"
            fake_go.write_text(FAKE_GO, encoding="utf-8")
            fake_go.chmod(0o700)
            pool = root / "pool"
            for name in ("checkout-a", "checkout-b"):
                (root / name).mkdir()

            def start(name: str, checkout: str, mode: str, *args: str) -> subprocess.Popen[bytes]:
                scratch = root / name
                for kind in ("tmp", "scratch", "cache"):
                    (scratch / kind).mkdir(parents=True)
                process = cleanup.enter_context(subprocess.Popen(
                    [sys.executable, "-c", RUN, str(ENTRY), str(pool), mode, *args],
                    cwd=root / checkout,
                    env={
                        **os.environ, "PATH": str(root), "PILOT_PYTHON": sys.executable,
                        "TMPDIR": str(scratch / "tmp"),
                        "MINI_SCRATCH": str(scratch / "scratch"), "GOCACHE": str(scratch / "cache"),
                    },
                    stdin=subprocess.PIPE, stdout=subprocess.PIPE, bufsize=0,
                ))
                cleanup.callback(self.stop, process)
                return process

            first = start("first", "checkout-a", "warm", "test", "-race", "./...")
            self.assert_run(first, root, "first", ["test", "-p", "4", "-race", "./..."])
            second = start("second", "checkout-b", "warm", "test", "./...")
            self.assert_run(second, root, "second", ["test", "-p", "4", "./..."])
            third = start("third", "checkout-b", "cold", "build", "./cmd/acr")
            self.assertEqual(self.line(third), b"waiting\n")

            assert first.stdin is not None
            first.stdin.write(b"23\n")
            self.assertEqual(first.wait(timeout=5), 23)
            self.assert_run(third, root, "third", ["build", "-p", "4", "./cmd/acr"], cold=True)
            self.assertIsNone(second.poll())
            third.send_signal(signal.SIGTERM)
            self.assertEqual(third.wait(timeout=5), -signal.SIGTERM)

            fourth = start("fourth", "checkout-a", "warm", "test", "./...")
            self.assert_run(fourth, root, "fourth", ["test", "-p", "4", "./..."])
            assert fourth.stdin is not None
            fourth.stdin.write(b"0\n")
            self.assertEqual(fourth.wait(timeout=5), 0)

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
        expected_cache = root / name / "cache" if cold else root / "pool/go-build"
        self.assertEqual(json.loads(self.line(process)), [
            args, str(root / name / "tmp"), str(root / name / "tmp"), str(root / name / "scratch"),
            str(expected_cache),
        ])


if __name__ == "__main__":
    unittest.main()
