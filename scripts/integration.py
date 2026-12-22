"""Run isolated Go fixtures and require each named test to actually pass."""
import argparse
import json
import os
import re
import secrets
import signal
import subprocess
import sys

from fixture_env import clean_environment

REQUIRED = {
    "logical": [
        "TestIntegrationCDBAcceptance",
        "TestIntegrationFullRestore",
        "TestIntegrationLocalFullRestore",
        "TestIntegrationAdoptExistingMirror/backup-file",
        "TestIntegrationAdoptExistingMirror/backup-position",
        "TestIntegrationGTIDReplayResumesAfterCommittedTransaction",
        "TestIntegrationFilePositionAndDownloadResume",
        "TestIntegrationReplayCrash",
        "TestIntegrationMirrorRebuild",
        "TestOfflineState/json",
    ],
    "physical": ["TestIntegrationPhysicalCDBAcceptance", "TestIntegrationPhysicalRestore"],
    "replay-benchmark": ["TestIntegrationReplayBenchmark/single", "TestIntegrationReplayBenchmark/multi"],
}


def check_events(suite, lines):
    results = {}
    failures = []
    measurements = []
    for line in lines:
        event = json.loads(line)
        name, action = event.get("Test", ""), event["Action"]
        if action in ("pass", "skip", "fail"):
            results[name] = action
        if action == "fail" or (action == "skip" and name in REQUIRED[suite]):
            failures.append(name or "go test")
        if action == "output":
            if suite == "replay-benchmark":
                metric = re.search(r"REPLAY (?:single|multi) [0-9 .]+$", event["Output"].strip())
                if metric:
                    measurements.append(metric[0])
            # Only emit test locations on failure. Do not publish raw fixture data.
            match = re.search(r"[a-z_]+_test\.go:\d+:", event["Output"])
            if match:
                print(name, match.group(), file=sys.stderr)
    for name in REQUIRED[suite]:
        result = results.get(name, "missing")
        print(result, name, flush=True)
        if result != "pass":
            failures.append(name)
    if failures:
        raise SystemExit("必跑用例未通过 " + ", ".join(dict.fromkeys(failures)))
    if suite == "replay-benchmark" and measurements:
        print("REPLAY layout server files bytes tx ms1 ms2 ms3 median_ms median_tx_per_s")
        print(*measurements, sep="\n")
    return measurements


def cleanup(label):
    # A unique label limits emergency cleanup after go test times out.
    for listing, removal in [(["ps", "-aq"], ["rm", "-f", "-v"]),
                             (["volume", "ls", "-q"], ["volume", "rm"])]:
        ids = subprocess.check_output(
            ["docker", *listing, "--filter", "label=" + label], text=True, timeout=30
        ).split()
        if ids:
            subprocess.run(["docker", *removal, *ids], check=True, timeout=60)


def interrupt(signum, frame):
    raise SystemExit(128 + signum)


def run(suite):
    env = clean_environment()
    os.environ.clear()
    os.environ.update(env)
    label = "mysql-backup-sync.run=" + secrets.token_hex(16)
    env["MYSQL_BACKUP_SYNC_FIXTURE_LABEL"] = label
    env["MYSQL_BACKUP_SYNC_INTEGRATION"] = "1"
    env["MYSQL_BACKUP_SYNC_PHYSICAL_INTEGRATION"] = str(int(suite == "physical"))
    if suite == "replay-benchmark":
        env["MYSQL_BACKUP_SYNC_REPLAY_BENCH"] = "1"
    env["PYTHONDONTWRITEBYTECODE"] = "1"
    for tool in ("mysql", "mysqlbinlog"):
        subprocess.run([tool, "--version"], check=True)
    images = ["mysql:8.0"]
    if suite == "physical":
        images.append("percona/percona-xtrabackup:8.0")
    subprocess.run(["docker", "image", "inspect", "--format",
                    "{{.RepoTags}} {{.Id}} {{.Architecture}}", *images], check=True)
    names = sorted({n.split("/")[0] for n in REQUIRED[suite]})
    signal.signal(signal.SIGTERM, interrupt)
    signal.signal(signal.SIGINT, interrupt)
    try:
        process = subprocess.Popen(
            ["go", "test", "-json", "-count=1", "-timeout=15m", "-run",
             "^(" + "|".join(names) + ")$", "./..."],
            env=env, stdout=subprocess.PIPE, text=True, start_new_session=True
        )
        try:
            output, _ = process.communicate(timeout=960)
        except BaseException:
            if process.poll() is None:
                os.killpg(process.pid, signal.SIGKILL)
            process.wait()
            raise
        measurements = check_events(suite, output.splitlines())
        if suite == "replay-benchmark" and sorted(m.split()[1] for m in measurements) != ["multi", "single"]:
            raise SystemExit("缺少基准结果")
        if process.returncode:
            raise SystemExit(process.returncode)
    finally:
        cleanup(label)


if __name__ == "__main__":
    parser = argparse.ArgumentParser()
    parser.add_argument("suite", choices=REQUIRED)
    parser.add_argument("--check-stdin", action="store_true")
    args = parser.parse_args()
    if args.check_stdin:
        check_events(args.suite, sys.stdin)
    else:
        run(args.suite)
