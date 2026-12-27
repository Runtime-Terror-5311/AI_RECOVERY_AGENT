#!/usr/bin/env python3
"""Compare the agent with blind retrying over many random batches."""

import json
import statistics
import subprocess
import tempfile
from pathlib import Path

ROOT = Path(__file__).resolve().parent.parent
RUNS = 30
COMMANDS = ["datagen", "ingest", "classifier", "decision", "executor", "drain", "batch-eval"]


def main():
    with tempfile.TemporaryDirectory() as tmp:
        tmp = Path(tmp)
        for name in COMMANDS:
            subprocess.run(["go", "build", "-o", str(tmp / name), f"./cmd/{name}"], cwd=ROOT, check=True)

        results = []
        for seed in range(1, RUNS + 1):
            d = tmp / str(seed)
            d.mkdir()

            def run(name, **flags):
                args = [f"--{k.replace('_', '-')}={v}" for k, v in flags.items()]
                subprocess.run([str(tmp / name), *args], cwd=ROOT, check=True, capture_output=True)

            events, truth, audit, state = d / "events.json", d / "truth.json", d / "audit.jsonl", d / "state.json"
            norm, cls, dec, act, report = (d / f"{n}.json" for n in ("norm", "cls", "dec", "act", "report"))

            run("datagen", count=100, noise_rate=0.15, seed=seed, out_events=events, out_ground_truth=truth)
            run("ingest", input=events, output=norm, audit_log=audit, state_file=state, simulate_traffic="true")
            run("classifier", input=norm, output=cls, model="ml", abstain_threshold=0.45, audit_log=audit)
            run("decision", input=cls, raw_events=events, output=dec, audit_log=audit, state_file=state)
            run("executor", input=dec, raw_events=events, output=act, audit_log=audit, state_file=state, seed=seed, ground_truth=truth)
            def score():
                run("batch-eval", ground_truth=truth, actions=act, decisions=dec, classifications=cls,
                    raw_events=events, out_report=report)
                return json.loads(report.read_text())["policy_benchmarks"]

            held = score()  # the paused merchant never recovers
            run("drain", raw_events=events, classifications=cls, decisions=dec, actions=act, ground_truth=truth,
                audit_log=audit, out=d / "queue.json", seed=seed + 1000)
            released = score()  # it recovers, and the queue is retried
            results.append({
                "naive": held[1]["net_recovered"], "naive_wasted": held[1]["false_retries"],
                "held": held[-1]["net_recovered"], "released": released[-1]["net_recovered"],
                "agent_wasted": released[-1]["false_retries"],
            })

    mean = {k: statistics.mean(r[k] for r in results) for k in results[0]}
    scenarios = []
    for name, share in (("Merchant never recovers", 0), ("Recovers half the time", 0.5), ("Merchant always recovers", 1)):
        agent = mean["held"] + share * (mean["released"] - mean["held"])
        scenarios.append({"name": name, "agent": agent})
    summary = {
        "runs": RUNS,
        "naive": mean["naive"],
        "scenarios": scenarios,
        "agent_wins_when_recovered": sum(r["released"] > r["naive"] for r in results),
        "mean_agent_wasted": mean["agent_wasted"],
        "mean_naive_wasted": mean["naive_wasted"],
    }
    (ROOT / "data" / "multi-run.json").write_text(json.dumps(summary, indent=2))
    print(json.dumps(summary, indent=2))


if __name__ == "__main__":
    main()
