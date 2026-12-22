"""Discover all offline tests, rejecting a missing or skipped contract case."""
import os
from pathlib import Path
import sys
import unittest

from fixture_env import clean_environment

REQUIRED = {
    "test_bad_config_or_binary_stops_before_cli",
    "test_bad_index_id",
    "test_changed_rows_fail",
    "test_changed_schema_fails",
    "test_corrupt_archive_fails",
    "test_drift_after_doctor",
    "test_file_position_without_gtid",
    "test_full_requires_real_restore_and_matches_baseline",
    "test_live_replay_refuses_drift_or_wrong_evidence",
    "test_lock_skip_is_not_success",
    "test_log_gap_stops",
    "test_materials",
    "test_materials_after_baseline",
    "test_offline_check_and_live_opt_in",
    "test_pending_batch_stops",
    "test_physical_restore_pauses_for_dba",
    "test_protect_credentials_and_handle_bad_config",
    "test_refuse_unapproved_backup",
    "test_reject_example_credentials",
    "test_repeat_requires_unchanged_position",
    "test_report_rejects_incomplete_state",
    "test_wait_then_advance_and_repeat",
    "test_wait_with_bounded_polling",
}


def ids(suite):
    for item in suite:
        if isinstance(item, unittest.TestSuite):
            yield from ids(item)
        else:
            yield item.id()


def main():
    env = clean_environment()
    os.environ.clear()
    os.environ.update(env)
    suite = unittest.defaultTestLoader.discover(str(Path(__file__).parent), "test_*.py")
    names = set(ids(suite))
    missing = {"test_cdb_acceptance.Acceptance." + name for name in REQUIRED} - names
    if missing or not names:
        sys.exit("缺少必跑用例 " + ", ".join(sorted(missing)))
    result = unittest.TextTestRunner(verbosity=2).run(suite)
    return int(not result.wasSuccessful() or bool(result.skipped) or result.testsRun != len(names))


if __name__ == "__main__":
    sys.exit(main())
