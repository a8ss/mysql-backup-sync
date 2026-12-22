package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestIntegrationPhysicalRestore(t *testing.T) {
	if os.Getenv("MYSQL_BACKUP_SYNC_PHYSICAL_INTEGRATION") != "1" {
		t.Skip("set MYSQL_BACKUP_SYNC_PHYSICAL_INTEGRATION=1 to exercise Percona in Docker")
	}
	dir := t.TempDir()
	source, _ := startFixtureMySQL(t, true)
	fixtureSQL(t, source, "CREATE DATABASE fixture; CREATE TABLE fixture.items (id INT PRIMARY KEY, value INT NOT NULL) ENGINE=InnoDB; INSERT INTO fixture.items VALUES (1, 19)")
	const percona = "percona/percona-xtrabackup:8.0"
	archive := fixtureCommand(t, "docker", "run", "--rm", "--user", "0:0", "--network", "container:"+source,
		"--volumes-from", source+":ro", "--entrypoint", "xtrabackup", percona,
		"--backup", "--stream=xbstream", "--compress=zstd", "--host=127.0.0.1", "--user=root", "--password="+fixturePassword,
		"--datadir=/var/lib/mysql", "--target-dir=/tmp/fixture-backup")
	fixtureFile(t, filepath.Join(dir, "full.xb"), archive)
	// The restored data dictionary needs the same case sensitivity as the source.
	volume := strings.TrimSpace(fixtureCommand(t, "docker", "volume", "create", "--label", "mysql-backup-sync=fixture"))
	t.Cleanup(func() { fixtureCommand(t, "docker", "volume", "rm", volume) })
	restoreMount := volume + ":/restore"
	build := func(image string) string {
		arch := strings.TrimSpace(fixtureCommand(t, "docker", "image", "inspect", "--format", "{{.Architecture}}", image))
		binary := "fixture-" + arch
		if _, err := os.Stat(filepath.Join(dir, binary)); os.IsNotExist(err) {
			fixtureCommand(t, "env", "GOOS=linux", "GOARCH="+arch, "CGO_ENABLED=0", "go", "test", "-c", "-o", filepath.Join(dir, binary), ".")
		}
		return "/fixture/" + binary
	}
	restoreBinary := build(percona)
	mount := dir + ":/fixture"
	fixtureCommand(t, "docker", "run", "--rm", "--user", "0:0", "-v", mount, "-v", restoreMount,
		"--tmpfs", "/limited:rw,size=1m",
		"-e", "MYSQL_BACKUP_SYNC_PHYSICAL_STAGE=copy", "--entrypoint", restoreBinary, percona,
		"-test.run", "^TestPhysicalFixtureStage$", "-test.v")
	// Keep a stopped container until Cleanup so startup failures retain diagnostics.
	target := strings.TrimSpace(fixtureCommand(t, "docker", "run", "-d", "--label", "mysql-backup-sync=fixture",
		"-v", mount, "-v", restoreMount, "mysql:8.0", "--datadir=/restore/target-data", "--server-id=91", "--gtid-mode=ON", "--enforce-gtid-consistency=ON"))
	t.Cleanup(func() { fixtureCommand(t, "docker", "rm", "-f", "-v", target) })
	waitFixtureMySQL(t, target)
	fixtureCommand(t, "docker", "exec", "-u", "0:0", "-e", "MYSQL_BACKUP_SYNC_PHYSICAL_STAGE=verify", target,
		build("mysql:8.0"), "-test.run", "^TestPhysicalFixtureStage$", "-test.v")
	if got := fixtureSQL(t, target, "SELECT value FROM fixture.items WHERE id=1"); got != "19" {
		t.Fatalf("physical restore recovered %q, want 19", got)
	}
}

func TestPhysicalFixtureStage(t *testing.T) {
	stage := os.Getenv("MYSQL_BACKUP_SYNC_PHYSICAL_STAGE")
	if stage != "copy" && stage != "verify" {
		t.Skip("executed inside the physical recovery Docker fixtures")
	}
	const dir = "/restore"
	archive := "/fixture/full.xb"
	info, err := os.Stat(archive)
	if err != nil {
		t.Fatal(err)
	}
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/full":
			http.ServeFile(w, r, archive)
		case r.Header.Get("X-TC-Action") == "DescribeBackups":
			cdbList(w, []map[string]any{{"BackupId": 2, "Name": "full.xb", "Type": "physical", "Method": "full", "Status": "SUCCESS",
				"Date": "2026-12-08 12:00:00", "Size": info.Size(), "InternetUrl": "http://" + r.Host + "/full"}})
		case r.Header.Get("X-TC-Action") == "DescribeBinlogs":
			cdbList(w, []map[string]any{})
		default:
			http.Error(w, "unexpected physical fixture request", 501)
		}
	}))
	t.Cleanup(api.Close)
	endpoint, err := url.Parse(api.URL)
	if err != nil {
		t.Fatal(err)
	}
	fx := &fixtureCLI{config: filepath.Join(dir, "physical.yaml"), work: filepath.Join(dir, "work")}
	fx.cli = cli{in: strings.NewReader(""), out: &fx.out, errOut: &fx.stderr, cdbEndpoint: endpoint}
	if stage == "copy" {
		if err := os.Mkdir("/restore/target-data", 0700); err != nil {
			t.Fatal(err)
		}
		creds := filepath.Join(dir, "cdb.yaml")
		defaults := filepath.Join(dir, "mysql.cnf")
		fixtureFile(t, creds, "secret_id: fixture-id\nsecret_key: fixture-secret\n")
		fixtureFile(t, defaults, "[client]\npassword="+fixturePassword+"\n")
		fixtureFile(t, fx.config, fmt.Sprintf(`version: 1
source:
  provider: tencent-cdb
  region: ap-guangzhou
  instance_id: cdb-fixture
  credentials_file: %q
target:
  host: 127.0.0.1
  port: 3306
  user: root
  mysql_defaults_file: %q
work_dir: %q
restore:
  datadir: /restore/target-data
`, creds, defaults, fx.work))
		t.Run("copy-space", func(t *testing.T) {
			// Only this disposable mount is capacity-limited. Simulate a free-space
			// race after the last check and let real XtraBackup hit the limit.
			fault := fx.jobForTest(t)
			fault.cfg.WorkDir = t.TempDir()
			fault.cfg.Restore.DataDir = "/limited"
			before, e := freeSpace("/limited")
			if e != nil || before.free > 1<<20 {
				t.Fatal("missing isolated tmpfs", e)
			}
			fault.probeSpace = func(path string) (diskSpace, error) {
				if path == "/limited" {
					return diskSpace{device: before.device, free: 1 << 40}, nil
				}
				return freeSpace(path)
			}
			if e := fault.init(t.Context()); e == nil || fault.stage != "复制物理备份" {
				t.Fatal(fault.stage, e)
			}
			after, e := freeSpace("/limited")
			if e != nil || after.free >= before.free {
				t.Fatal("expected partial copy", after, e)
			}
			fault.state, e = readState(fault.cfg)
			if e != nil || fault.state.Restoring == nil || fault.state.Restoring.Copied || fault.state.TargetUUID != "" {
				t.Fatal("lost restore evidence", e)
			}
			if err := fault.cli.status(fault.cfg); err != nil || !strings.Contains(fx.out.String(), "未完成") {
				t.Fatal("missing recovery guidance", err)
			}
			if err := fault.init(t.Context()); err == nil || !strings.Contains(err.Error(), "新工作目录") {
				t.Fatal("repeated copy", err)
			}
		})
	}
	fx.run(t, 0, "init")
	if stage == "copy" && !strings.Contains(fx.out.String(), "已复制物理备份") {
		t.Fatalf("physical copy did not reach the startup checkpoint: %s", &fx.out)
	}
	if stage == "verify" {
		fx.run(t, 0, "status")
		if !strings.Contains(fx.out.String(), "回放位点 binlog.") {
			t.Fatalf("missing initial physical replay checkpoint: %s", &fx.out)
		}
	}
}
