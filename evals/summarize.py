#!/usr/bin/env python3
"""Summarize a claude plugin eval result: per-case pass rates and failing graders.

usage: python3 evals/summarize.py [evals/results/<timestamp>/aggregate-result.json]
With no argument it reads the newest result under evals/results/.
"""
import glob
import json
import os
import sys


def newest():
    here = os.path.dirname(os.path.abspath(__file__))
    files = sorted(glob.glob(os.path.join(here, "results", "*", "aggregate-result.json")))
    if not files:
        sys.exit("no results under evals/results/")
    return files[-1]


def arm_stats(runs):
    n = len(runs)
    if n == 0:
        return None
    clean = sum(1 for r in runs if r.get("graders") and all(g["passed"] for g in r["graders"] if g.get("scored", True)) and not r.get("error"))
    score = sum(r.get("score", 0) for r in runs) / n
    fails = {}
    for r in runs:
        for g in r.get("graders", []):
            if g.get("scored", True) and not g["passed"]:
                fails[g["name"]] = fails.get(g["name"], 0) + 1
        if r.get("error"):
            fails["run error: " + str(r["error"])[:60]] = fails.get("run error: " + str(r["error"])[:60], 0) + 1
    return n, clean, score, fails


def main():
    path = sys.argv[1] if len(sys.argv) > 1 else newest()
    d = json.load(open(path))
    print("result: %s" % path)
    print("claude %s, %.0fs, $%.2f%s" % (d.get("claudeVersion"), d.get("durationSeconds", 0), d.get("costUsd", 0),
                                         ", PARTIAL" if d.get("partial") else ""))
    print()
    print("%-26s %-11s %-7s %-11s %s" % ("case", "runs passed", "score", "w/out score", "failing graders (count)"))
    tot_n = tot_clean = 0
    for c in d["cases"]:
        w = arm_stats(c["arms"].get("with", []))
        wo = arm_stats(c["arms"].get("without", []))
        if not w:
            continue
        n, clean, score, fails = w
        tot_n += n
        tot_clean += clean
        fl = ", ".join("%s (%d)" % kv for kv in sorted(fails.items(), key=lambda kv: -kv[1])) or "-"
        print("%-26s %-11s %-7.2f %-11s %s" % (c["name"], "%d/%d" % (clean, n), score, "%.2f" % wo[2] if wo else "-", fl))
    print()
    print("runs with every scored grader passing: %d/%d" % (tot_clean, tot_n))


if __name__ == "__main__":
    main()
