package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestSyncHistory(t *testing.T) {
	j := restoreFixture(t)
	t1 := time.Unix(1000, 0).UTC()
	t2 := t1.Add(time.Minute)
	now := t1
	j.cli.clock = func() time.Time { return now }
	ctx := t.Context()
	if err := j.init(ctx); err != nil {
		t.Fatal(err)
	}
	if j.state.LastSync != nil || j.state.LastAdvance != nil {
		t.Fatal("init history")
	}
	// Simulate a persisted batch whose transactions the mirror can confirm.
	event := uint32(900)
	p := &batch{EventUnix: &event, Start: j.state.Position, End: position{File: j.state.Position.File, Offset: 200, Next: "binlog.000002"}, Files: []artifact{{Name: j.state.Position.File, Size: 200, Kind: "binlog"}}, Resumable: true, GTIDs: testSID + ":1"}
	j.state.GTID = true
	j.state.Pending = p
	if err := saveState(j.cfg, j.state); err != nil {
		t.Fatal(err)
	}
	j.writeState = func(config, *state) error { return syscall.ENOSPC }
	if j.commitBatch(p) == nil || j.state.LastAdvance != nil {
		t.Fatal("early publication")
	}
	var err error
	j.state, err = readState(j.cfg)
	if err != nil || j.state.Position != p.Start || j.state.Pending == nil || j.state.EventUnix != nil || j.state.LastAdvance != nil {
		t.Fatal(err, j.state)
	}
	j.writeState = nil
	body, _ := os.ReadFile(j.cfg.Tools.MySQL)
	fakeTool(t, j.cfg.WorkDir, "mysql", strings.Replace(string(body), "*) cat >>", "*) echo 1; cat >>", 1))
	if err = j.sync(ctx); err != nil {
		t.Fatal(err)
	}
	if j.state.Pending != nil || j.state.EventUnix == nil || *j.state.EventUnix != event || j.state.Position != p.End || !j.state.LastAdvance.Equal(t1) || !j.state.LastSync.Equal(t1) {
		t.Fatal(j.state)
	}
	now = t2
	if err = j.setupWithPrompts(ctx, "", testPrompts(j, "no\n")); err != nil {
		t.Fatal(err)
	}
	now = t2.Add(time.Hour)
	if err = j.doctor(ctx, false, ""); err != nil {
		t.Fatal(err)
	}
	lock, err := tryLock(j.cfg.WorkDir)
	if err != nil || lock == nil {
		t.Fatal(err)
	}
	if j.cli.run(ctx, []string{"sync", "--config", j.configPath}) != 0 {
		t.Fatal("lock skip")
	}
	lock.Close()
	j.cfg.Tools.MySQL = "/not-present"
	if err = j.sync(ctx); err == nil {
		t.Fatal("expected error")
	}
	s, err := readState(j.cfg)
	if err != nil || !s.LastSync.Equal(t2) || !s.LastAdvance.Equal(t1) {
		t.Fatal(s, err)
	}
	out := j.cli.out.(*bytes.Buffer)
	out.Reset()
	if err = j.cli.status(j.cfg); err != nil || !strings.Contains(out.String(), displayTime(&t1)) || !strings.Contains(out.String(), displayTime(&t2)) {
		t.Fatal(err, out)
	}
	out.Reset()
	var v statusView
	if err = j.cli.showStatus(j.cfg, true); err != nil || json.Unmarshal(out.Bytes(), &v) != nil || !v.LastSync.Equal(t2) || !v.LastAdvance.Equal(t1) {
		t.Fatal(err, out)
	}
	sql, _ := os.ReadFile(filepath.Join(j.cfg.WorkDir, "import"))
	if strings.Count(string(sql), "GTID_SUBSET") != 1 || strings.Count(string(sql), "CREATE DATABASE") != 1 {
		t.Fatal("unexpected writes")
	}
}
