package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func inventoryFixture(t *testing.T) *job {
	j := fixtureJob(t, nil)
	j.state.TargetUUID = testSID
	j.state.Position = position{File: "binlog.000004", Offset: 40, Next: "binlog.000005"}
	if err := os.MkdirAll(filepath.Join(j.cfg.WorkDir, "downloads"), 0700); err != nil {
		t.Fatal(err)
	}
	for n := 1; n <= 4; n++ {
		f := artifact{Name: fmt.Sprintf("cdb-fixture_binlog_binlog.%06d", n), Kind: "binlog", Size: int64(n * 10)}
		cacheSample(t, j.cfg, f)
		j.state.Applied = append(j.state.Applied, f)
	}
	if err := saveState(j.cfg, j.state); err != nil {
		t.Fatal(err)
	}
	return j
}
func cacheSample(t *testing.T, cfg config, f artifact) string {
	t.Helper()
	path := artifactPath(cfg, f)
	fixtureFile(t, path, strings.Repeat("x", int(f.Size)))
	if err := writeChecksum(path, indexPath(path, f), f, true); err != nil {
		t.Fatal(err)
	}
	return path
}
func TestStorageInventory(t *testing.T) {
	j := inventoryFixture(t)
	root := j.cfg.WorkDir
	cacheSample(t, j.cfg, artifact{Kind: "logical", Name: "full.sql", Size: 12})
	for name, n := range map[string]int{"restore-a/file": 11, "downloads/x.part": 3, "logs/x": 2, "unknown": 9} {
		path := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		fixtureFile(t, path, strings.Repeat("x", n))
	}
	before := snapshotTree(t, root)
	out := j.cli.out.(*bytes.Buffer)
	if err := j.cli.showStatus(j.cfg, true); err != nil {
		t.Fatal(err)
	}
	var v statusView
	if err := json.Unmarshal(out.Bytes(), &v); err != nil || strings.Contains(out.String(), "cdb-fixture") {
		t.Fatal(err, out)
	}
	var metadata int64
	for path := range before {
		if strings.HasSuffix(path, ".json") || strings.HasSuffix(path, ".full") {
			st, _ := os.Stat(path)
			metadata += st.Size()
		}
	}
	want := map[string]usage{"full": {1, 12}, "binlog": {4, 100}, "partial": {1, 3}, "restore": {1, 11}, "logs": {1, 2}, "metadata": {6, metadata}, "other": {1, 9}}
	if !v.Storage.Complete || !reflect.DeepEqual(v.Storage.Categories, want) || v.WorkBytes != metadata+137 || v.Storage.Candidates != (usage{3, 60}) {
		t.Fatal(v.Storage, v.WorkBytes, metadata)
	}
	out.Reset()
	if err := j.cli.status(j.cfg); err != nil || !strings.Contains(out.String(), "候选归档 3 个，预计可回收 60 字节") || strings.Count(out.String(), "可清理 ") != 3 {
		t.Fatal(err, out)
	}
	if !reflect.DeepEqual(before, snapshotTree(t, root)) {
		t.Fatal("status changed files")
	}
	extra := j.state.Applied[0]
	extra.Date = "conflict"
	cacheSample(t, j.cfg, extra)
	p := artifact{Kind: "binlog", Name: "binlog.000005", Size: 30}
	cacheSample(t, j.cfg, p)
	j.state.Pending = &batch{Files: []artifact{p}, Start: position{File: p.Name, Offset: 4}, End: position{File: p.Name, Offset: 30}}
	if err := saveState(j.cfg, j.state); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(t.TempDir(), filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	fixtureFile(t, artifactPath(j.cfg, j.state.Applied[1])+".json", "{}")
	_, inv, err := inspectWorkspace(j.cfg)
	if err != nil || inv.Complete || inv.Candidates != (usage{1, 30}) {
		t.Fatal(err, inv)
	}
	seen := map[string]bool{}
	for _, d := range inv.Archives {
		seen[d.Reason] = true
	}
	for _, r := range []string{"unverified", "pending", "current", "ambiguous", "unapplied"} {
		if !seen[r] {
			t.Fatal(r, seen)
		}
	}
	fixtureFile(t, artifactPath(j.cfg, p), "short")
	if inv.stable(j.cfg) == nil {
		t.Fatal("missed a change")
	}
	dir := t.TempDir()
	if err := os.Symlink(statePath(j.cfg), filepath.Join(dir, "state.json")); err != nil {
		t.Fatal(err)
	}
	j.cfg.WorkDir = dir
	if _, _, err := inspectWorkspace(j.cfg); err == nil {
		t.Fatal("followed external state")
	}
}
