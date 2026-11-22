#!/usr/bin/env python3
"""Local approximation of SWE-bench evaluation (no Docker).

This is a fallback for environments where the official harness cannot run. It
applies the model patch and the dataset test patch to a checkout, then runs the
instance's FAIL_TO_PASS and PASS_TO_PASS tests with pytest. A pass means the
same test-level criterion the official harness uses; it does *not* reproduce
the harness's pinned image, dependency resolution or log parsing. Prefer
`goc eval` / `swebench.harness.run_evaluation` for reported results.

Usage:
    python3 scripts/eval_local.py \
      --dataset .gocode/swebench_verified_v5.jsonl \
      --instance pallets__flask-5014 \
      --predictions .gocode/experiments/flask-5014/optimized/predictions.jsonl \
      --repo /tmp/flask-eval \
      --python /tmp/flask-venv/bin/python \
      --report /tmp/flask-local-eval.json

The repository must be a clean checkout at the instance's base_commit. The
script applies patches in place; use a scratch copy.
"""

import argparse
import json
import os
import subprocess
import sys
import time


def load_instance(path: str, wanted: str) -> dict:
    with open(path, encoding="utf-8") as f:
        for line in f:
            row = json.loads(line)
            if row.get("instance_id") == wanted:
                return row
    raise SystemExit(f"instance {wanted} not found in {path}")


def load_prediction(path: str, wanted: str) -> dict:
    with open(path, encoding="utf-8") as f:
        for line in f:
            row = json.loads(line)
            if row.get("instance_id") == wanted:
                return row
    raise SystemExit(f"instance {wanted} not found in predictions {path}")


def as_list(value) -> list:
    if value is None:
        return []
    if isinstance(value, list):
        return value
    if isinstance(value, str):
        text = value.strip()
        if not text:
            return []
        try:
            parsed = json.loads(text)
            if isinstance(parsed, list):
                return parsed
        except json.JSONDecodeError:
            pass
        return [text]
    return []


def run(cmd, cwd, timeout=1800):
    started = time.time()
    proc = subprocess.run(
        cmd, cwd=cwd, text=True, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, timeout=timeout
    )
    return {
        "cmd": cmd,
        "exit_code": proc.returncode,
        "duration_sec": round(time.time() - started, 2),
        "output_tail": proc.stdout[-6000:],
    }


def git_apply(repo: str, patch: str, label: str) -> dict:
    if not patch.strip():
        return {"label": label, "applied": True, "detail": "empty patch"}
    path = os.path.join(repo, f".gocode-{label}.patch")
    with open(path, "w", encoding="utf-8") as f:
        f.write(patch)
    check = run(["git", "apply", "--check", path], repo, timeout=120)
    if check["exit_code"] != 0:
        return {"label": label, "applied": False, "detail": check}
    applied = run(["git", "apply", path], repo, timeout=120)
    return {"label": label, "applied": applied["exit_code"] == 0, "detail": applied}


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--dataset", required=True)
    parser.add_argument("--instance", required=True)
    parser.add_argument("--predictions", required=True)
    parser.add_argument("--repo", required=True)
    parser.add_argument("--python", default=sys.executable)
    parser.add_argument("--report", default="")
    parser.add_argument("--timeout", type=int, default=1800)
    parser.add_argument("--keep-test-patch", action="store_true")
    args = parser.parse_args()

    inst = load_instance(args.dataset, args.instance)
    pred = load_prediction(args.predictions, args.instance)
    fail_to_pass = as_list(inst.get("FAIL_TO_PASS"))
    pass_to_pass = as_list(inst.get("PASS_TO_PASS"))
    tests = list(dict.fromkeys(fail_to_pass + pass_to_pass))

    result = {
        "instance_id": args.instance,
        "model_name_or_path": pred.get("model_name_or_path", ""),
        "method": "local pytest approximation",
        "repo": os.path.abspath(args.repo),
        "fail_to_pass": fail_to_pass,
        "pass_to_pass_count": len(pass_to_pass),
        "patch_apply": None,
        "test_patch_apply": None,
        "test_run": None,
        "resolved": False,
    }

    if not os.path.isdir(args.repo):
        raise SystemExit(f"repo not found: {args.repo}")

    result["patch_apply"] = git_apply(args.repo, pred.get("model_patch", ""), "prediction")
    if not result["patch_apply"]["applied"]:
        result["error"] = "model patch did not apply"
    else:
        result["test_patch_apply"] = git_apply(args.repo, inst.get("test_patch", ""), "test")
        if not result["test_patch_apply"]["applied"]:
            result["error"] = "test patch did not apply"
        else:
            run_result = run([args.python, "-m", "pytest", "-q"] + tests, args.repo, timeout=args.timeout)
            result["test_run"] = run_result
            result["resolved"] = run_result["exit_code"] == 0
            if not args.keep_test_patch:
                run(["git", "apply", "-R", os.path.join(args.repo, ".gocode-test.patch")], args.repo, timeout=120)
            if os.path.exists(os.path.join(args.repo, ".gocode-prediction.patch")):
                run(["git", "apply", "-R", os.path.join(args.repo, ".gocode-prediction.patch")], args.repo, timeout=120)
            for name in (".gocode-prediction.patch", ".gocode-test.patch"):
                try:
                    os.remove(os.path.join(args.repo, name))
                except FileNotFoundError:
                    pass

    print(json.dumps({k: v for k, v in result.items() if k not in ("test_run", "patch_apply", "test_patch_apply")}, indent=2))
    if result["test_run"]:
        print("\n--- test output tail ---")
        print(result["test_run"]["output_tail"])

    if args.report:
        with open(args.report, "w", encoding="utf-8") as f:
            json.dump(result, f, indent=2)
        print(f"\nreport: {args.report}")
    return 0 if result["resolved"] else 1


if __name__ == "__main__":
    raise SystemExit(main())
