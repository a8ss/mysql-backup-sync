package main

import (
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func TestIntegrationMirrorRebuild(t *testing.T) {
	source, _ := startFixtureMySQL(t, true)
	oldID, oldPort := startFixtureMySQL(t, true)
	dump, logs := makeArchives(t, source, true)
	apiFor := func(full string, files []fixtureArchive) *url.URL {
		var visible atomic.Int32
		visible.Store(int32(len(files)))
		api := serveFixtureArchives(t, full, files, &visible, new(atomic.Bool), nil, nil)
		u, err := url.Parse(api.URL)
		if err != nil {
			t.Fatal(err)
		}
		return u
	}
	empty := serveFixtureArchives(t, dump, nil, new(atomic.Int32), new(atomic.Bool), nil, nil)
	old := newFixtureCLI(t, empty, nil, oldPort)
	old.run(t, 0, "init")
	start := old.jobForTest(t).state.Position
	old.run(t, 0, "sync")
	if !strings.Contains(old.out.String(), "没有可接续") {
		t.Fatal("expected waiting")
	}
	assertOld := func(id, want string) {
		if got := fixtureSQL(t, id, "SELECT value FROM fixture.items WHERE id=1; SELECT COUNT(*) FROM fixture.items"); got != want {
			t.Fatal("changed target", got)
		}
	}
	fail := func(files []fixtureArchive, cause string) {
		old.cli.cdbEndpoint = apiFor("", files)
		old.run(t, 1, "sync")
		s := old.jobForTest(t).state
		if !strings.Contains(old.stderr.String(), cause) || s.Position != start || s.Pending != nil {
			t.Fatal("unsafe failure", old.stderr.String())
		}
	}
	fail(logs[1:], "日志缺口")
	alias := logs[0]
	alias.data += "ambiguous"
	fail([]fixtureArchive{logs[0], alias}, "多个归档")
	assertOld(oldID, "19\n2")
	old.cli.cdbEndpoint = apiFor("", logs)
	download := old.jobForTest(t)
	files, err := download.logs(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	chain, err := contiguousFiles(files, start.File)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := download.download(t.Context(), chain[0]); err != nil {
		t.Fatal(err)
	}
	old.cli.cdbEndpoint = apiFor("", logs[1:])
	old.run(t, 0, "sync")
	assertOld(oldID, "39\n1")
	oldState := old.jobForTest(t).state
	start = oldState.Position

	// Skip one archive then take a new snapshot with a trusted starting point.
	writeArchives(t, source, "UPDATE fixture.items SET value=value+1 WHERE id=1")
	fresh := fixtureCommand(t, "docker", "exec", "-e", "MYSQL_PWD="+fixturePassword, source, "mysqldump", "-uroot", "--single-transaction", "--source-data=2", "--set-gtid-purged=ON", "--databases", "fixture")
	more := writeArchives(t, source, "UPDATE fixture.items SET value=value+5 WHERE id=1; ALTER TABLE fixture.items ADD COLUMN flag INT DEFAULT 7")
	fail(more, "日志缺口")
	assertOld(oldID, "39\n1")
	preserved, err := os.ReadFile(statePath(old.jobForTest(t).cfg))
	if err != nil {
		t.Fatal(err)
	}

	badID, badPort := startFixtureMySQL(t, true)
	partial := newFixtureCLI(t, empty, nil, badPort)
	input := filepath.Join(filepath.Dir(partial.config), "partial.sql")
	invalid := fresh + "\nSIGNAL SQLSTATE '45000' SET MESSAGE_TEXT='fixture failure';\n"
	fixtureFile(t, input, invalid)
	partial.run(t, 1, "init", "--backup-file", input)
	partial.run(t, 0, "status")
	if !strings.Contains(partial.out.String(), "未完成") {
		t.Fatal("missing restore state")
	}
	partial.run(t, 1, "init", "--backup-file", input)
	if !strings.Contains(partial.stderr.String(), "新工作目录") {
		t.Fatal("allowed blind repeat")
	}
	assertOld(badID, "40\n1")
	if b, err := os.ReadFile(input); err != nil || string(b) != invalid {
		t.Fatal("modified source backup")
	}

	newID, newPort := startFixtureMySQL(t, true)
	rebuilt := newFixtureCLI(t, empty, nil, newPort)
	rebuilt.cli.cdbEndpoint = apiFor(fresh, more)
	rebuilt.run(t, 0, "init")
	rebuilt.run(t, 0, "sync")
	rebuilt.run(t, 0, "sync")
	assertOld(newID, "45\n1")
	if fixtureSQL(t, newID, "SHOW CREATE TABLE fixture.items; SELECT flag FROM fixture.items") != fixtureSQL(t, source, "SHOW CREATE TABLE fixture.items; SELECT flag FROM fixture.items") {
		t.Fatal("schema or value mismatch")
	}
	s := rebuilt.jobForTest(t).state
	if s.TargetUUID == oldState.TargetUUID || s.TargetUUID != fixtureSQL(t, newID, "SELECT @@server_uuid") || s.Position.File != more[0].name || s.Position.Offset != uint64(len(more[0].data)) || s.Pending != nil {
		t.Fatal("wrong mirror identity or checkpoint")
	}
	if b, err := os.ReadFile(statePath(old.jobForTest(t).cfg)); err != nil || string(b) != string(preserved) {
		t.Fatal("old workspace changed")
	}
	assertOld(oldID, "39\n1")
}
