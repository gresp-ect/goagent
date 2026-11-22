#!/usr/bin/env python3
"""Export a SWE-bench dataset split to JSONL for Go Code.

Usage:
    python scripts/export_swebench.py --out .gocode/swebench_verified.jsonl
    python scripts/export_swebench.py --dataset princeton-nlp/SWE-bench_Verified --split test

Requires the `datasets` package (pip install datasets). The parquet files from
the Hugging Face dataset server are not read directly by Go Code; this script
normalizes them to one JSON object per line.
"""

import argparse
import json
import sys


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument(
        "--dataset",
        default="princeton-nlp/SWE-bench_Verified",
        help="Hugging Face dataset name",
    )
    parser.add_argument("--split", default="test", help="dataset split")
    parser.add_argument(
        "--out",
        default=".gocode/swebench_verified.jsonl",
        help="output JSONL path",
    )
    args = parser.parse_args()

    try:
        from datasets import load_dataset
    except ImportError:
        print("error: install the datasets package: pip install datasets", file=sys.stderr)
        return 2

    ds = load_dataset(args.dataset, split=args.split)
    count = 0
    with open(args.out, "w", encoding="utf-8") as f:
        for row in ds:
            # Convert non-JSON-native values (e.g. timestamps) to strings.
            record = json.loads(json.dumps(row, default=str))
            f.write(json.dumps(record, ensure_ascii=False) + "\n")
            count += 1
    print(f"wrote {count} instance(s) to {args.out}")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
