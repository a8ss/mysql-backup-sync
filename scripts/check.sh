#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")/.."
unset MYSQL_BACKUP_SYNC_INTEGRATION MYSQL_BACKUP_SYNC_PHYSICAL_INTEGRATION MYSQL_BACKUP_SYNC_PHYSICAL_STAGE
unset MYSQL_BACKUP_SYNC_REPLAY_BENCH MYSQL_BACKUP_SYNC_ACCEPTANCE_URL MYSQL_BACKUP_SYNC_CRASH_CONFIG MYSQL_BACKUP_SYNC_CRASH_URL ACCEPTANCE_TEST_BINARY
unformatted=$(gofmt -l .)
if [[ -n "$unformatted" ]]; then
  printf '请先运行 gofmt\n%s\n' "$unformatted" >&2
  exit 1
fi
go vet ./...
go test -count=1 -cover -v ./...
go build -o /dev/null ./...
