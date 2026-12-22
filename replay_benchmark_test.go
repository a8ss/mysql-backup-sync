package main

import (
	"fmt"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func replayMatches(s *state, want position, rows, expected, schema, expectedSchema string) bool {
	return s != nil && s.Pending == nil && s.LastAdvance != nil && s.Position == want && rows == expected && schema == expectedSchema
}
func TestReplayBenchmarkRejectsMismatch(t *testing.T) {
	end := position{File: "binlog.000002", Offset: 500}
	now := time.Now()
	s := &state{Position: end, LastAdvance: &now}
	if replayMatches(s, end, "1", "2", "a", "a") || replayMatches(s, position{}, "1", "1", "a", "a") || replayMatches(s, end, "1", "1", "b", "a") {
		t.Fatal("incorrect round accepted")
	}
}

// An integration measurement, not a default Go benchmark. Each repetition
// gets a different target and starts at the same unmodified dump position.
func TestIntegrationReplayBenchmark(t *testing.T) {
	if os.Getenv("MYSQL_BACKUP_SYNC_REPLAY_BENCH") != "1" || os.Getenv("MYSQL_BACKUP_SYNC_INTEGRATION") != "1" {
		t.Skip("explicit Docker replay benchmark only")
	}
	for _, layout := range []string{"single", "multi"} {
		t.Run(layout, func(t *testing.T) {
			src, _ := startFixtureMySQL(t, true)
			version := fixtureSQL(t, src, "SELECT VERSION()")
			if !versionNumber.MatchString(version) {
				t.Fatal("no server version")
			}
			fixtureSQL(t, src, "CREATE DATABASE fixture; CREATE TABLE fixture.items(id INT PRIMARY KEY, amount INT NOT NULL) ENGINE=InnoDB")
			dump := fixtureCommand(t, "docker", "exec", "-e", "MYSQL_PWD="+fixturePassword, src, "mysqldump", "-uroot", "--single-transaction", "--source-data=2", "--set-gtid-purged=ON", "--databases", "fixture")
			var txs, rows []string
			for i := 1; i <= 100; i++ {
				txs = append(txs, fmt.Sprintf("BEGIN; INSERT INTO fixture.items VALUES (%d,1),(%d,0); UPDATE fixture.items SET amount=amount+2 WHERE id=%d; DELETE FROM fixture.items WHERE id=%d; COMMIT", i, 1000+i, i, 1000+i))
				rows = append(rows, fmt.Sprintf("%d\t3\t7", i))
			}
			txs = append(txs, "ALTER TABLE fixture.items ADD stage INT NOT NULL DEFAULT 7")
			statements := []string{strings.Join(txs, ";")}
			if layout == "multi" {
				statements = []string{strings.Join(txs[:50], ";"), strings.Join(txs[50:], ";")}
			}
			archives := writeArchives(t, src, statements...)
			schema := fixtureSQL(t, src, "SHOW CREATE TABLE fixture.items")
			const selectRows = "SELECT * FROM fixture.items ORDER BY id"
			expected := strings.Join(rows, "\n")
			if fixtureSQL(t, src, selectRows) != expected || !strings.Contains(schema, "stage") {
				t.Fatal("invalid source baseline")
			}
			bytes := 0
			for _, a := range archives {
				bytes += len(a.data)
			}
			var elapsed []float64
			for round := 1; round <= 3; round++ {
				if !t.Run(fmt.Sprintf("round%d", round), func(t *testing.T) {
					target, port := startFixtureMySQL(t, true)
					var visible atomic.Int32
					api := serveFixtureArchives(t, dump, archives, &visible, new(atomic.Bool), nil, nil)
					fx := newFixtureCLI(t, api, nil, port)
					fx.run(t, 0, "init")
					j := fx.jobForTest(t)
					if !j.state.GTID || fixtureSQL(t, target, "SELECT COUNT(*) FROM fixture.items") != "0" || fixtureSQL(t, target, "SELECT VERSION()") != version {
						t.Fatal("target baseline")
					}
					visible.Store(int32(len(archives)))
					logs, err := j.logs(t.Context())
					if err != nil {
						t.Fatal(err)
					}
					chain, err := contiguousFiles(logs, j.state.Position.File)
					if err != nil || len(chain) != len(archives) {
						t.Fatal("sample chain")
					}
					batch := &batch{Start: j.state.Position, Files: chain, Resumable: true}
					gtids := make(gtidSet)
					for i, f := range chain {
						path, err := j.download(t.Context(), f)
						if err != nil {
							t.Fatal(err)
						}
						offset := uint64(4)
						if i == 0 {
							offset = batch.Start.Offset
						} else if batch.End.Next != archives[i].name {
							t.Fatal("rotation")
						}
						meta, err := inspectBinlog(path, offset)
						if err != nil || meta.Anonymous || meta.End != uint64(len(archives[i].data)) || verifyArchiveRotation(f.Name, archives[i].name, meta.Next) != nil {
							t.Fatal("invalid batch")
						}
						gtids.merge(meta.Units)
						batch.End = position{File: archives[i].name, Offset: meta.End, Next: meta.Next}
					}
					batch.GTIDs = gtids.String()
					count := uint64(0)
					for _, ranges := range gtids {
						for _, interval := range ranges {
							count += interval.last - interval.first + 1
						}
					}
					if count != uint64(len(txs)) {
						t.Fatalf("unexpected transaction count %d", count)
					}
					if got, err := j.mysqlQuery(t.Context(), "SELECT GTID_SUBTRACT('"+batch.GTIDs+"',@@GLOBAL.gtid_executed)"); err != nil || !sameGTIDs(got, batch.GTIDs) {
						t.Fatal("target has source transactions")
					}
					j.state.Pending = batch
					if err := saveState(j.cfg, j.state); err != nil {
						t.Fatal(err)
					}
					started := time.Now()
					err = j.apply(t.Context(), batch)
					ms := float64(time.Since(started)) / float64(time.Millisecond)
					if err != nil {
						t.Fatal("replay failed", err)
					}
					actual, err := readState(j.cfg)
					if err != nil || !replayMatches(actual, batch.End, fixtureSQL(t, target, selectRows), expected, fixtureSQL(t, target, "SHOW CREATE TABLE fixture.items"), schema) || len(actual.Applied) != len(archives) {
						t.Fatal("invalid result or position")
					}
					elapsed = append(elapsed, ms)
				}) {
					return
				}
			}
			if len(elapsed) != 3 {
				t.Fatal("incomplete rounds")
			}
			sorted := slices.Clone(elapsed)
			slices.Sort(sorted)
			t.Logf("REPLAY %s %s %d %d %d %.3f %.3f %.3f %.3f %.2f", layout, versionNumber.FindString(version), len(archives), bytes, len(txs), elapsed[0], elapsed[1], elapsed[2], sorted[1], 1000*float64(len(txs))/sorted[1])
		})
	}
}
