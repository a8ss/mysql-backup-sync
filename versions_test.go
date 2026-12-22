package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestCompatibility(t *testing.T) {
	ctx := context.Background()
	j := restoreFixture(t)
	wrong := j.cfg.Tools.MySQLBinlog
	if err := j.verifyTools(ctx, "", tool{"mysql", &wrong}); err == nil {
		t.Fatal("mysqlbinlog mistaken for mysql")
	}
	if err := j.checkTools(ctx, false, "8.0", false, false); err != nil {
		t.Fatal(err)
	}
	if err := j.checkTools(ctx, false, "8.4", false, false); err == nil {
		t.Fatal("accepted conflicting version")
	}
	for _, bad := range []string{"echo unknown", "echo mysqlbinlog Ver 10.1.2 MariaDB", "echo mysqlbinlog Ver 8.4.0"} {
		j.cfg.Tools.MySQLBinlog = fakeTool(t, j.cfg.WorkDir, "mysqlbinlog", bad)
		if err := j.checkTools(ctx, false, "", false, false); err == nil {
			t.Fatal("accepted bad tool")
		}
	}
	j = restoreFixture(t)
	if err := j.checkTools(ctx, true, "8.0", false, false); err != nil {
		t.Fatal(err)
	}
	if err := j.checkTargetVersion("8.4.2"); err == nil {
		t.Fatal("older client")
	}
	if err := j.checkTargetVersion("8.0.41"); err != nil {
		t.Fatal(err)
	}
	if err := j.checkSourceVersion("8.4.0"); err == nil {
		t.Fatal("older target")
	}
	var out bytes.Buffer
	j.cli.out = &out
	if err := j.checkSourceVersion(""); err != nil || !strings.Contains(out.String(), "SELECT VERSION") {
		t.Fatal(err)
	}
	fixtureFile(t, j.backupFile, "-- Server version 8.4.1\n"+testDump)
	if err := j.init(ctx); err == nil {
		t.Fatal("incompatible source")
	}
	if _, err := os.Stat(filepath.Join(j.cfg.WorkDir, "import")); !os.IsNotExist(err) {
		t.Fatal("target changed")
	}
	j.versions["xtrabackup"] = "8.4"
	if err := j.checkSourceVersion("8.0.41"); err == nil {
		t.Fatal("wrong physical series")
	}
	if err := j.checkTools(ctx, false, "", false, false); err != nil {
		t.Fatal(err)
	}
}
func TestInstallationFailures(t *testing.T) {
	for _, mode := range []string{"absent", "failed", "wrong"} {
		t.Run(mode, func(t *testing.T) {
			j := restoreFixture(t)
			j.cfg.Tools.MySQL = ""
			j.cfg.Tools.MySQLBinlog = ""
			dir := t.TempDir()
			t.Setenv("PATH", dir)
			if mode != "absent" {
				script := "exit 17"
				if mode == "wrong" {
					script = "for t in mysql mysqlbinlog; do printf '#!/bin/sh\\necho %s Ver 8.4.1\\n' \"$t\" > \"$PATH/$t\"; /bin/chmod 700 \"$PATH/$t\"; done"
				}
				switch runtime.GOOS {
				case "darwin":
					fakeTool(t, dir, "brew", "if [ \"$1\" = --prefix ]; then echo \"$PATH\"; exit; fi\n"+script)
				case "linux":
					fakeTool(t, dir, "apt-cache", "echo 'Candidate: 8.0.40'")
					fakeTool(t, dir, "apt-get", "if [ \"$1\" = -s ]; then exit 0; fi\n"+script)
					fakeTool(t, dir, "sudo", script)
				}
			}
			before, _ := os.ReadFile(j.configPath)
			err := j.doctor(context.Background(), true, "8.0")
			if err == nil || mode == "wrong" && !strings.Contains(err.Error(), "指定系列") {
				t.Fatal(err)
			}
			after, _ := os.ReadFile(j.configPath)
			if !bytes.Equal(before, after) {
				t.Fatal("config changed")
			}
			if _, err := os.Stat(filepath.Join(j.cfg.WorkDir, "import")); !os.IsNotExist(err) {
				t.Fatal("target changed")
			}
		})
	}
}
