"""Replay the synthetic month-end case against a fresh FareWeave ledger."""

import json
import sys
from pathlib import Path
from urllib.request import Request, urlopen


def main():
    base = sys.argv[1].rstrip("/") if len(sys.argv) > 1 else "http://127.0.0.1:8080"
    steps = json.loads(Path(__file__).with_name("month-end.json").read_text(encoding="utf-8"))
    for step in steps:
        path = step["path"]
        body = json.dumps(step["body"]).encode("utf-8") if "body" in step else None
        request = Request(
            base + path, data=body, method=step["method"],
            headers={"Content-Type": "application/json"},
        )
        with urlopen(request, timeout=5) as response:
            payload = response.read()
            print(step["method"], path, response.status)
            if payload:
                print(json.dumps(json.loads(payload), indent=2))


if __name__ == "__main__":
    main()
