#!/usr/bin/env python3
"""Run the webhook server and dashboard, restarting each when its source changes."""

import argparse
import signal
import subprocess
import sys
import time
from pathlib import Path

ROOT = Path(__file__).resolve().parent.parent
BINARY = ROOT / "bin" / "webhook-server"


def snapshot(patterns):
    return {p: p.stat().st_mtime_ns for pattern in patterns for p in ROOT.glob(pattern) if p.is_file()}


def stop(proc):
    if proc and proc.poll() is None:
        proc.terminate()
        try:
            proc.wait(timeout=5)
        except subprocess.TimeoutExpired:
            proc.kill()
            proc.wait()


class Service:
    def __init__(self, name, patterns, command, build=None):
        self.name, self.patterns, self.command, self.build = name, patterns, command, build
        self.proc = None
        self.seen = None

    def refresh(self):
        current = snapshot(self.patterns)
        if current == self.seen:
            return
        first = self.seen is None
        self.seen = current
        print(f"[dev] {'starting' if first else 'change detected, restarting'} {self.name}", flush=True)
        # Build before stopping, so a compile error leaves the old server running.
        if self.build and subprocess.run(self.build, cwd=ROOT).returncode != 0:
            print(f"[dev] {self.name} did not build. Fix the error and save again.", flush=True)
            return
        stop(self.proc)
        self.proc = subprocess.Popen(self.command, cwd=ROOT)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--webhook-port", type=int, default=8080)
    parser.add_argument("--dashboard-port", type=int, default=8081)
    args = parser.parse_args()

    services = [
        Service(
            "webhook server",
            ["cmd/webhook-server/*.go", "internal/**/*.go", "go.mod"],
            [str(BINARY), "--port", str(args.webhook_port)],
            build=["go", "build", "-o", str(BINARY), "./cmd/webhook-server"],
        ),
        # index.html is read on every request, so it only needs a browser refresh.
        Service(
            "dashboard",
            ["cmd/dashboard/*.py"],
            [sys.executable, "cmd/dashboard/server.py", "--port", str(args.dashboard_port)],
        ),
    ]

    signal.signal(signal.SIGTERM, lambda *_: sys.exit(0))
    try:
        while True:
            for service in services:
                service.refresh()
            time.sleep(1)
    except KeyboardInterrupt:
        print("\n[dev] stopping")
    finally:
        for service in services:
            stop(service.proc)


if __name__ == "__main__":
    main()
