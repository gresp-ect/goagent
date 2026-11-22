#!/usr/bin/env python3
"""Summarize a Go Code experiment directory into a per-instance Markdown table.

It reads:
  <dir>/<arm>/traces/*.jsonl          (agent trajectories)
  <dir>/<arm>/eval-reports/*.json     (official harness final report)

Usage:
  python3 scripts/summarize_experiment.py --dir .gocode/experiments/verified-12
  python3 scripts/summarize_experiment.py --dir .gocode/experiments/verified-12 \
      --out .gocode/experiments/verified-12/sweep-summary.md

The script tolerates missing/partial arms so it can be used while a run is in
progress.
"""

import argparse
import glob
import json
import os
from collections import defaultdict


def load_jsonl(path):
    out = []
    with open(path, encoding="utf-8") as f:
        for line in f:
            line = line.strip()
            if line:
                out.append(json.loads(line))
    return out


def trace_metrics(path):
    events = load_jsonl(path)
    start = next((e for e in events if e.get("type") == "run_start"), {})
    end = next((e for e in reversed(events) if e.get("type") == "run_end"), {})
    sd = start.get("data", {})
    ed = end.get("data", {})
    usage = ed.get("usage", {})
    if not usage:
        for e in events:
            if e.get("type") == "llm_response":
                u = e.get("data", {}).get("usage", {})
                usage["input_tokens"] = usage.get("input_tokens", 0) + int(u.get("input_tokens", 0))
                usage["output_tokens"] = usage.get("output_tokens", 0) + int(u.get("output_tokens", 0))
    tool_calls = sum(1 for e in events if e.get("type") == "tool_call")
    edits = 0
    tests = 0
    last_edit_seq = 0
    last_test_seq = 0
    last_test_exit = None
    seq = 0
    for e in events:
        if e.get("type") != "tool_result":
            continue
        d = e.get("data", {})
        name = d.get("name")
        is_err = bool(d.get("is_error"))
        if name in ("edit_file", "apply_patch", "write_file") and not is_err:
            edits += 1
            seq += 1
            last_edit_seq = seq
        if name == "run_command" and d.get("is_test"):
            tests += 1
            seq += 1
            last_test_seq = seq
            last_test_exit = d.get("exit_code")
    verified = edits > 0 and last_test_seq > last_edit_seq and last_test_exit == 0
    return {
        "instance_id": sd.get("instance_id", ""),
        "policy": sd.get("policy", ""),
        "steps": int(ed.get("steps", 0)),
        "input_tokens": int(usage.get("input_tokens", 0)),
        "output_tokens": int(usage.get("output_tokens", 0)),
        "total_tokens": int(usage.get("input_tokens", 0)) + int(usage.get("output_tokens", 0)),
        "tool_calls": tool_calls,
        "tests": tests,
        "edits": edits,
        "submitted": bool(ed.get("submitted")),
        "stop_reason": ed.get("stop_reason", ""),
        "patch_bytes": int(ed.get("patch_bytes", 0)),
        "verified": verified,
        "duration_ms": int(ed.get("duration_ms", 0)),
    }


def load_eval(arm_dir):
    files = sorted(glob.glob(os.path.join(arm_dir, "eval-reports", "*.json")))
    for path in reversed(files):
        try:
            raw = json.load(open(path, encoding="utf-8"))
        except (OSError, json.JSONDecodeError):
            continue
        if "resolved_ids" in raw:
            return raw
    return None


def arm_rows(arm_dir):
    rows = {}
    for path in glob.glob(os.path.join(arm_dir, "traces", "*.jsonl")):
        m = trace_metrics(path)
        iid = m["instance_id"]
        if iid:
            rows[iid] = m
    ev = load_eval(arm_dir)
    if ev:
        resolved = set(ev.get("resolved_ids") or [])
        unresolved = set(ev.get("unresolved_ids") or [])
        empty = set(ev.get("empty_patch_ids") or [])
        completed = set(ev.get("completed_ids") or [])
        for iid, row in rows.items():
            if iid in resolved:
                row["resolved"] = True
            elif iid in empty:
                row["resolved"] = False
                row["eval_note"] = "empty patch"
            elif iid in unresolved or iid in completed:
                row["resolved"] = False
            else:
                row["resolved"] = None
    else:
        for row in rows.values():
            row["resolved"] = None
    return rows, ev


def fmt_int(n):
    return f"{n:,}"


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--dir", required=True)
    parser.add_argument("--out", default="")
    args = parser.parse_args()

    arms = {}
    evals = {}
    for arm in ("baseline", "optimized"):
        arm_dir = os.path.join(args.dir, arm)
        if not os.path.isdir(arm_dir):
            continue
        rows, ev = arm_rows(arm_dir)
        arms[arm] = rows
        evals[arm] = ev

    if not arms:
        raise SystemExit(f"no arm directories under {args.dir}")

    order = sorted({iid for rows in arms.values() for iid in rows})
    lines = ["# Experiment per-instance summary", ""]
    lines.append(f"Directory: `{args.dir}`")
    lines.append("")
    lines.append("| Instance | Arm | Steps | Input | Output | Total | Tools | Tests | Edits | Submitted | Verified | Official |")
    lines.append("|---|---|---:|---:|---:|---:|---:|---:|---:|---|---|---|")
    for iid in order:
        for arm in ("baseline", "optimized"):
            row = arms.get(arm, {}).get(iid)
            if not row:
                continue
            resolved = row.get("resolved")
            official = "yes" if resolved is True else "no" if resolved is False else "pending"
            note = row.get("eval_note")
            if note:
                official += f" ({note})"
            lines.append(
                f"| {iid} | {arm} | {row['steps']} | {fmt_int(row['input_tokens'])} | "
                f"{fmt_int(row['output_tokens'])} | {fmt_int(row['total_tokens'])} | {row['tool_calls']} | "
                f"{row['tests']} | {row['edits']} | {row['submitted']} | {row['verified']} | {official} |"
            )

    lines += ["", "## Aggregate", "", "| Arm | Runs | Mean steps | Mean tokens | Sum steps | Sum tokens | Resolved |", "|---|---:|---:|---:|---:|---:|---:|"]
    for arm in ("baseline", "optimized"):
        rows = list(arms.get(arm, {}).values())
        if not rows:
            continue
        n = len(rows)
        mean_steps = sum(r["steps"] for r in rows) / n
        mean_tokens = sum(r["total_tokens"] for r in rows) / n
        resolved = sum(1 for r in rows if r.get("resolved") is True)
        lines.append(
            f"| {arm} | {n} | {mean_steps:.1f} | {mean_tokens:.0f} | "
            f"{sum(r['steps'] for r in rows)} | {sum(r['total_tokens'] for r in rows)} | {resolved}/{n} |"
        )

    base = arms.get("baseline", {})
    opt = arms.get("optimized", {})
    common = sorted(set(base) & set(opt))
    if common:
        b_steps = sum(base[i]["steps"] for i in common)
        o_steps = sum(opt[i]["steps"] for i in common)
        b_tokens = sum(base[i]["total_tokens"] for i in common)
        o_tokens = sum(opt[i]["total_tokens"] for i in common)
        lines += ["", "## Baseline vs optimized (instances present in both)", ""]
        lines.append(f"- Instances: {len(common)}")
        lines.append(f"- Steps: {b_steps} → {o_steps} ({(b_steps - o_steps) / b_steps * 100:.1f}% reduction)" if b_steps else "- Steps: n/a")
        lines.append(f"- Tokens: {fmt_int(b_tokens)} → {fmt_int(o_tokens)} ({(b_tokens - o_tokens) / b_tokens * 100:.1f}% reduction)" if b_tokens else "- Tokens: n/a")
        b_res = sum(1 for i in common if base[i].get("resolved") is True)
        o_res = sum(1 for i in common if opt[i].get("resolved") is True)
        lines.append(f"- Official resolved: baseline {b_res}/{len(common)}, optimized {o_res}/{len(common)}")

    text = "\n".join(lines) + "\n"
    print(text)
    if args.out:
        os.makedirs(os.path.dirname(os.path.abspath(args.out)), exist_ok=True)
        with open(args.out, "w", encoding="utf-8") as f:
            f.write(text)
        print(f"report: {args.out}")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
