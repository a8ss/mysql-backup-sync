package main

import (
	"bytes"
	"context"
	"reflect"
	"strings"
	"testing"
)

func TestCleanupPreview(t *testing.T) {
	for _, tc := range []struct {
		flags string
		code  int
		want  string
	}{
		{"--dry-run --keep-last 1", 0, "共 2 个归档，预计回收 30 字节"},
		{"--dry-run --keep-last 0", 0, "共 3 个归档，预计回收 60 字节"},
		{"--dry-run --keep-last 8", 0, "共 0 个归档，预计回收 0 字节"},
		{"--dry-run", 2, ""}, {"--keep-last 0", 2, ""}, {"--dry-run --keep-last -1", 2, ""}, {"--dry-run --keep-last bad", 2, ""}, {"--dry-run=false --keep-last 1", 2, ""},
	} {
		j := inventoryFixture(t)
		out := j.cli.out.(*bytes.Buffer)
		args := append([]string{"cleanup", "--config", j.configPath}, strings.Fields(tc.flags)...)
		before := snapshotTree(t, j.cfg.WorkDir)
		first := ""
		for i := 0; i < 2; i++ {
			out.Reset()
			if code := j.cli.run(t.Context(), args); code != tc.code || !strings.Contains(out.String(), tc.want) || i == 1 && first != out.String() {
				t.Fatal(tc, code, out)
			}
			first = out.String()
			if code := tc.code; code == 0 && (!strings.Contains(first, "保留 binlog.000004 当前位点") || !strings.Contains(first, "只读")) {
				t.Fatal(first)
			}
		}
		if !reflect.DeepEqual(before, snapshotTree(t, j.cfg.WorkDir)) {
			t.Fatal("wrote files")
		}
	}
	for _, mode := range []string{"corrupt", "index", "pending", "restoring", "busy", "cancel"} {
		t.Run(mode, func(t *testing.T) {
			j := inventoryFixture(t)
			path := artifactPath(j.cfg, j.state.Applied[0])
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			switch mode {
			case "corrupt":
				fixtureFile(t, path, strings.Repeat("z", 10))
			case "index":
				fixtureFile(t, path+".json", "{}")
			case "pending":
				j.state.Pending = &batch{Start: position{File: "binlog.000005", Offset: 4}, End: position{File: "binlog.000005", Offset: 30}, Files: []artifact{{Name: "binlog.000005", Kind: "binlog", Size: 30}}}
			case "restoring":
				j.state.TargetUUID = ""
				j.state.Applied = nil
				j.state.Position = position{}
				j.state.Restoring = &restoreProgress{Kind: "logical"}
			case "busy":
				lock, err := tryLock(j.cfg.WorkDir)
				if err != nil || lock == nil {
					t.Fatal(err)
				}
				defer lock.Close()
			case "cancel":
				cancel()
			}
			if err := saveState(j.cfg, j.state); err != nil {
				t.Fatal(err)
			}
			before := snapshotTree(t, j.cfg.WorkDir)
			if j.cli.run(ctx, []string{"cleanup", "--config", j.configPath, "--dry-run", "--keep-last", "0"}) != 1 || j.cli.out.(*bytes.Buffer).Len() != 0 || j.cli.errOut.(*bytes.Buffer).Len() == 0 {
				t.Fatal("expected refusal")
			}
			if !reflect.DeepEqual(before, snapshotTree(t, j.cfg.WorkDir)) {
				t.Fatal("wrote files")
			}
		})
	}
}
