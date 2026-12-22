package main

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func restoreFixture(t *testing.T) *job {
	j := fixtureJob(t, func(w http.ResponseWriter, r *http.Request) { cdbList(w, nil) })
	mockTarget(t, j)
	j.backupFile = filepath.Join(j.cfg.WorkDir, "full.sql")
	fixtureFile(t, j.backupFile, testDump)
	return j
}

func TestRestoreInterruption(t *testing.T) {
	ctx := context.Background()
	for _, stage := range []string{"marker", "import", "commit", "copy", "copy-commit"} {
		t.Run(stage, func(t *testing.T) {
			j := restoreFixture(t)
			j.writeState = func(c config, s *state) error {
				if stage == "marker" || stage == "commit" && s.TargetUUID != "" || stage == "copy-commit" && s.Restoring != nil && s.Restoring.Copied {
					return syscall.ENOSPC
				}
				return saveState(c, s)
			}
			var err error
			if strings.HasPrefix(stage, "copy") {
				script := "echo copied >> \"$(dirname \"$0\")/import\""
				if stage == "copy" {
					script += "; exit 1"
				}
				j.cfg.Tools.XtraBackup = fakeTool(t, j.cfg.WorkDir, "xb", script)
				err = j.copyPhysical(ctx, t.TempDir(), restoreProgress{Position: position{File: "log.1", Offset: 4}, DataDir: t.TempDir()})
			} else {
				if stage == "import" {
					s, _ := os.ReadFile(j.cfg.Tools.MySQL)
					fakeTool(t, j.cfg.WorkDir, "mysql", strings.Replace(string(s), "/import\";;", "/import\"; exit 1;;", 1))
				}
				err = j.init(ctx)
			}
			if err == nil {
				t.Fatal("expected interruption")
			}
			path := filepath.Join(j.cfg.WorkDir, "import")
			before, e := os.ReadFile(path)
			if stage == "marker" {
				if !os.IsNotExist(e) || !errors.Is(err, syscall.ENOSPC) {
					t.Fatal(e, err)
				}
				return
			}
			if e != nil || len(before) == 0 {
				t.Fatal(e)
			}
			j.state, e = readState(j.cfg)
			if e != nil || j.state.TargetUUID != "" || j.state.Restoring == nil || j.state.Restoring.Copied {
				t.Fatal(j.state, e)
			}
			var out bytes.Buffer
			j.cli.out = &out
			if err := j.cli.status(j.cfg); err != nil || !strings.Contains(out.String(), "未完成") {
				t.Fatal(out.String(), err)
			}
			j.writeState = nil
			for _, action := range []func() error{func() error { return j.init(ctx) }, func() error { return j.setup(ctx, "") }, func() error { return j.sync(ctx) }, func() error { j.adopt = true; return j.init(ctx) }} {
				if e := action(); e == nil || !strings.Contains(e.Error(), "新工作目录") {
					t.Fatal(e)
				}
			}
			after, _ := os.ReadFile(path)
			if !bytes.Equal(before, after) {
				t.Fatal("target written twice")
			}
		})
	}
}
func TestPhysicalRecheckV1(t *testing.T) {
	j := restoreFixture(t)
	meta := restoreProgress{Position: position{File: "bin.000001", Offset: 4}, Copied: true, DataDir: "/tmp/test"}
	var out bytes.Buffer
	j.cli.out = &out
	for _, bad := range []restoreProgress{{DataDir: "/wrong"}, {Endpoint: "127.0.0.1:111"}, {TargetUUID: "mismatch"}} {
		m := meta
		if bad.DataDir != "" {
			m.DataDir = bad.DataDir
		}
		m.Endpoint = bad.Endpoint
		m.TargetUUID = bad.TargetUUID
		j.cfg.Restore.DataDir = m.DataDir
		if err := j.recordRestore(m); err != nil {
			t.Fatal(err)
		}
		if err := j.init(context.Background()); err == nil {
			t.Fatal("accepted wrong target")
		}
	}
	j.cfg.Restore.DataDir = meta.DataDir
	if err := j.recordRestore(meta); err != nil {
		t.Fatal(err)
	}
	if err := j.cli.status(j.cfg); err != nil || !strings.Contains(out.String(), "等待启动") {
		t.Fatal(out.String(), err)
	}
	var err error
	j.state, err = readState(j.cfg)
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err = j.init(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if j.state.Restoring != nil || j.state.TargetUUID != testSID {
		t.Fatal(j.state)
	}
}
