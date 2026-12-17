#!/usr/bin/env python3
"""Consolidate one paired migration, dump and event-sync campaign."""
import argparse
import json
from pathlib import Path

from benchmark import check_observations


def cli_parity(config):
    samples = config["observations"]
    check_observations(samples, "bytes")
    if config["source_before"] != config["source_after"] or not all(s["independently_verified"] for s in samples):
        raise ValueError("source changed or missing artifact verification")
    return dict(observations=len(samples), artifact_sha256=samples[0]["artifact_sha256"],
                final_root=samples[0]["final_root"], source_sha256=config["source_before"]["sha256"],
                event_json_sha256=config["event_json_sha256"], independently_verified=True)


def restored_results(directory, cli):
    """Check the operator run against the timed CLI builds and omit local paths."""
    run = json.loads((directory / "results.json").read_text())
    if not run.get("source_unchanged") or not run.get("fixtures_unchanged"):
        raise ValueError("missing restored input verification")
    for cfg in cli["configurations"].values():
        binaries = dict(baseline=cfg["binary_sha256"]["baseline"], current=cfg["binary_sha256"]["current-memory"],
                        verifier=cfg["verifier_sha256"]["current-memory"])
        if run["binaries"] != binaries:
            raise ValueError("different restored benchmark builds")
    samples = run["samples"]
    expected = {(p, name) for p in range(run["pairs"]) for name in run["variants"]}
    if not samples or len(samples) != len(expected) or {(s["pair"], s["implementation"]) for s in samples} != expected:
        raise ValueError("incomplete restored sample pairs")
    artifact = samples[0]["artifact"]
    for sample in samples:
        if not sample["independently_verified"] or sample["artifact"] != artifact:
            raise ValueError("restored artifact mismatch")
        # The variants table retains the resource budgets for every invocation.
        del sample["command"]
    del run["platform"]
    if run["go_version"].split()[2] != cli["go_version"]:
        raise ValueError("different restored toolchain")
    run["go_version"] = cli["go_version"]
    return run


def consolidate(migration_dump, event_sync, out, restored=None):
    cli = json.loads((migration_dump / "paired.json").read_text())
    sync = json.loads((event_sync / "paired.json").read_text())
    for key in ("baseline_ref", "baseline_identity"):
        if cli[key] != sync[key]:
            raise ValueError(f"inconsistent {key}")
    if cli["go_version"] != sync["environment"]["go_version"] or not (
            sync["source_sha256"].items() <= cli["source_sha256"].items()):
        raise ValueError("different toolchains or source trees")
    # Short sync timings need more repetitions than the full state fixtures.
    # Verify each schedule independently when consolidating the same builds.
    for run in [sync] + ([sync["catchup"]] if "catchup" in sync else []):
        expected = {(density, pair, variant) for density in ("empty", "sparse", "dense")
                    for pair in range(run["pairs"]) for variant in ("baseline", "current")}
        actual = [(s["density"], s["pair"], s["variant"]) for s in run["samples"]]
        if not expected or len(actual) != len(expected) or set(actual) != expected:
            raise ValueError("incomplete sync sample pairs")
    paired = dict(migration_dump=cli, event_sync=sync)
    parity = dict(migration_dump={name: cli_parity(cfg) for name, cfg in cli["configurations"].items()},
                  overlay_retain=json.loads((migration_dump / "parity.json").read_text()),
                  event_sync=json.loads((event_sync / "parity.json").read_text()))
    if restored is not None:
        run = restored_results(restored, cli)
        paired["restored"] = run
        parity["restored"] = dict(samples=len(run["samples"]), artifact=run["samples"][0]["artifact"],
                                  independently_verified=True, source_unchanged=True, fixtures_unchanged=True)
    allocations = "".join((folder / "allocations.txt").read_text() for folder in (migration_dump, event_sync))
    out.mkdir(parents=True, exist_ok=True)
    (out / "paired.json").write_text(json.dumps(paired, indent=2) + "\n")
    (out / "parity.json").write_text(json.dumps(parity, indent=2) + "\n")
    (out / "allocations.txt").write_text(allocations)


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--migration-dump", type=Path, required=True)
    parser.add_argument("--event-sync", type=Path, required=True)
    parser.add_argument("--restored", type=Path, help="completed benchmark_mainnet.py results for the same builds")
    parser.add_argument("--out", type=Path, required=True)
    args = parser.parse_args()
    consolidate(args.migration_dump, args.event_sync, args.out, args.restored)
