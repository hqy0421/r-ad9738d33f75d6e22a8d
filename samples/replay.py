"""Replay a recorded FareWeave scenario against a running server.

Usage:
    python3 samples/replay.py [base_url] [sample_file]

Defaults to http://127.0.0.1:8080 and samples/month-end.json. A sample step
may carry "expect": <status>; when present the replay verifies that status.
Steps without an explicit expectation must return a 2xx status.
"""

import json
import sys
from pathlib import Path
from urllib.error import HTTPError
from urllib.request import Request, urlopen


def run_step(base, step):
    path = step["path"]
    body = json.dumps(step["body"]).encode("utf-8") if "body" in step else None
    request = Request(
        base + path, data=body, method=step["method"],
        headers={"Content-Type": "application/json"},
    )
    try:
        with urlopen(request, timeout=5) as response:
            return response.status, response.read()
    except HTTPError as exc:
        return exc.code, exc.read()


def main():
    base = sys.argv[1].rstrip("/") if len(sys.argv) > 1 else "http://127.0.0.1:8080"
    sample_name = sys.argv[2] if len(sys.argv) > 2 else "month-end.json"
    sample_path = Path(sample_name)
    if not sample_path.is_absolute() and not sample_path.exists():
        sample_path = Path(__file__).with_name(sample_name)
    steps = json.loads(sample_path.read_text(encoding="utf-8"))

    failures = []
    for index, step in enumerate(steps, start=1):
        status, payload = run_step(base, step)
        expected = step.get("expect")
        if expected is None:
            ok = 200 <= status < 300
            expected_desc = "2xx"
        else:
            ok = status == expected
            expected_desc = str(expected)
        mark = "OK  " if ok else "FAIL"
        print(f"[{mark}] {index:02d} {step['method']} {step['path']} -> {status} "
              f"(expected {expected_desc})")
        if payload:
            try:
                print(json.dumps(json.loads(payload), indent=2))
            except json.JSONDecodeError:
                print(payload.decode("utf-8", "replace"))
        if not ok:
            failures.append((index, step["method"], step["path"], status, expected))

    if failures:
        print(f"\n{len(failures)} step(s) failed:")
        for index, method, path, status, expected in failures:
            print(f"  step {index}: {method} {path} got {status} expected {expected}")
        sys.exit(1)
    print(f"\nAll {len(steps)} steps matched their expected status.")


if __name__ == "__main__":
    main()
