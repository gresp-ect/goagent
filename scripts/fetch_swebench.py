#!/usr/bin/env python3
"""Fetch a SWE-bench dataset split to JSONL without third-party packages.

This is the dependency-free alternative to export_swebench.py: it pages
through the Hugging Face datasets-server rows API instead of loading the
parquet files with `datasets`.

Usage:
    python scripts/fetch_swebench.py --out .gocode/swebench_verified.jsonl
    python scripts/fetch_swebench.py --dataset princeton-nlp/SWE-bench_Verified \
        --split test --page-size 100

The output is one JSON object per line, exactly what `goc swebench`
expects. The script verifies that every advertised row was received.
"""

import argparse
import json
import sys
import time
import urllib.error
import urllib.parse
import urllib.request

ROWS_API = "https://datasets-server.huggingface.co/rows"


def fetch_page(dataset: str, split: str, offset: int, length: int, retries: int = 4) -> dict:
    query = urllib.parse.urlencode(
        {"dataset": dataset, "config": "default", "split": split, "offset": offset, "length": length}
    )
    url = f"{ROWS_API}?{query}"
    last_error = None
    for attempt in range(retries):
        try:
            with urllib.request.urlopen(url, timeout=60) as resp:
                return json.load(resp)
        except (urllib.error.URLError, TimeoutError, json.JSONDecodeError) as exc:
            last_error = exc
            time.sleep(1.5 * (attempt + 1))
    raise SystemExit(f"error: {url}: {last_error}")


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--dataset", default="princeton-nlp/SWE-bench_Verified")
    parser.add_argument("--split", default="test")
    parser.add_argument("--out", default=".gocode/swebench_verified.jsonl")
    parser.add_argument("--page-size", type=int, default=100)
    args = parser.parse_args()

    first = fetch_page(args.dataset, args.split, 0, min(args.page_size, 100))
    total = int(first.get("num_rows_total", 0))
    if total <= 0:
        raise SystemExit("error: dataset server reported no rows")

    rows = []
    seen = set()
    offset = 0
    while offset < total:
        page = first if offset == 0 else fetch_page(args.dataset, args.split, offset, args.page_size)
        batch = page.get("rows", [])
        if not batch:
            break
        for item in batch:
            row = item.get("row", item)
            key = row.get("instance_id")
            if key is not None:
                if key in seen:
                    continue
                seen.add(key)
            rows.append(row)
        offset += len(batch)
        print(f"\rfetched {len(rows)}/{total}", end="", file=sys.stderr, flush=True)

    if len(rows) != total:
        print(
            f"\nwarning: received {len(rows)} rows, dataset reports {total}",
            file=sys.stderr,
        )

    with open(args.out, "w", encoding="utf-8") as f:
        for row in rows:
            f.write(json.dumps(row, ensure_ascii=False) + "\n")
    print(f"\nwrote {len(rows)} instance(s) to {args.out}")
    return 0 if rows else 1


if __name__ == "__main__":
    raise SystemExit(main())
