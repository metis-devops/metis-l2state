"""Fail-closed acceptance for byte-identical and cross-encoding comparisons."""
import copy
import itertools
import json
from pathlib import Path
import tempfile
import unittest
from benchmark import benchmark_output, check_observations, sample_order, validate_allocation_sample
from benchmark_report import consolidate, restored_results
from benchmark_suite import reader_args, workloads


class ComparisonTests(unittest.TestCase):
    def setUp(self):
        self.items = [dict(final_root="root", summary={"FinalStateRoot": "root", "Counts": 1},
                           implementation=name, artifact_sha256=digest)
                      for name, digest in [("baseline", "old"), ("current", "new"), ("current", "new")]]

    def test_explicit_encoding_change(self):
        check_observations(self.items, "summary")
        with self.assertRaises(RuntimeError):
            check_observations(self.items, "bytes")

    def test_nondeterministic_encoding(self):
        self.items[-1]["artifact_sha256"] = "different"
        with self.assertRaises(RuntimeError):
            check_observations(self.items, "summary")

    def test_full_summary_and_root_required(self):
        for field in ["summary", "final_root"]:
            items = copy.deepcopy(self.items)
            items[-1][field] = {"FinalStateRoot": "root", "Counts": 2} if field == "summary" else "wrong"
            with self.assertRaises(RuntimeError):
                check_observations(items, "summary")

    def test_cache_modes_share_encoding(self):
        self.items[1]["implementation"] = "current-memory"
        self.items[2]["implementation"] = "current-none"
        for item in self.items[1:]:
            item["encoding"] = "current"
        check_observations(self.items, "summary")
        self.items[2]["artifact_sha256"] = "different-cache-output"
        with self.assertRaises(RuntimeError):
            check_observations(self.items, "summary")

    def test_default_bytes_match(self):
        for item in self.items:
            item["artifact_sha256"] = "same"
        check_observations(self.items, "bytes")


class ScheduleTests(unittest.TestCase):
    def test_fourth_variant_preserves_all_orders_and_balances_positions(self):
        primary = ("current-memory", "current-none", "baseline")
        for control in ("uncapped", "baseline-alternate"):
            programs = (*primary, control)
            orders = [sample_order(programs, pair) for pair in range(6)]
            for pair, expected in enumerate(itertools.permutations(primary)):
                self.assertEqual(sample_order(primary, pair), expected)
                self.assertEqual(tuple(name for name in orders[pair] if name != control), expected)
                self.assertCountEqual(orders[pair], programs)
            for name in primary:
                self.assertEqual(sum(o.index(control) < o.index(name) for o in orders), 3)
            for column in zip(*orders):
                self.assertEqual(column.count(control), column.count("baseline"))
                self.assertEqual({column.count(name) for name in programs}, {1, 2})

    def test_optional_control_only_for_matching_reader_settings(self):
        control = Path("control")
        names = [name for name, *_ in workloads()]
        matched = [name for name in names if "--uncapped-binary" in reader_args(name, control)]
        self.assertEqual(len(matched), 31)
        self.assertEqual(sum(name.startswith("dump-") for name in matched), 13)
        self.assertEqual(len(names) * 6 * 3 + len(matched) * 6, 816)
        for name in names:
            flags = reader_args(name, None)
            if name in matched:
                self.assertEqual(flags, [])
                self.assertEqual(reader_args(name, control), ["--uncapped-binary", str(control.resolve())])
            else:
                self.assertEqual(reader_args(name, control), flags)
                self.assertIn("--current-arg=--readers=4", flags)
                self.assertIn("--current-arg=--handles=0", flags)
                self.assertEqual("--current-arg=--block-cache=false" in flags, name.endswith("-pinned"))


class AllocationTests(unittest.TestCase):
    def test_requires_requested_benchmark(self):
        raw = "BenchmarkDump-16 1 123 ns/op 456 B/op 7 allocs/op\nPASS\n"
        validate_allocation_sample(raw, "BenchmarkDump")
        for bad in ["PASS\n", raw.replace("BenchmarkDump", "BenchmarkMigrate"), raw + raw, raw.replace("PASS", "FAIL")]:
            with self.assertRaises(RuntimeError):
                validate_allocation_sample(bad, "BenchmarkDump")


class ReportTests(unittest.TestCase):
    def test_restored_run_must_match_cli_builds_and_verified_outputs(self):
        cfg = dict(binary_sha256={"baseline": "old", "current-memory": "new"},
                   verifier_sha256={"current-memory": "verifier"})
        cli = dict(configurations={"workload": cfg}, go_version="go1")
        samples = [dict(pair=p, implementation=v, command=["private"], artifact={"sha256": "same"},
                        independently_verified=True) for p in range(2) for v in ("baseline", "current")]
        run = dict(pairs=2, variants=["baseline", "current"], source_unchanged=True, fixtures_unchanged=True,
                   binaries=dict(baseline="old", current="new", verifier="verifier"), platform="private",
                   samples=samples, go_version="go version go1 local")
        with tempfile.TemporaryDirectory() as folder:
            root = Path(folder)

            def report():
                (root / "results.json").write_text(json.dumps(run))
                return restored_results(root, cli)

            self.assertNotIn("private", json.dumps(report()))
            run["binaries"]["current"] = "other"
            with self.assertRaisesRegex(ValueError, "builds"):
                report()
            run["binaries"]["current"] = "new"
            samples[-1]["artifact"]["sha256"] = "different"
            with self.assertRaisesRegex(ValueError, "artifact"):
                report()
            samples.pop()
            with self.assertRaisesRegex(ValueError, "pairs"):
                report()

    def test_remove_machine_details_keep_both_samples_and_verification(self):
        header = "goos: os\ngoarch: arch\npkg: example/pkg\ncpu: hardware\n"
        samples = ("BenchmarkMigrate-16 1 100 ns/op 20 B/op 4 allocs/op\n"
                   "BenchmarkSyncBoundary/dense-16 1 99999 ns/op 11 headers/op\n"
                   "--- BENCH: BenchmarkSyncBoundary/dense-16\n    CHECKPOINT sha256=abc\nPASS\n")
        self.assertEqual(benchmark_output(header + samples), "pkg: example/pkg\n" + samples.replace("-16", ""))

    def test_consolidate_one_campaign(self):
        with tempfile.TemporaryDirectory() as folder:
            cli, sync, out = [Path(folder) / name for name in ("cli", "sync", "out")]
            identity = dict(baseline_ref="ref", baseline_identity=None, pairs=1, source_sha256={"go.mod": "hash"})
            for path in (cli, sync):
                path.mkdir()
                (path / "allocations.txt").write_text(path.name + "\n")
                (path / "parity.json").write_text(json.dumps({"verified": path.name}))
            sample = dict(independently_verified=True, final_root="root", artifact_sha256="output")
            config = dict(source_before={"sha256": "source"}, source_after={"sha256": "source"},
                          event_json_sha256="events", observations=[sample])
            (cli / "paired.json").write_text(json.dumps(dict(identity, go_version="go1", configurations={"case": config})))
            def sync_run(n):
                return dict(pairs=n, samples=[dict(density=d, pair=p, variant=v, checkpoint_sha256="checkpoint")
                                              for d in ("empty", "sparse", "dense") for p in range(n)
                                              for v in ("baseline", "current")])

            event = dict(identity, environment={"go_version": "go1"}, catchup=sync_run(1))
            event.update(sync_run(2))
            (sync / "paired.json").write_text(json.dumps(event))
            consolidate(cli, sync, out)
            self.assertEqual((out / "allocations.txt").read_text(), "cli\nsync\n")
            self.assertEqual(json.loads((out / "paired.json").read_text())["event_sync"], event)
            parity = json.loads((out / "parity.json").read_text())
            self.assertEqual(parity["migration_dump"]["case"]["artifact_sha256"], "output")
            self.assertEqual(parity["overlay_retain"]["verified"], "cli")
            self.assertEqual(parity["event_sync"]["verified"], "sync")
            event["catchup"]["samples"].pop()
            (sync / "paired.json").write_text(json.dumps(event))
            with self.assertRaisesRegex(ValueError, "incomplete sync"):
                consolidate(cli, sync, out)
            event["baseline_ref"] = "different"
            (sync / "paired.json").write_text(json.dumps(event))
            with self.assertRaisesRegex(ValueError, "baseline_ref"):
                consolidate(cli, sync, out)


if __name__ == "__main__":
    unittest.main()
