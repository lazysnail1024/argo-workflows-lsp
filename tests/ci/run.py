#!/usr/bin/env python3
"""CI orchestration for the existing real-process E2E consumers (stdlib only)."""

import argparse
import hashlib
import json
import os
from pathlib import Path
import platform
import re
import runpy
import signal
import shutil
import statistics
import subprocess
import sys
import tempfile
import time
import traceback

ROOT = Path(__file__).resolve().parents[2]
E2E = ROOT / "tests/e2e"

# Explicit selection is intentional: several historical scripts require a
# synthetic binary, a second product, or a constrained Linux cgroup.
NATIVE = (
    "wf1", "wf-multi-version", "wf3-lsp", "wf5-edits", "wf-delivery",
    "wf-remediation-semantics", "wf-remediation-lifecycle",
    "wf-remediation-rename", "wf-remediation-targets",
    "wf-default-target-provenance", "wf-schema-queries",
    "wf-schema-query-targets", "wf-domain-queries", "wf-definition-recovery", "wf-quickfixes",
    "wf-local-rename", "wf-bounded-scalars", "wf-bounded-completion",
    "wf-toolkit-budget", "wf-remediation-helm-boundary",
    "wf-helm-navigation", "wf-helm-identity",
    "wf-reaudit-rename", "wf-reaudit-actions", "wf-reaudit-queries",
    "wf-reaudit-reconciliation", "wf-report-deadline",
    "wf-diagnostic-ownership", "wf-diagnostic-deadline",
    "wf-index-boundaries", "wf-mixed-parent-index", "wf-persistent-workspace",
    "wf-persistent-slowio",
    "wf-shared-yaml-projection", "wf-responsive-editing",
    "wf-resource-rename", "wf-catalog-queries", "wf-symbol-query-budget", "wf-equivalence",
    "wf-analysis-status", "wf-reference-candidates",
    "wf-compatibility",
)
EXTENDED = (
    "wf2-targets", "wf3-yaml", "wf4-external-lsp",
    "wf-audit-gaps", "wf-lifecycle", "wf-lifecycle-gaps",
    "wf-shutdown-active", "wf-bounded-config", "wf-bounded-input-files",
    "wf-bounded-scope-identity", "wf-bounded-schema-lifetime",
    "wf-bounded-external-counts", "wf-bounded-baseline",
    "wf-argument-supply", "wf-inheritance-family",
    "wf-inheritance-family-boundaries", "wf-aggregate-family",
    "wf-aggregate-transitions", "wf-dag-dependency-family",
    "wf-dag-dependency-boundaries", "wf-call-queries",
    "wf-inheritance-calls", "wf-inherited-workflow-parameters",
    "wf-domain-boundaries", "wf-domain-repair",
    "wf-domain-role-cardinality", "wf-domain-role-resources",
    "wf-domain-inexact-cardinality", "wf-domain-overlap",
    "wf-domain-ambiguous-references", "wf-domain-completion-context",
    "wf-domain-external-completion", "wf-domain-external-outputs",
    "wf-domain-external-references", "wf-external-candidates",
    "wf-semantic-origins", "wf-semantic-external-origins",
    "wf-semantic-external-arguments", "wf-semantic-shared-edits",
    "wf-projected-reference-diagnostics", "wf-projected-query-context",
    "wf-projected-lexical-bindings", "wf-query-fact-handoff",
    "wf-query-marker-collision", "wf-scope-glob-boundaries",
    "wf-preflight-budget", "wf-expr-error-text", "wf-schema-query-sibling",
    "wf-remediation-matrix", "wf-remediation-graph",
    "wf2-assets", "wf5-official", "wf5-render", "wf-remediation-render",
     "wf-reaudit-query-io", "wf-render-discovery", "wf-render-cancel", "wf-render-profiles",
)
AGGREGATED = {
    "wf-argument-supply": "case", "wf-inheritance-family": "version",
    "wf-inheritance-family-boundaries": "case", "wf-aggregate-family": "version",
    "wf-dag-dependency-family": "version", "wf-dag-dependency-boundaries": "case",
}
AGGREGATED_CASES = {
    "wf-argument-supply": ["path-without-literal", "path-literal-control", "configmap-supply-control"],
    "wf-inheritance-family-boundaries": [
        "admission", "forwarding", "template-empty", "default-clearing", "public-globals",
        "exit-context", "visited-bodies", "forms-34", "forms-35", "absent-marker",
        "base-winning-empty-3.2.3", "base-winning-override-3.2.3",
        "base-winning-empty-3.2.4", "base-winning-override-3.2.4",
        "base-winning-empty-3.6.0", "base-winning-override-3.6.0", "independent-errors",
    ],
    "wf-dag-dependency-boundaries": [
        "omitted-before", "omitted-after", "skipped-rename", "AnySucceeded-then-bare",
        "bare-then-AnySucceeded", "AllFailed-then-bare", "bare-then-AllFailed",
        "two-items-results-one-error", "loop-two-occurrences", "two-forbidden-fields",
        "duplicate-loop-second", "duplicate-loop-first", "projected-loop", "alias-depends-no-token",
    ],
}
AGGREGATED_VERSION_COUNTS = {"wf-inheritance-family": 44, "wf-aggregate-family": 28,
                             "wf-dag-dependency-family": 28}
MULTI_VERSION_SHARDS = 4


def save(path, value):
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(json.dumps(value, indent=2, sort_keys=True) + "\n", encoding="utf-8")


def sha(path):
    with path.open("rb") as stream:
        return hashlib.file_digest(stream, "sha256").hexdigest()


def host_platform():
    system = {"Linux": "linux", "Darwin": "darwin", "Windows": "windows"}[platform.system()]
    arch = {"x86_64": "amd64", "AMD64": "amd64", "aarch64": "arm64", "arm64": "arm64"}[platform.machine()]
    return system + "/" + arch


def terminate(process):
    if os.name == "nt":
        subprocess.run(["taskkill", "/PID", str(process.pid), "/T", "/F"],
                       capture_output=True, timeout=20, check=False)
    else:
        try:
            os.killpg(process.pid, signal.SIGKILL)
        except ProcessLookupError:
            pass
    if process.poll() is None:
        process.kill()
    process.wait(timeout=20)


def command(argv, evidence, *, timeout=300, env=None, cwd=ROOT):
    """Retain raw output even on timeout; a timeout is always a failed command."""
    evidence.mkdir(parents=True, exist_ok=True)
    argv = [str(x) for x in argv]
    from control import identity
    record = {"executionIdentity": identity(), "command": argv, "cwd": str(cwd), "timeoutSeconds": timeout,
              "started": False, "timedOut": False, "exitCode": None, "pass": False}
    save(evidence / "command.json", record)
    started = time.monotonic()
    with (evidence / "stdout.log").open("wb") as stdout, (evidence / "stderr.log").open("wb") as stderr:
        try:
            options = {"start_new_session": True} if os.name != "nt" else {}
            process = subprocess.Popen(argv, cwd=cwd, env=env, stdout=stdout, stderr=stderr, **options)
            record["started"] = True
            try:
                record["exitCode"] = process.wait(timeout=timeout)
            except subprocess.TimeoutExpired:
                record["timedOut"] = True
                terminate(process)
                record["exitCode"] = process.returncode
        except (OSError, subprocess.SubprocessError):
            record["error"] = traceback.format_exc()
    record["stdoutSha256"] = sha(evidence / "stdout.log")
    record["stderrSha256"] = sha(evidence / "stderr.log")
    record["seconds"] = round(time.monotonic() - started, 3)
    record["pass"] = record["started"] and not record["timedOut"] and record["exitCode"] == 0
    save(evidence / "command.json", record)
    print(f'{"PASS" if record["pass"] else "FAIL"} {evidence.name} ({record["seconds"]:.2f}s)', flush=True)
    if not record["pass"]:
        for name in ("stdout.log", "stderr.log"):
            print((evidence / name).read_text(encoding="utf-8", errors="replace")[-6000:], flush=True)
    return record


def checked(argv, evidence, **kwargs):
    record = command(argv, evidence, **kwargs)
    if not record["pass"]:
        raise RuntimeError(f"command failed; see {evidence}")
    return (evidence / "stdout.log").read_text(encoding="utf-8")


def validate_results(path, *, pass_key="pass", assertion_key="assertions", require_assertions=True):
    """Never accept exit zero, missing evidence, empty rows, or truthy strings."""
    rows = json.loads(path.read_text(encoding="utf-8"))
    if isinstance(rows, dict):
        rows = [rows]
    if not isinstance(rows, list) or not rows:
        raise ValueError("expected nonempty semantic results")
    identities = set()
    for row in rows:
        if not isinstance(row, dict) or row.get(pass_key) is not True:
            raise ValueError(f"failed semantic result: {row}")
        identity = tuple((key, str(row[key])) for key in ("case", "name", "version", "assertion", "sample", "tool") if key in row)
        if not identity and len(rows) != 1:
            raise ValueError("multiple semantic results require distinct case identities")
        if identity and identity in identities:
            raise ValueError(f"duplicate semantic result: {identity}")
        identities.add(identity)
        if any(row.get(key) for key in ("fatal", "error", "timedOut", "harnessKilled")):
            raise ValueError(f"consumer infrastructure failure: {row}")
        if require_assertions or assertion_key in row:
            assertions = row.get(assertion_key)
            if not isinstance(assertions, dict) or not assertions or not all(v is True for v in assertions.values()):
                raise ValueError(f"non-boolean or failed assertions: {assertions}")
    return len(rows)


RESULT_ID_KEYS = ("case", "name", "version", "assertion", "sample", "tool")


def verify_result_contract(name, path, *, producer_platform=None):
    """Compare against the parent-owned selection, never the child's declaration."""
    producer_platform = producer_platform or host_platform()
    if producer_platform not in ("linux/amd64", "linux/arm64", "darwin/amd64", "darwin/arm64", "windows/amd64"):
        raise ValueError("unsupported producer platform")
    contracts = json.loads((ROOT / "tests/ci/contracts.json").read_text(encoding="utf-8"))["consumers"]
    expected = contracts[name]
    actual = json.loads(path.read_text(encoding="utf-8"))
    actual = actual if isinstance(actual, list) else [actual]
    if expected.get("selection") == "catalog-assets":
        catalog = json.loads((ROOT / "compat/catalog.lock.json").read_text(encoding="utf-8"))
        identities = [{"assertion": value} for value in (
            "every final version tag in the latest two majors exactly once", "automatic default", "all official CRD kinds")]
        identities += [{"version": version["version"], "assertion": "source hash " + source["path"]}
                       for version in catalog["versions"] for source in version["sources"]]
        identities += [{"version": version, "assertion": "CronWorkflow schedules availability"}
                       for version in ("3.5.0", "3.6.0", "4.1.6")]
        expected = {"assertionKey": "assertions", "rows": [
            {"id": identity, "assertions": [identity["assertion"]]} for identity in identities]}
    if expected.get("linuxAssertions") and not producer_platform.startswith("linux/"):
        # /proc-backed memory observations belong to the existing Linux contract.
        # The portable semantic and timing assertions remain mandatory elsewhere.
        expected["rows"] = [{**row, "assertions": [key for key in row["assertions"]
                            if key not in expected["linuxAssertions"]]} for row in expected["rows"]]
    identities = [{key: row[key] for key in RESULT_ID_KEYS if key in row} for row in actual]
    if "identities" in expected:
        observed, required = identities, expected["identities"]
    else:
        assertion_key = expected["assertionKey"]
        observed = [{"id": identity, "assertions": sorted(row[assertion_key])}
                    for identity, row in zip(identities, actual)]
        # Assertion names describe an unordered mapping. Normalize both sides
        # while preserving duplicates, so reordering cannot hide or add checks.
        required = [{**row, "assertions": sorted(row["assertions"])} for row in expected["rows"]]
    canonical = lambda values: sorted(json.dumps(value, sort_keys=True) for value in values)
    if canonical(observed) != canonical(required):
        raise ValueError(f"{name}: incomplete or changed case/assertion selection")


def verify_consumer_identity(name, destination, binary):
    """Bind each result to the actual executable and consumer selected by CI."""
    records = []
    for filename in ("manifest.json", "provenance.json", "results.json", "report.json"):
        path = destination / filename
        if path.is_file():
            value = json.loads(path.read_text(encoding="utf-8"))
            if isinstance(value, dict):
                records.append(value)
    binary_keys = ("binarySha256", "binarySHA256", "nativeSha256")
    test_keys = ("testSha256", "testSHA256", "consumerSha256", "consumerSHA256")
    for keys, expected, label in ((test_keys, sha(E2E / (name + ".py")), "consumer"),
                                   (binary_keys, sha(binary), "native binary")):
        if label == "native binary" and name == "wf2-assets":
            continue  # This source-asset oracle deliberately does not execute a server.
        values = [record[key] for record in records for key in keys if key in record]
        if not values or any(value != expected for value in values):
            raise ValueError(f"{name}: evidence does not match the selected {label}")
    if name in ("wf3-lsp", "wf-equivalence"):
        values = [record.get("helperSha256") for record in records if "helperSha256" in record]
        if not values or any(value != sha(E2E / "support/session.py") for value in values):
            raise ValueError("session helper identity mismatch")
        values = [record.get("windowsJobSha256") for record in records if "windowsJobSha256" in record]
        if not values or any(value != sha(E2E / "support/windows_job.py") for value in values):
            raise ValueError("Windows process owner identity mismatch")
    if name in ("wf-external-candidate-density", "wf-inherited-parameter-density", "wf-exit-query-density",
                "wf-query-handoff-retention"):
        # These consumers share framing and the readiness precondition. Bind
        # both helpers as well as the timing/assertion entrypoint above.
        for key, helper in (("helperSha256", "wf-audit-gaps.py"),
                            ("queryReadinessHelperSha256", "query_density_support.py")):
            values = [record[key] for record in records if key in record]
            expected = sha(E2E / helper)
            if not values or any(value != expected for value in values):
                raise ValueError(f"{name}: evidence does not match the selected query helper {helper}")


def consumer_results(name, destination, binary=None, *, producer_platform=None):
    if binary is not None:
        verify_consumer_identity(name, destination, binary)
    from materials import verify as verify_materials
    verify_materials(name, destination, ROOT, sha, require)
    if name not in AGGREGATED:
        key = "checks" if name in ("wf-mixed-parent-index", "wf-persistent-workspace") else "assertions"
        count = validate_results(destination / "results.json", assertion_key=key)
        verify_result_contract(name, destination / "results.json", producer_platform=producer_platform)
        return count
    key = AGGREGATED[name]
    rows = json.loads((destination / "results.json").read_text(encoding="utf-8"))
    manifest = json.loads((destination / "manifest.json").read_text(encoding="utf-8"))
    expected = ["3.6.0"] if key == "version" else AGGREGATED_CASES[name]
    if manifest.get("expectedTargets" if key == "version" else "expectedCases") != expected or not rows or [row[key] for row in rows] != expected:
        raise ValueError("worker selection is empty or incomplete")
    count = 0
    for row in rows:
        if row["exitCode"] != 0 or "--prepare" in row["command"]:
            raise ValueError("worker did not execute successfully")
        folder = destination / row[key]
        count += validate_results(folder / "result.json", assertion_key="checks", require_assertions=True)
        if key == "version":
            result = json.loads((folder / "result.json").read_text(encoding="utf-8"))
            case_count = validate_results(folder / "case-results.json", assertion_key="checks")
            if result.get("caseCount") != AGGREGATED_VERSION_COUNTS[name] or case_count != AGGREGATED_VERSION_COUNTS[name]:
                raise ValueError("missing or incomplete family member results")
            count += case_count
    return count


def require(condition, message):
    if not condition:
        raise ValueError(message)


def verify_multi_version_shards(destination, binary, shard_count=MULTI_VERSION_SHARDS, write_measurements=True, *, execution_binary=None, execution_destination=None):
    """Independently gate every exact release and its real CLI evidence.

    A partial shard returning zero is NOT acceptance. Only the disjoint, ordered
    union of all releases plus the non-matrix semantic consumers may pass.
    """
    lock = json.loads((ROOT / "compat/catalog.lock.json").read_text(encoding="utf-8"))
    versions = [version["version"] for version in lock["versions"]]
    require(len(versions) == 146 and len(set(versions)) == 146, "locked release inventory changed")
    require(2 <= shard_count <= 8, "invalid multi-version shard count")
    binary = binary.resolve()
    execution_binary = str(binary) if execution_binary is None else execution_binary
    execution_destination = destination.resolve() if execution_destination is None else execution_destination
    fingerprint = {"binarySha256": sha(binary),
                   "testSha256": sha(E2E / "wf-multi-version.py"),
                   "catalogSha256": sha(ROOT / "compat/catalog.lock.json")}
    case_count, timings, all_versions, total_pairs = 0, [], [], 0
    for index in range(shard_count):
        shard = destination / f"shard-{index}"
        expected = versions[index::shard_count]
        manifest = json.loads((shard / "manifest.json").read_text(encoding="utf-8"))
        for key, value in fingerprint.items():
            require(manifest.get(key) == value, f"shard {index}: mismatched {key}")
        require(manifest.get("releaseShard") == f"{index}/{shard_count}" and
                manifest.get("selectedVersions") == expected and
                manifest.get("totalReleaseCount") == 146 and
                manifest.get("releaseCount") == len(expected),
                f"shard {index}: incomplete or mismatched manifest")
        require(manifest.get("celRulesExercised") == (10 if index == shard_count - 1 else 0),
                f"shard {index}: missing CEL assertions or unexpected partial semantics")
        results = json.loads((shard / "results.json").read_text(encoding="utf-8"))
        names = [row.get("case") for row in results]
        require(names[:3] == ["release-provenance", "machine-identity", "every-release-consumer"],
                f"shard {index}: prerequisite checks missing")
        require(len(results[0].get("assertions", {})) >= 447 and
                len(results[1].get("assertions", {})) >= 5 and
                results[2].get("assertions", {}).get("exactShardOrder") is True and
                results[2].get("assertions", {}).get("everyReleaseAccepted") is True,
                f"shard {index}: provenance, identity or matrix assertions were weakened")
        if index == shard_count - 1:
            require(len(results) >= 77 and "all-kinds-automatic-session" in names and
                    "unavailable-WorkflowTaskSet-hover" in names,
                    "final shard omitted non-release CLI/LSP assertions")
        else:
            require(len(results) == 3, f"shard {index}: unexpected partial result shape")
        case_count += validate_results(shard / "results.json", require_assertions=True)
        rows = json.loads((shard / "releases.json").read_text(encoding="utf-8"))
        require(isinstance(rows, list) and [row.get("version") for row in rows] == expected,
                f"shard {index}: missing, duplicated or reordered releases")
        pairs = 0
        for row, version in zip(rows, expected):
            kinds = [source["kind"] for release in lock["versions"] if release["version"] == version
                     for source in release["sources"]]
            require(row.get("kinds") == kinds, f"{version}: incomplete kind coverage")
            require(row.get("pass") is True, f"{version}: failed semantic row")
            checks = row.get("checks")
            require(isinstance(checks, dict) and len(checks) >= 10 and
                    all(value is True for value in checks.values()), f"{version}: invalid semantic assertions")
            for key in ("fixtureSeconds", "cliWallSeconds", "processAndEvidenceOverheadSeconds"):
                value = row.get(key)
                require(type(value) in (int, float) and abs(value) < 1000,
                        f"{version}: missing or invalid {key}")
            millis = row.get("analysisMilliseconds")
            require(type(millis) is int and 0 <= millis <= 5000 and
                    0 < row["cliWallSeconds"] <= 20.1,
                    f"{version}: native CLI analysis or process deadline regression")
            evidence = shard / f"release-{version}"
            command_record = json.loads((evidence / "check.command.json").read_text(encoding="utf-8"))
            argv = [execution_binary, "check", "--root", str(execution_destination / f"shard-{index}" / f"release-{version}" / "input"), "--format", "json"]
            require(command_record.get("argv") == argv and command_record.get("exitCode") == 0 and
                    command_record.get("timedOut") is False,
                    f"{version}: CLI did not execute cleanly against the selected release")
            report = json.loads((evidence / "check.stdout").read_text(encoding="utf-8"))
            targets = report.get("targets", [])
            require(report.get("analysisComplete") is True and
                    report.get("notEvaluated") == [] and report.get("configurationErrors") == [] and
                    report.get("diagnostics") == [] and report.get("filesAnalyzed") == 1 and
                    report.get("resourcesAnalyzed") == len(kinds) and
                    len(targets) == 1 and targets[0].get("version") == version and
                    targets[0].get("experimental") is False and
                    report.get("elapsedMilliseconds") == millis,
                    f"{version}: CLI evidence contradicts the successful row")
            pairs += len(kinds)
            timings.append({"version": version, "analysisMilliseconds": millis,
                            "cliWallSeconds": row["cliWallSeconds"],
                            "processAndEvidenceOverheadSeconds": row["processAndEvidenceOverheadSeconds"]})
        require(manifest.get("resourceVersionPairs") == pairs,
                f"shard {index}: resource/version pair count mismatch")
        total_pairs += pairs
        all_versions += expected
    require(len(all_versions) == 146 and set(all_versions) == set(versions) and total_pairs == 1052,
            "incomplete release or resource/version coverage")
    milliseconds = [row["analysisMilliseconds"] for row in timings]
    measured = {"releaseCount": len(timings), "resourceVersionPairs": total_pairs,
                "perVersion": timings, "analysisMilliseconds": {
                    "sum": sum(milliseconds), "median": statistics.median(milliseconds),
                    "p95": statistics.quantiles(milliseconds, n=100, method="inclusive")[94],
                    "maximum": max(milliseconds)},
                "scope": "all exact release CLI executions; runner process timing is observational"}
    if write_measurements:
        save(destination / "performance.json", measured)
    return {"caseCount": case_count, "releaseCount": len(timings),
            "resourceVersionPairs": total_pairs, "performance": measured["analysisMilliseconds"]}


def multi_version_consumer(args):
    destination = args.output / "wf-multi-version"
    if destination.exists():
        raise ValueError(f"refusing stale version evidence: {destination}")
    shard_rows = []
    for index in range(MULTI_VERSION_SHARDS):
        name = f"wf-multi-version-shard-{index}"
        argv = [sys.executable, E2E / "wf-multi-version.py", args.binary,
                destination / f"shard-{index}", "--release-shard", f"{index}/{MULTI_VERSION_SHARDS}"]
        shard_rows.append(command(argv, args.output / "logs" / name, timeout=300))
    row = {"name": "wf-multi-version", "seconds": round(sum(r["seconds"] for r in shard_rows), 3),
           "shards": shard_rows, "pass": all(r["pass"] for r in shard_rows)}
    try:
        row.update(verify_multi_version_shards(destination, args.binary))
    except (OSError, ValueError, TypeError, KeyError, IndexError):
        row["pass"] = False
        row["evidenceError"] = traceback.format_exc()
        print(row["evidenceError"], flush=True)
    print(f'{"PASS" if row["pass"] else "FAIL"} full 146-release matrix '
          f'({row["seconds"]:.2f}s across {MULTI_VERSION_SHARDS} serial shards)', flush=True)
    return row


def summary(output, rows, classification):
    from control import identity
    result = {"identity": identity(), "runnerSha256": sha(Path(__file__)), "classification": classification, "platform": host_platform(), "tests": rows,
              "pass": bool(rows) and all(row["pass"] is True for row in rows),
              "editorAcceptance": "not-executed"}
    save(output / "summary.json", result)
    lines = [f"## {classification}", "", "| Check | Result | Seconds |", "| --- | --- | ---: |"]
    lines += [f'| {r["name"]} | {"PASS" if r["pass"] else "FAIL"} | {r.get("seconds", 0):.2f} |' for r in rows]
    lines += ["", "These are GitHub Runner / CLI / stdio LSP checks. Real Zed editor acceptance was not executed.", ""]
    text = "\n".join(lines)
    (output / "summary.md").write_text(text, encoding="utf-8")
    if os.environ.get("GITHUB_STEP_SUMMARY"):
        with open(os.environ["GITHUB_STEP_SUMMARY"], "a", encoding="utf-8") as stream:
            stream.write(text)
    return result["pass"]


def build(args):
    output = args.output
    output.mkdir(parents=True, exist_ok=True)
    env = os.environ | {"GOWORK": "off", "GOTOOLCHAIN": "local", "CGO_ENABLED": "1", "GOFLAGS": ""}
    expected = args.platform or host_platform()
    if expected != host_platform():
        raise ValueError(f"native execution required: requested {expected}, actual {host_platform()}")
    windows = expected == "windows/amd64"
    if windows:
        # Match the proven Argo CD native builder: inherited compiler/search
        # flags must not substitute an unreviewed static runtime or DLL import.
        allowed = {"PATH", "HOME", "USERPROFILE", "HOMEDRIVE", "HOMEPATH", "TMPDIR", "TMP", "TEMP",
                   "SYSTEMROOT", "SYSTEMDRIVE", "WINDIR", "COMSPEC", "PATHEXT", "LOCALAPPDATA", "APPDATA",
                   "PROGRAMFILES", "PROGRAMFILES(X86)", "PROGRAMW6432", "GOROOT", "GOCACHE", "GOMODCACHE",
                   "GOTMPDIR", "CC"}
        env = {key: value for key, value in os.environ.items() if key.upper() in allowed}
        env.update(GOENV="off", GOWORK="off", GOTOOLCHAIN="local", CGO_ENABLED="1", GOFLAGS="",
                   GOPROXY="off", GOSUMDB="off", CGO_CFLAGS="-O2 -g", CGO_CPPFLAGS="",
                   CGO_CXXFLAGS="-O2 -g", CGO_FFLAGS="-O2 -g", CGO_LDFLAGS="-O2 -g", LC_ALL="C")
    binary = output / ("argo-workflows-ls.exe" if os.name == "nt" else "argo-workflows-ls")
    metadata = {"platform": expected, "python": sys.version, "machine": platform.platform(),
                "sourceCommit": checked(["git", "rev-parse", "HEAD"], output / "source").strip(),
                "sourceStatus": checked(["git", "status", "--porcelain"], output / "source-status"),
                "go": checked(["go", "version"], output / "go-version", env=env),
                "goEnvironment": checked(["go", "env", "-json"], output / "go-env", env=env),
                "compiler": checked([os.environ.get("CC", "cc"), "--version"], output / "compiler")}
    if windows:
        windows_spec = json.loads((ROOT / "scripts/windows-runtime.json").read_bytes())
        verify_windows_runtime = runpy.run_path(str(ROOT / "scripts/package-native.py"))["windows_runtime"]
        windows_legal = verify_windows_runtime(windows_spec, env=env)
        metadata["windowsRuntime"] = windows_spec
    save(output / "environment.json", metadata)
    release_version = args.release_version
    linker_flags = ""
    if release_version:
        release = runpy.run_path(str(ROOT / "scripts/release.py"))
        release["version_matches"](release_version)
        if metadata["sourceStatus"]:
            raise ValueError("release build requires an exact clean committed source")
        expected_go = "go" + next(line.split()[1] for line in (ROOT / "go.mod").read_text().splitlines() if line.startswith("go "))
        if json.loads(metadata["goEnvironment"])["GOVERSION"] != expected_go:
            raise ValueError("release build requires the pinned Go toolchain")
        module = "github.com/lazysnail1024/argo-workflows-lsp/internal/buildinfo"
        linker_flags = f"-X {module}.ServerVersion={release_version} -X {module}.SourceCommit={metadata['sourceCommit']} -X {module}.Dirty=false -X {module}.BuildMode=release"
    if windows:
        linker_flags += ' -linkmode=external -extldflags "-static -Wl,-Map,workflows-native-link.map"'
    flags = ["-ldflags", linker_flags.strip()] if linker_flags else []
    compile_command = ["go", "build", "-mod=vendor", "-buildvcs=true", "-trimpath", *flags, "-o", binary, "./cmd/argo-workflows-ls"]

    def retain_windows_runtime(cwd):
        if not windows:
            return
        if verify_windows_runtime(windows_spec, env=env) != windows_legal:
            raise ValueError("Windows runtime inputs changed during native build")
        link_map = cwd / "workflows-native-link.map"
        if link_map.is_symlink() or not link_map.is_file() or link_map.stat().st_size > 128 * 1024 * 1024:
            raise ValueError("Missing or invalid Windows static linker map")
        retained = output / "native-link.map"
        shutil.move(link_map, retained)
        metadata["linkMap"] = {"file": retained.name, "sha256": sha(retained), "buildDirectory": str(cwd)}

    if release_version:
        # A disposable exact-commit worktree excludes ignored local Go/C/embed
        # files while retaining genuine Go VCS metadata for package verification.
        with tempfile.TemporaryDirectory(prefix="workflows-release-") as temporary:
            snapshot = Path(temporary) / "source"
            checked(["git", "worktree", "add", "--detach", snapshot, metadata["sourceCommit"]], output / "source-worktree")
            try:
                checked(compile_command, output / "compile", timeout=600, env=env, cwd=snapshot)
                retain_windows_runtime(snapshot)
                checked(["go", "test", "-mod=vendor", "-count=1", "./internal/analysis", "./internal/assets", "./internal/lsp", "./internal/workspace"], output / "go-tests", timeout=300, env=env, cwd=snapshot)
                checked(["go", "vet", "-mod=vendor", "./..."], output / "vet", timeout=300, env=env, cwd=snapshot)
            finally:
                checked(["git", "worktree", "remove", "--force", snapshot], output / "source-worktree-cleanup")
    else:
        checked(compile_command, output / "compile", timeout=600, env=env)
        retain_windows_runtime(ROOT)
        checked(["go", "test", "-mod=vendor", "-count=1", "./internal/analysis", "./internal/assets", "./internal/lsp", "./internal/workspace"], output / "go-tests", timeout=300, env=env)
        checked(["go", "vet", "-mod=vendor", "./..."], output / "vet", timeout=300, env=env)
    checked(["go", "version", "-m", binary], output / "native-build", env=env)
    identity = json.loads(checked([binary, "version", "--json"], output / "identity"))
    if identity.get("product") != "argo-workflows" or identity.get("analysisReady") is not True:
        raise ValueError(f"wrong native identity: {identity}")
    if identity.get("defaultTargetVersion") != "auto" or not identity.get("acceptedTargetVersions"):
        raise ValueError(f"unexpected delivery targets: {identity}")
    if release_version and any(identity.get(key) != value for key, value in {
            "serverVersion": release_version, "sourceCommit": metadata["sourceCommit"],
            "dirty": False, "buildMode": "release"}.items()):
        raise ValueError("release identity differs from the requested source/version")
    from build_identity import enrich
    save(output / "build.json", enrich(metadata, binary, identity, linker_flags))
    return True


def import_build(args):
    from build_identity import verify
    receipt = verify(args.binary, args.manifest, args.manifest_sha256, args.release_version, args.platform)
    save(args.output / "import.json", receipt)
    # Keep packaging compatibility while rebasing only the local path.
    record = json.loads(args.manifest.read_text())
    record["binary"] = str(args.binary)
    save(args.output / "local-build.json", record)
    return True


def suite(args):
    names = NATIVE if args.suite == "native" else EXTENDED
    if args.shard:
        index, total = (int(value) for value in args.shard.split("/"))
        if not 0 <= index < total or total > len(names):
            raise ValueError("invalid shard; use a zero-based index/total with at least one test")
        names = names[index::total]
    rows = []
    for name in names:
        if name == "wf-multi-version":
            rows.append(multi_version_consumer(args))
            summary(args.output, rows, args.suite + " E2E")
            continue
        destination = args.output / name
        if destination.exists():
            raise ValueError(f"refusing stale consumer evidence: {destination}")
        argv = [sys.executable, E2E / (name + ".py"), args.binary, destination]
        if name in ("wf-inheritance-family", "wf-aggregate-family", "wf-dag-dependency-family"):
            argv += ["--targets", "3.6.0"]
        env = os.environ.copy()
        if args.tools:
            env["WF_TEST_ARGO_BINARY"] = str(args.tools / "argo")
        if name in ("wf-render-discovery", "wf-render-profiles"):
            if not args.tools:
                raise ValueError("Helm discovery integration requires --tools")
            argv += [args.tools / "helm", args.tools / "helm4" / "helm"]
        if name in ("wf5-official", "wf5-render", "wf-remediation-render"):
            if not args.tools:
                raise ValueError("explicit offline integration tools are required")
            argv.insert(3, args.tools / ("argo" if name == "wf5-official" else "helm"))
        row = command(argv, args.output / "logs" / name, timeout=300, env=env)
        row["name"] = name
        try:
            row["caseCount"] = consumer_results(name, destination, args.binary)
            row["resultsSha256"] = sha(destination / "results.json")
        except (OSError, ValueError, TypeError, KeyError, IndexError):
            row["pass"] = False
            row["evidenceError"] = traceback.format_exc()
            print(row["evidenceError"], flush=True)
        rows.append(row)
        summary(args.output, rows, args.suite + " E2E")
    return summary(args.output, rows, args.suite + " E2E")


def package(args):
    output = args.output
    output.mkdir(parents=True, exist_ok=True)
    source = output / "source.tar"
    checked(["git", "archive", "--format=tar", "--output", source, "HEAD"], output / "archive")
    folder = output / "package-e2e"
    checked([sys.executable, E2E / "native-package.py", args.binary, source, folder], output / "package-e2e-command", timeout=600)
    count = validate_results(folder / "results.json", pass_key="passed", assertion_key="checks", require_assertions=True)
    package_json = checked([sys.executable, ROOT / "scripts/package-native.py", "--binary", args.binary,
                            "--sha256", sha(args.binary), "--platform", host_platform(),
                            "--source-archive", source, "--source-sha256", sha(source),
                            "--output", output / "dist"], output / "package-command", timeout=300)
    produced = json.loads(package_json)
    manifest = json.loads((Path(produced["folder"]) / "native/manifest.json").read_text(encoding="utf-8"))
    if manifest.get("sourceIdentity", {}).get("status") != "verified-vcs":
        raise ValueError("CI packages require a clean native build tied to the exact source archive")
    tested = json.loads((folder / "first.stdout").read_text(encoding="utf-8"))
    if sha(Path(produced["zip"])) != produced["zipSha256"] or produced["zipSha256"] != tested["zipSha256"]:
        raise ValueError("delivered ZIP differs from the integrity-tested deterministic bundle")
    if manifest["binarySha256"] != sha(args.binary) or manifest["sourceArchiveSha256"] != sha(source):
        raise ValueError("delivered package inputs do not match the tested inputs")
    save(output / "package.json", produced | {"sourceCommit": manifest["sourceIdentity"]["nativeCommit"],
                                              "semanticCaseCount": count})
    (output / "dist/SHA256SUMS").write_text(f'{produced["zipSha256"]}  {Path(produced["zip"]).name}\n', encoding="utf-8")
    return True


def mutation_selection(group):
    """The current source registry, rather than a child report, selects the gate."""
    sys.path.insert(0, str(E2E))
    try:
        driver = "legacy_mutations.py" if group == "legacy" else "mutation_support.py"
        namespace = runpy.run_path(str(E2E / driver))
    finally:
        sys.path.pop(0)
    registry = namespace["LEGACY_MUTATIONS" if group == "legacy" else "MUTATIONS"]
    return [value.name for value in registry if value.group == group]


def verify_mutation_contract(group, report):
    expected = mutation_selection(group)
    variants = report.get("variants", [])
    names = [row.get("variant") for row in variants]
    if (not expected or report.get("selected") != expected or len(names) != len(expected)
            or len(set(names)) != len(names) or set(names) != set(expected)):
        raise ValueError("incomplete or duplicate mutation selection for " + group)
    if report.get("pass") is not True or not all(
            row.get("status") == "killed" and row.get("detected") is True for row in variants):
        raise ValueError("every selected mutation must be semantically detected")
    return len(expected)


def mutations(args):
    driver = "legacy_mutations.py" if args.group == "legacy" else "ablate-ci.py"
    argv = [sys.executable, E2E / driver, "all" if args.group == "legacy" else args.group, args.output / "gate"]
    if args.tools:
        argv += ["--tools", args.tools]
    if args.group == "resources":
        if platform.system() != "Linux":
            raise ValueError("resource mutation gate requires Linux")
        prefix = ["sudo", "-n", "systemd-run", "--wait", "--pipe", "--collect", "--quiet",
                  "--service-type=exec", "--uid=" + str(os.getuid()), "--gid=" + str(os.getgid()),
                  "--working-directory=" + str(ROOT), "-p", "MemoryMax=512M", "-p", "MemorySwapMax=0",
                  "-p", "RuntimeMaxSec=180", "-p", "TimeoutStopSec=5", "-p", "KillMode=control-group",
                  "-p", "SendSIGKILL=yes", "-p", "OOMPolicy=kill", "-p", "TasksMax=128", "--"]
        argv += ["--test-prefix-json", json.dumps(prefix)]
    row = command(argv, args.output / "driver", timeout=1200)
    row["name"] = args.group + " mutations"
    report_path = args.output / "gate/results.json"
    try:
        report = json.loads(report_path.read_text(encoding="utf-8"))
        row["caseCount"] = verify_mutation_contract(args.group, report)
    except (OSError, ValueError, KeyError, TypeError):
        row["pass"] = False
        row["evidenceError"] = traceback.format_exc()
    rows = [row]
    if args.group == "audit" and row["pass"]:
        baseline = args.output / "gate/baseline" / ("server.exe" if os.name == "nt" else "server")
        for name, count in (("shared-yaml-projection", 2), ("catalog-queries", 7), ("responsive-editing", 4)):
            destination = args.output / name
            script = E2E / ("ablate-" + name + ".py")
            command_args = [sys.executable, script, destination, "--binary", baseline] if name == "shared-yaml-projection" else [sys.executable, script, baseline, destination]
            extra = command(command_args, args.output / (name + "-driver"), timeout=600)
            extra["name"] = name + " mutations"
            try:
                report_file = destination / ("results.json" if name == "shared-yaml-projection" else "report.json")
                evidence = json.loads(report_file.read_text(encoding="utf-8"))
                if name == "shared-yaml-projection":
                    complete = isinstance(evidence, list) and len(evidence) == count and all(
                        value.get("buildExit") == 0 and value.get("consumerExit") == 1 and value.get("detected") is True for value in evidence)
                else:
                    values = evidence.get("rows", [])
                    complete = evidence.get("passed") is True and len(values) == count + 1 and all(value.get("passed") is True for value in values)
                extra["pass"] = extra["pass"] and complete
                extra["caseCount"] = count
                extra["resultsSha256"] = sha(report_file)
            except (OSError, ValueError, TypeError):
                extra["pass"] = False
                extra["evidenceError"] = traceback.format_exc()
            rows.append(extra)
            summary(args.output, rows, args.group + " semantic mutation gate")
    if args.group == "audit" and row["pass"]:
        destination = args.output / "shared-lifecycle"
        extra = command([sys.executable, E2E / "ablate-shared-lifecycle.py", destination],
                        args.output / "shared-lifecycle-driver", timeout=600)
        extra["name"] = "shared-lifecycle mutations"
        try:
            evidence = json.loads((destination / "results.json").read_text(encoding="utf-8"))
            values = evidence.get("results", [])
            extra["pass"] = extra["pass"] and evidence.get("positive") is True and len(values) == 7 and all(
                value.get("compiled") is True and value.get("detected") is True for value in values)
            extra["caseCount"] = len(values)
        except (OSError, ValueError, TypeError):
            extra["pass"] = False
            extra["evidenceError"] = traceback.format_exc()
        rows.append(extra)
    return summary(args.output, rows, args.group + " semantic mutation gate")


def schema(args):
    """Existing synthetic schema fixtures test query logic separately from CRDs."""
    env = os.environ | {"GOROOT": subprocess.check_output(["go", "env", "GOROOT"], text=True).strip()}
    synthetic = args.output / "synthetic-build"
    checked([sys.executable, E2E / "build-wf-query-contract.py", synthetic], args.output / "build-log", env=env, timeout=600)
    cases = [("actual-boundaries", "wf-schema-query-boundaries", args.binary, ["actual"]),
             ("synthetic-contract", "wf-schema-query-contract", synthetic / "server", []),
             ("synthetic-boundaries", "wf-schema-query-boundaries", synthetic / "server", ["synthetic"]),
             ("synthetic-projection", "wf-projected-query-context", synthetic / "server", ["synthetic"])]
    rows = []
    for name, script, binary, extra in cases:
        destination = args.output / name
        if destination.exists():
            raise ValueError(f"refusing stale schema evidence: {destination}")
        row = command([sys.executable, E2E / (script + ".py"), binary, destination, *extra],
                      args.output / "logs" / name, timeout=300)
        row["name"] = name
        try:
            verify_consumer_identity(script, destination, binary)
            row["caseCount"] = validate_results(destination / "results.json")
        except (OSError, ValueError, TypeError) as error:
            row.update({"pass": False, "evidenceError": str(error)})
        rows.append(row)
    return summary(args.output, rows, "Actual CRD and separate synthetic query contracts")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    sub = parser.add_subparsers(dest="action", required=True)
    p = sub.add_parser("build")
    p.add_argument("--platform")
    p.add_argument("--release-version", default="", help="Build the pinned clean stable release from its exact source commit")
    p = sub.add_parser("import-build")
    p.add_argument("--binary", type=Path, required=True)
    p.add_argument("--manifest", type=Path, required=True)
    p.add_argument("--manifest-sha256", required=True)
    p.add_argument("--release-version", required=True)
    p.add_argument("--platform", required=True)
    p = sub.add_parser("suite")
    p.add_argument("--suite", choices=("native", "extended"), required=True)
    p.add_argument("--binary", type=Path, required=True)
    p.add_argument("--shard", help="optional zero-based index/total")
    p.add_argument("--tools", type=Path, help="directory with pinned offline Argo/Helm tools")
    p = sub.add_parser("package")
    p.add_argument("--binary", type=Path, required=True)
    p = sub.add_parser("mutations")
    p.add_argument("--group", choices=("core", "audit", "contracts", "legacy", "resources"), required=True)
    p.add_argument("--tools", type=Path, help="directory with pinned offline Argo/Helm tools")
    p = sub.add_parser("schema")
    p.add_argument("--binary", type=Path, required=True)
    for p in sub.choices.values():
        p.add_argument("--output", type=Path, required=True)
    args = parser.parse_args()
    args.output = args.output.resolve()
    if hasattr(args, "binary"):
        args.binary = args.binary.resolve()
    if getattr(args, "tools", None):
        args.tools = args.tools.resolve()
    args.output.mkdir(parents=True, exist_ok=True)
    try:
        return 0 if globals()[args.action.replace("-", "_")](args) else 1
    except Exception:
        save(args.output / "fatal.json", {"pass": False, "error": traceback.format_exc()})
        traceback.print_exc()
        return 1


if __name__ == "__main__":
    raise SystemExit(main())
