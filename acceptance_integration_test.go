package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"flag"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
)

// Exercise the same process and file boundaries as the release candidate.
// Only this test binary can redirect the CDB SDK to the local fixture.
func TestIntegrationCDBAcceptance(t *testing.T) {
	if os.Getenv("MYSQL_BACKUP_SYNC_INTEGRATION") != "1" {
		t.Skip("requires isolated Docker MySQL and Python with PyYAML")
	}
	if endpoint := os.Getenv("MYSQL_BACKUP_SYNC_ACCEPTANCE_URL"); endpoint != "" {
		u, err := url.Parse(endpoint)
		if err != nil || u.Scheme != "http" || u.Hostname() != "127.0.0.1" || len(os.Args) < 5 {
			t.Fatal("requires local fixture endpoint")
		}
		cmd := cli{in: os.Stdin, out: os.Stdout, errOut: os.Stderr, cdbEndpoint: u}
		if cmd.run(t.Context(), flag.Args()) != 0 {
			t.Fatal("fixture CLI failed")
		}
		return
	}

	src, _ := startFixtureMySQL(t, true)
	_, port := startFixtureMySQL(t, true)
	a := createAcceptanceSource(t, src)
	dump := fixtureCommand(t, "docker", "exec", "-e", "MYSQL_PWD="+fixturePassword, src,
		"mysqldump", "-uroot", "--single-transaction", "--source-data=2", "--set-gtid-purged=ON", "--databases", "cdb_accept18")
	b, stop, gtids, archives := changeAcceptanceSource(t, src)
	logicalAcceptance(t, port, dump, a, b, stop, gtids, archives)
}

func createAcceptanceSource(t *testing.T, src string) string {
	fixtureSQL(t, src, `CREATE DATABASE cdb_accept18;
CREATE TABLE cdb_accept18.probe (id INT PRIMARY KEY, amount INT NOT NULL) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;
INSERT INTO cdb_accept18.probe VALUES (1,10),(2,20)`)
	return fixtureSQL(t, src, acceptanceSnapshot)
}

const acceptanceSnapshot = `SELECT VERSION(),@@GLOBAL.gtid_mode,@@GLOBAL.lower_case_table_names,@@server_uuid;
SHOW CREATE TABLE cdb_accept18.probe;
SELECT COUNT(*) FROM cdb_accept18.probe;
SELECT * FROM cdb_accept18.probe ORDER BY id`

func changeAcceptanceSource(t *testing.T, src string) (string, []string, string, []fixtureArchive) {
	before := fixtureSQL(t, src, "SELECT @@GLOBAL.gtid_executed")
	archives := writeArchives(t, src, `BEGIN;
UPDATE cdb_accept18.probe SET amount=11 WHERE id=1;
DELETE FROM cdb_accept18.probe WHERE id=2;
INSERT INTO cdb_accept18.probe VALUES (3,30); COMMIT`)
	fixtureSQL(t, src, "ALTER TABLE cdb_accept18.probe ADD COLUMN stage INT NOT NULL DEFAULT 7")
	b := fixtureSQL(t, src, acceptanceSnapshot)
	stop := strings.Fields(fixtureSQL(t, src, "SHOW MASTER STATUS"))
	gtids := fixtureSQL(t, src, "SELECT GTID_SUBTRACT(@@GLOBAL.gtid_executed,'"+before+"')")
	archives = append(archives, writeArchives(t, src, "SELECT 1")...)
	return b, stop, gtids, archives
}
func logicalAcceptance(t *testing.T, port int, dump, a, b string, stop []string, gtids string, archives []fixtureArchive) {
	var visible atomic.Int32
	base := serveFixtureArchives(t, dump, archives, &visible, new(atomic.Bool), nil, nil)
	var calls atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-TC-Action") == "DescribeBackups" && calls.Add(1) > 1 {
			a, b := testFullItem(r, dump)[0], testFullItem(r, dump)[0]
			b["BackupId"], b["Name"], b["InternetUrl"] = 2, "new.sql", "http://"+r.Host+"/unexpected"
			cdbList(w, []map[string]any{b, a})
			return
		}
		base.Config.Handler.ServeHTTP(w, r)
	}))
	t.Cleanup(api.Close)
	fx := newFixtureCLI(t, api, nil, port)
	dir := filepath.Dir(fx.config)
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(fx.work, 0o700); err != nil {
		t.Fatal(err)
	}
	makeAcceptancePackage(t, dir)
	fixtureFile(t, filepath.Join(dir, "source-A.tsv"), a+"\n")
	fixtureFile(t, filepath.Join(dir, "source-B.tsv"), b+"\n")
	fixtureFile(t, filepath.Join(dir, "plan.json"), fmt.Sprintf(
		`{"commit":%q,"instance_type":"高可用版","backup_id":1,"backup_name":"fixture.sql","backup_bytes":%d}`, strings.Repeat("a", 40), len(dump)))
	fixtureFile(t, filepath.Join(dir, "boundary.json"), fmt.Sprintf(
		`{"file":%q,"offset":%s,"gtids":%q}`, stop[0], stop[1], gtids))

	run := func(phase string, want int) {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "python3", "-B", "scripts/cdb_acceptance.py", phase,
			"--live", "--dist", dir, "--run-dir", dir)
		cmd.Env = append(os.Environ(), "MYSQL_BACKUP_SYNC_ACCEPTANCE_URL="+api.URL, "ACCEPTANCE_TEST_BINARY="+os.Args[0])
		out, _ := cmd.CombinedOutput()
		if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != want {
			t.Fatalf("%s expected exit %d: %s", phase, want, out)
		}
	}
	run("full", 0)
	visible.Store(1)
	run("replay", 3)
	visible.Store(2)
	run("replay", 0)
	for _, name := range []string{"report.md", "evidence.json"} {
		data, err := os.ReadFile(filepath.Join(dir, "acceptance", name))
		if err != nil || !bytes.Contains(data, []byte("无新归档复跑")) {
			t.Fatal("missing repeat evidence", name)
		}
		for _, raw := range []string{dir, "cdb-fixture", "fixture-signature", fixturePassword, gtids, "CREATE TABLE"} {
			if bytes.Contains(data, []byte(raw)) {
				t.Fatal("private data in", name)
			}
		}
	}
}

func makeAcceptancePackage(t *testing.T, dir string) {
	t.Helper()
	const program = "mysql-backup-sync"
	const wrapper = "#!/bin/sh\nexec \"$ACCEPTANCE_TEST_BINARY\" -test.run='^TestIntegrationCDBAcceptance$' -- \"$@\"\n"
	path := filepath.Join(dir, program)
	if err := os.WriteFile(path, []byte(wrapper), 0o700); err != nil {
		t.Fatal(err)
	}
	var data bytes.Buffer
	z := gzip.NewWriter(&data)
	w := tar.NewWriter(z)
	if err := w.WriteHeader(&tar.Header{Name: program, Mode: 0o700, Size: int64(len(wrapper))}); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte(wrapper)); err != nil {
		t.Fatal(err)
	}
	if w.Close() != nil || z.Close() != nil {
		t.Fatal("fixture archive not closed")
	}
	name := fmt.Sprintf("%s_0.0.0-snapshot-aaaaaaa_%s_%s.tar.gz", program, runtime.GOOS, runtime.GOARCH)
	fixtureFile(t, filepath.Join(dir, name), data.String())
	fixtureFile(t, filepath.Join(dir, "SHA256SUMS"), fmt.Sprintf("%x  %s\n", sha256.Sum256(data.Bytes()), name))
	fixtureFile(t, filepath.Join(dir, "build-info.txt"), "commit "+strings.Repeat("a", 40)+"\nLocal rehearsal only.\n")
}
