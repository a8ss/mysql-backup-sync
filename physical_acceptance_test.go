package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
)

const acceptanceImage = "percona/percona-xtrabackup:8.0"

// Run the real CLI and Python runner inside the tool image on both sides
// of the DBA handoff. Only the disposable data volume survives the copy.
func TestIntegrationPhysicalCDBAcceptance(t *testing.T) {
	if os.Getenv("MYSQL_BACKUP_SYNC_PHYSICAL_INTEGRATION") != "1" {
		t.Skip("requires isolated Docker XtraBackup")
	}
	dir := t.TempDir()
	src, _ := startFixtureMySQL(t, true)
	a := createAcceptanceSource(t, src)
	archive := fixtureCommand(t, "docker", "run", "--rm", "--user", "0:0", "--network", "container:"+src,
		"--volumes-from", src+":ro", "--entrypoint", "xtrabackup", acceptanceImage,
		"--backup", "--stream=xbstream", "--compress=zstd", "--host=127.0.0.1", "--user=root", "--password="+fixturePassword,
		"--datadir=/var/lib/mysql", "--target-dir=/tmp/fixture-backup")
	fixtureFile(t, filepath.Join(dir, "full.xb"), archive)
	b, stop, gtids, archives := changeAcceptanceSource(t, src)
	fixtureFile(t, filepath.Join(dir, "source-A.tsv"), a+"\n")
	fixtureFile(t, filepath.Join(dir, "source-B.tsv"), b+"\n")
	fixtureFile(t, filepath.Join(dir, "boundary.json"), fmt.Sprintf(`{"file":%q,"offset":%s,"gtids":%q}`, stop[0], stop[1], gtids))
	for i, f := range archives {
		fixtureFile(t, filepath.Join(dir, fmt.Sprint(i)+".name"), f.name)
		fixtureFile(t, filepath.Join(dir, fmt.Sprint(i)+".data"), f.data)
	}
	// PyYAML can run without its optional native extension. Do not mount the host environment.
	fixtureCommand(t, "python3", "-B", "-c", `import pathlib, sys, shutil, yaml
d=pathlib.Path(sys.argv[1])
(d/"yaml").mkdir()
for src in pathlib.Path(yaml.__file__).parent.glob("*.py"):
    shutil.copyfile(src,d/"yaml"/src.name)
shutil.copyfile("scripts/cdb_acceptance.py",d/"cdb_acceptance.py")`, dir)
	arch := strings.TrimSpace(fixtureCommand(t, "docker", "image", "inspect", "--format", "{{.Architecture}}", acceptanceImage))
	fixtureCommand(t, "env", "GOOS=linux", "GOARCH="+arch, "CGO_ENABLED=0", "go", "test", "-c", "-o", filepath.Join(dir, "fixture"), ".")
	volume := strings.TrimSpace(fixtureCommand(t, "docker", "volume", "create", "--label", "mysql-backup-sync=fixture"))
	t.Cleanup(func() { fixtureCommand(t, "docker", "volume", "rm", volume) })
	mount := volume + ":/restore"
	run := func(stage, net string) {
		t.Helper()
		result := fixtureCommand(t, "docker", "run", "--rm", "--user", "0:0", "--network", net,
			"-v", dir+":/fixture:ro", "-v", mount, "-e", "MYSQL_BACKUP_SYNC_INTEGRATION=1", "-e", "MYSQL_BACKUP_SYNC_PHYSICAL_STAGE=accept-"+stage,
			"--entrypoint", "/fixture/fixture", acceptanceImage, "-test.run", "^TestPhysicalAcceptanceStage$", "-test.v")
		if !strings.Contains(result, "--- PASS: TestPhysicalAcceptanceStage") || !strings.Contains(result, "validated "+stage) {
			t.Fatal("physical stage missing", stage)
		}
		t.Log(strings.TrimSpace(result))
	}
	run("copy", "none")
	target := strings.TrimSpace(fixtureCommand(t, "docker", "run", "-d", "--network", "none", "--label", "mysql-backup-sync=fixture",
		"-v", mount, "mysql:8.0", "--datadir=/restore/target-data", "--server-id=91", "--gtid-mode=ON", "--enforce-gtid-consistency=ON"))
	t.Cleanup(func() { fixtureCommand(t, "docker", "rm", "-f", "-v", target) })
	waitFixtureMySQL(t, target)
	run("verify", "container:"+target)
	if got := fixtureSQL(t, target, "SELECT * FROM cdb_accept18.probe ORDER BY id"); got != "1\t11\t7\n3\t30\t7" {
		t.Fatal("physical final rows differ")
	}
}

func TestPhysicalAcceptanceStage(t *testing.T) {
	stage := os.Getenv("MYSQL_BACKUP_SYNC_PHYSICAL_STAGE")
	if runtime.GOOS != "linux" || stage != "accept-copy" && stage != "accept-verify" {
		t.Skip("only inside the isolated physical fixture")
	}
	const root = "/restore/run"
	const data = "/restore/target-data"
	read := func(path string) string {
		t.Helper()
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	size, err := os.Stat("/fixture/full.xb")
	if err != nil {
		t.Fatal(err)
	}
	var list []fixtureArchive
	for i := 0; i < 2; i++ {
		p := fmt.Sprintf("/fixture/%d", i)
		list = append(list, fixtureArchive{read(p + ".name"), read(p + ".data")})
	}
	var visible atomic.Int32
	logs := serveFixtureArchives(t, "", list, &visible, new(atomic.Bool), nil, nil)
	var downloads atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Header.Get("X-TC-Action") == "DescribeBackups":
			cdbList(w, []map[string]any{{"BackupId": 2, "Name": "full.xb", "Type": "physical", "Method": "full", "Status": "SUCCESS", "Size": size.Size(), "Date": "2026-12-08 12:00:00", "InternetUrl": "http://" + r.Host + "/full"}})
		case r.URL.Path == "/full":
			downloads.Add(1)
			http.ServeFile(w, r, "/fixture/full.xb")
		default:
			logs.Config.Handler.ServeHTTP(w, r)
		}
	}))
	defer api.Close()
	if stage == "accept-copy" {
		for _, dir := range []string{root, root + "/work", data, "/restore/wrong"} {
			if err := os.Mkdir(dir, 0700); err != nil {
				t.Fatal(err)
			}
		}
		makeAcceptancePackage(t, root)
		for _, name := range []string{"source-A.tsv", "source-B.tsv", "boundary.json"} {
			fixtureFile(t, root+"/"+name, read("/fixture/"+name))
		}
		fixtureFile(t, root+"/plan.json", fmt.Sprintf(`{"commit":%q,"instance_type":"高可用版","backup_id":2,"backup_name":"full.xb","backup_bytes":%d}`, strings.Repeat("a", 40), size.Size()))
		fixtureFile(t, root+"/cloud.yaml", "secret_id: fixture-id\nsecret_key: fixture-secret\n")
		fixtureFile(t, root+"/mysql.cnf", "[client]\npassword="+fixturePassword+"\n")
		fixtureFile(t, root+"/config.yaml", `version: 1
source:
  provider: tencent-cdb
  region: ap-guangzhou
  instance_id: cdb-fixture
  credentials_file: /restore/run/cloud.yaml
target:
  host: 127.0.0.1
  port: 3306
  user: root
  mysql_defaults_file: /restore/run/mysql.cnf
restore:
  datadir: /restore/target-data
work_dir: /restore/run/work
`)
	}
	invoke := func(phase string, exit int) string {
		t.Helper()
		python, err := exec.LookPath("python3.12")
		if err != nil {
			python = "python3"
		}
		cmd := exec.CommandContext(t.Context(), python, "-B", "/fixture/cdb_acceptance.py", phase, "--live", "--run-dir", root, "--dist", root)
		cmd.Env = append(os.Environ(), "MYSQL_BACKUP_SYNC_ACCEPTANCE_URL="+api.URL, "ACCEPTANCE_TEST_BINARY="+os.Args[0])
		out, _ := cmd.CombinedOutput()
		if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != exit {
			t.Fatalf("expected %s exit %d: %s", phase, exit, out)
		}
		return string(out)
	}
	check := func(want string) {
		t.Helper()
		for _, name := range []string{"report.md", "evidence.json"} {
			body := read(root + "/acceptance/" + name)
			if !strings.Contains(body, want) || !strings.Contains(body, "演练") {
				t.Fatal("stage or rehearsal marker missing")
			}
			for _, x := range []string{"/restore/", "/fixture/", "cdb-fixture", fixturePassword, "fixture-secret", "CREATE TABLE", "fixture-signature"} {
				if strings.Contains(body, x) {
					t.Fatal("private value in report")
				}
			}
		}
	}
	if stage == "accept-copy" {
		invoke("full", 3)
		check("物理备份已复制")
		if downloads.Load() != 2 {
			t.Fatal("expected probe and full download")
		}
		t.Log("validated copy")
		return
	}
	initial := read(root + "/work/state.json")
	packages, err := filepath.Glob(root + "/*.tar.gz")
	if err != nil || len(packages) != 1 {
		t.Fatal("candidate package missing")
	}
	original := read(packages[0])
	fixtureFile(t, packages[0], original+"changed")
	if !strings.Contains(invoke("full", 1), "SHA256") || read(root+"/work/state.json") != initial {
		t.Fatal("replaced package accepted")
	}
	fixtureFile(t, packages[0], original)
	for _, tc := range []struct{ file, from, to string }{{"config.yaml", data, "/restore/wrong"}, {"config.yaml", root + "/work", "/restore/wrong"}, {"build-info.txt", strings.Repeat("a", 40), strings.Repeat("b", 40)}} {
		path := root + "/" + tc.file
		prev := read(path)
		fixtureFile(t, path, strings.Replace(prev, tc.from, tc.to, 1))
		if !strings.Contains(invoke("full", 1), "变更") {
			t.Fatal("did not reject changed binding", tc.file)
		}
		fixtureFile(t, path, prev)
		if read(root+"/work/state.json") != initial {
			t.Fatal("negative case affected state")
		}
	}
	invoke("full", 0)
	check("基线 A")
	if downloads.Load() != 0 {
		t.Fatal("repeated copy")
	}
	visible.Store(2)
	invoke("replay", 0)
	check("无新归档复跑")
	var record struct {
		Stage       string
		Facts       map[string]any
		Environment map[string]any
	}
	if json.Unmarshal([]byte(read(root+"/acceptance/evidence.json")), &record) != nil || record.Stage != "verified" || record.Facts["gtid_subset"] != true || record.Facts["repeat_unchanged"] != true {
		t.Fatal("missing GTID or repeat evidence")
	}
	traces, _ := filepath.Glob(root + "/work/logs/*-init-*.jsonl")
	if len(traces) != 2 {
		t.Fatal("unexpected initialization count")
	}
	t.Log("validated verify", record.Environment["目标 MySQL"], record.Environment["xtrabackup"], record.Environment["mysqlbinlog"])
}
