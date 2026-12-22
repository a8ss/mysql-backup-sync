package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"
)

const fixturePassword = "mysql-backup-sync-fixture-only"

func startFixtureMySQL(t *testing.T, gtid bool, options ...string) (string, int) {
	t.Helper()
	if os.Getenv("MYSQL_BACKUP_SYNC_INTEGRATION") != "1" {
		t.Skip("set MYSQL_BACKUP_SYNC_INTEGRATION=1 to run the isolated Docker MySQL fixtures")
	}
	mode := "OFF"
	if gtid {
		mode = "ON"
	}
	args := []string{"run", "-d", "--rm", "--label", "mysql-backup-sync=fixture",
		"-p", "127.0.0.1::3306", "-e", "MYSQL_ROOT_PASSWORD=" + fixturePassword, "-e", "MYSQL_ROOT_HOST=%",
		"mysql:8.0", "--server-id=11", "--gtid-mode=" + mode, "--enforce-gtid-consistency=" + mode, "--binlog-format=ROW"}
	id := strings.TrimSpace(fixtureCommand(t, "docker", append(args, options...)...))
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		if output, err := exec.CommandContext(ctx, "docker", "rm", "-f", "-v", id).CombinedOutput(); err != nil {
			t.Errorf("remove fixture: %v: %s", err, output)
		}
	})
	addr := strings.TrimSpace(fixtureCommand(t, "docker", "port", id, "3306/tcp"))
	_, portText, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(portText)
	if err != nil {
		t.Fatal(err)
	}
	waitFixtureMySQL(t, id)
	return id, port
}

func waitFixtureMySQL(t *testing.T, id string) {
	t.Helper()
	for deadline := time.Now().Add(90 * time.Second); time.Now().Before(deadline); {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		out, err := exec.CommandContext(ctx, "docker", "exec", "-e", "MYSQL_PWD="+fixturePassword, id,
			"mysql", "--protocol=TCP", "-h127.0.0.1", "-uroot", "-Nse", "SELECT 1").Output()
		cancel()
		if err == nil && strings.TrimSpace(string(out)) == "1" {
			return
		}
		if running, e := exec.Command("docker", "inspect", "-f", "{{.State.Running}}", id).Output(); e == nil && strings.TrimSpace(string(running)) == "false" {
			break
		}
		time.Sleep(250 * time.Millisecond)
	}
	out, _ := exec.Command("docker", "logs", "--tail=20", id).CombinedOutput()
	t.Fatalf("fixture MySQL did not become ready: %s", strings.ReplaceAll(string(out), fixturePassword, "[redacted]"))
}

func fixtureCommand(t *testing.T, name string, args ...string) string {
	t.Helper()
	if label := os.Getenv("MYSQL_BACKUP_SYNC_FIXTURE_LABEL"); name == "docker" && len(args) > 0 && strings.HasPrefix(label, "mysql-backup-sync.run=") {
		if args[0] == "run" {
			args = append([]string{"run", "--label", label}, args[1:]...)
		} else if args[0] == "volume" && len(args) > 1 && args[1] == "create" {
			args = append([]string{"volume", "create", "--label", label}, args[2:]...)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 180*time.Second)
	defer cancel()
	var stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		tail := out[max(0, len(out)-4096):]
		if !utf8.Valid(tail) {
			tail = nil
		}
		t.Fatalf("fixture command %s: %v\n%s\n%s", name, err, tail, stderr.String())
	}
	return string(out)
}

func fixtureSQL(t *testing.T, id, query string) string {
	t.Helper()
	return strings.TrimSpace(fixtureCommand(t, "docker", "exec", "-e", "MYSQL_PWD="+fixturePassword, id,
		"mysql", "-uroot", "-Nse", query))
}

func fixtureFile(t *testing.T, path, contents string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
}

type fixtureCLI struct {
	cli    cli
	config string
	work   string
	port   int
	out    bytes.Buffer
	stderr bytes.Buffer
}

func newFixtureCLI(t *testing.T, api *httptest.Server, bark *httptest.Server, port int) *fixtureCLI {
	t.Helper()
	dir := t.TempDir()
	creds := filepath.Join(dir, "cdb.yaml")
	defaults := filepath.Join(dir, "mysql.cnf")
	fixtureFile(t, creds, "secret_id: fixture-id\nsecret_key: fixture-secret\n")
	fixtureFile(t, defaults, "[client]\npassword="+fixturePassword+"\n")
	work := filepath.Join(dir, "work")
	config := filepath.Join(dir, "config.yaml")
	text := fmt.Sprintf(`version: 1
source:
  provider: tencent-cdb
  region: ap-guangzhou
  instance_id: cdb-fixture
  credentials_file: %q
target:
  host: 127.0.0.1
  port: %d
  user: root
  mysql_defaults_file: %q
work_dir: %q
`, creds, port, defaults, work)
	if bark != nil {
		key := filepath.Join(dir, "bark-key")
		fixtureFile(t, key, "fixture-device-key\n")
		text += fmt.Sprintf("notifications:\n  bark:\n    server_url: %q\n    device_key_file: %q\n", bark.URL, key)
	}
	fixtureFile(t, config, text)
	endpoint, err := url.Parse(api.URL)
	if err != nil {
		t.Fatal(err)
	}
	fx := &fixtureCLI{config: config, work: work, port: port}
	fx.cli = cli{in: strings.NewReader(""), out: &fx.out, errOut: &fx.stderr, cdbEndpoint: endpoint}
	if bark != nil {
		fx.cli.barkClient = bark.Client()
	}
	return fx
}

func (f *fixtureCLI) run(t *testing.T, wanted int, command string, options ...string) {
	t.Helper()
	f.out.Reset()
	f.stderr.Reset()
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	if code := f.cli.run(ctx, append([]string{command, "--config", f.config}, options...)); code != wanted {
		t.Fatalf("%s exited %d, want %d\nstdout: %s\nstderr: %s", command, code, wanted, &f.out, &f.stderr)
	}
}

func cdbList(w http.ResponseWriter, items []map[string]any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"Response": map[string]any{
		"TotalCount": len(items), "Items": items, "RequestId": "fixture-request",
	}})
}

func testFullItem(r *http.Request, dump string) []map[string]any {
	return []map[string]any{{
		"BackupId": 1, "Name": "fixture.sql", "Type": "logical", "Method": "full", "Status": "SUCCESS",
		"Date": "2026-12-08 12:00:00", "Size": len(dump), "InternetUrl": "http://" + r.Host + "/full",
	}}
}

func TestIntegrationFullRestore(t *testing.T) {
	id, port := startFixtureMySQL(t, false)
	dump := `-- CHANGE REPLICATION SOURCE TO SOURCE_LOG_FILE='binlog.000001', SOURCE_LOG_POS=157;
CREATE DATABASE fixture;
CREATE TABLE fixture.items (id INT PRIMARY KEY, value INT NOT NULL);
INSERT INTO fixture.items VALUES (1, 19);`
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/full":
			_, _ = io.WriteString(w, dump)
		case r.Header.Get("X-TC-Action") == "DescribeBackups":
			cdbList(w, testFullItem(r, dump))
		case r.Header.Get("X-TC-Action") == "DescribeBinlogs":
			cdbList(w, []map[string]any{})
		default:
			http.Error(w, "unexpected fixture request", http.StatusNotImplemented)
		}
	}))
	t.Cleanup(api.Close)
	fx := newFixtureCLI(t, api, nil, port)
	fx.run(t, 0, "doctor")
	fx.run(t, 0, "init")
	if got := fixtureSQL(t, id, "SELECT value FROM fixture.items WHERE id = 1"); got != "19" {
		t.Fatalf("restored value = %q, want 19", got)
	}
	fx.run(t, 0, "status")
	if !strings.Contains(fx.out.String(), "binlog.000001:157") {
		t.Fatalf("missing initial replay position: %s", &fx.out)
	}
}

func TestIntegrationLocalFullRestore(t *testing.T) {
	id, port := startFixtureMySQL(t, false)
	var binlogQueries atomic.Int32
	var unexpectedQueries atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-TC-Action") == "DescribeBinlogs" {
			binlogQueries.Add(1)
			cdbList(w, []map[string]any{})
			return
		}
		unexpectedQueries.Add(1)
		http.Error(w, "only binlog queries are allowed", http.StatusNotImplemented)
	}))
	t.Cleanup(api.Close)
	fx := newFixtureCLI(t, api, nil, port)
	file := filepath.Join(t.TempDir(), "downloaded full backup.sql")
	const sql = `CREATE DATABASE fixture;
CREATE TABLE fixture.items (id INT PRIMARY KEY, value INT NOT NULL);
INSERT INTO fixture.items VALUES (1, 23);`

	fx.run(t, 1, "doctor", "--backup-file", file)
	if !strings.Contains(fx.stderr.String(), "本地全量备份") {
		t.Fatalf("missing file should be reported as a local backup error: %s", &fx.stderr)
	}
	fixtureFile(t, file, sql)
	fx.run(t, 1, "init", "--backup-file", file)
	if got := fixtureSQL(t, id, "SELECT COUNT(*) FROM information_schema.schemata WHERE schema_name = 'fixture'"); got != "0" {
		t.Fatalf("backup with no position was imported: got schema count %q", got)
	}

	dump := "-- CHANGE REPLICATION SOURCE TO SOURCE_LOG_FILE='binlog.000001', SOURCE_LOG_POS=157;\n" + sql
	fixtureFile(t, file, dump)
	fx.run(t, 0, "doctor", "--backup-file", file)
	fx.run(t, 0, "init", "--backup-file", file)
	if got := fixtureSQL(t, id, "SELECT value FROM fixture.items WHERE id = 1"); got != "23" {
		t.Fatalf("restored value = %q, want 23", got)
	}
	fx.run(t, 0, "status")
	if !strings.Contains(fx.out.String(), "binlog.000001:157") {
		t.Fatalf("missing initial replay position: %s", &fx.out)
	}
	if got, err := os.ReadFile(file); err != nil || string(got) != dump {
		t.Fatalf("local backup was changed or removed: %v", err)
	}
	if binlogQueries.Load() == 0 || unexpectedQueries.Load() != 0 {
		t.Fatalf("expected binlog queries only, got %d binlog and %d other queries", binlogQueries.Load(), unexpectedQueries.Load())
	}
}

type fixtureArchive struct {
	name string
	data string
}

func makeArchives(t *testing.T, source string, gtid bool) (string, []fixtureArchive) {
	t.Helper()
	fixtureSQL(t, source, "CREATE DATABASE fixture; CREATE TABLE fixture.items (id INT PRIMARY KEY, value INT NOT NULL) ENGINE=InnoDB; INSERT INTO fixture.items VALUES (1, 19), (2, 27)")
	mode := "OFF"
	if gtid {
		mode = "ON"
	}
	dump := fixtureCommand(t, "docker", "exec", "-e", "MYSQL_PWD="+fixturePassword, source, "mysqldump", "-uroot",
		"--single-transaction", "--source-data=2", "--set-gtid-purged="+mode, "--databases", "fixture")
	archives := writeArchives(t, source,
		"BEGIN; UPDATE fixture.items SET value=value+3 WHERE id=1; UPDATE fixture.items SET value=value+4 WHERE id=1; COMMIT; CREATE TABLE fixture.checks (id INT PRIMARY KEY)",
		"UPDATE fixture.items SET value=value+13 WHERE id=1; DELETE FROM fixture.items WHERE id=2; INSERT INTO fixture.checks VALUES (1)",
	)
	return dump, archives
}

func writeArchives(t *testing.T, source string, queries ...string) []fixtureArchive {
	t.Helper()
	archives := make([]fixtureArchive, 0, len(queries))
	for _, query := range queries {
		status := strings.Fields(fixtureSQL(t, source, "SHOW MASTER STATUS"))
		if len(status) < 2 {
			t.Fatal("fixture binary logging is unavailable")
		}
		fixtureSQL(t, source, query+"; FLUSH BINARY LOGS")
		body := fixtureCommand(t, "docker", "exec", source, "cat", "/var/lib/mysql/"+status[0])
		archives = append(archives, fixtureArchive{status[0], body})
	}
	return archives
}

func serveFixtureArchives(t *testing.T, dump string, archives []fixtureArchive, visible *atomic.Int32, failLists, refreshLink *atomic.Bool,
	serveDownload func(http.ResponseWriter, *http.Request, int, string) bool) *httptest.Server {
	t.Helper()
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Header.Get("X-TC-Action") {
		case "DescribeBackups":
			if dump == "" {
				t.Error("adopting an existing mirror should only query archived binlogs")
				http.Error(w, "only archived binlogs are available", http.StatusNotImplemented)
				return
			}
			cdbList(w, testFullItem(r, dump))
			return
		case "DescribeBinlogs":
			if failLists.Load() {
				http.Error(w, "fixture-secret: simulated service failure", 503)
				return
			}
			items := []map[string]any{}
			signature := "fixture-signature"
			if refreshLink != nil && refreshLink.Load() {
				signature = "fixture-refreshed"
			}
			for i := int(visible.Load()) - 1; i >= 0; i-- {
				a := archives[i]
				items = append(items, map[string]any{
					"Name": "cdb-fixture_binlog_" + a.name, "Size": len(a.data), "Status": "FINISHED",
					"Date":        fmt.Sprintf("2026-12-08 12:00:0%d", i),
					"InternetUrl": fmt.Sprintf("http://%s/archive/%d?signature=%s", r.Host, i, signature),
				})
			}
			cdbList(w, items)
			return
		}
		if r.URL.Path == "/full" {
			if dump == "" {
				t.Error("adopting an existing mirror should not download a full backup")
				http.NotFound(w, r)
				return
			}
			_, _ = io.WriteString(w, dump)
			return
		}
		if suffix, ok := strings.CutPrefix(r.URL.Path, "/archive/"); ok {
			if i, err := strconv.Atoi(suffix); err == nil && i >= 0 && i < len(archives) {
				body := archives[i].data
				if serveDownload == nil || !serveDownload(w, r, i, body) {
					_, _ = io.WriteString(w, body)
				}
				return
			}
		}
		http.Error(w, "unexpected fixture request", http.StatusNotImplemented)
	}))
	t.Cleanup(api.Close)
	return api
}

func TestIntegrationAdoptExistingMirror(t *testing.T) {
	for _, tc := range []struct {
		name string
		gtid bool
	}{
		{"backup-file", true},
		{"backup-position", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source, _ := startFixtureMySQL(t, tc.gtid, "--log-bin=mysql-bin")
			target, port := startFixtureMySQL(t, tc.gtid)
			dump, archives := makeArchives(t, source, tc.gtid)
			if tc.gtid {
				// CDB's object names differ from the source's embedded Rotate events.
				for i := range archives {
					archives[i].name = strings.Replace(archives[i].name, "mysql-bin.", "mysqlbin.", 1)
				}
			}
			meta, err := readLogicalMetadata(strings.NewReader(dump))
			if err != nil {
				t.Fatal(err)
			}
			checkpoint := fmt.Sprintf("%s:%d", meta.Position.File, meta.Position.Offset)
			var visible atomic.Int32
			visible.Store(int32(len(archives)))
			api := serveFixtureArchives(t, "", archives, &visible, new(atomic.Bool), nil, nil)
			fx := newFixtureCLI(t, api, nil, port)

			// Restore the mirror independently of the sync tool.
			fixtureSQL(t, target, dump)
			data := archives[0].data
			inside := int(meta.Position.Offset)
			for inside+19 <= len(data) && data[inside+4] != 19 {
				n := int(binary.LittleEndian.Uint32([]byte(data[inside+9 : inside+13])))
				if n < 19 {
					t.Fatal("bad fixture event")
				}
				inside += n
			}
			if inside+19 > len(data) {
				t.Fatal("expected Table_map")
			}
			fx.run(t, 1, "init", "--adopt", "--backup-position", fmt.Sprintf("%s:%d", meta.Position.File, inside))
			if !strings.Contains(fx.stderr.String(), "事务边界") {
				t.Fatal(fx.stderr.String())
			}
			wrong := fmt.Sprintf("%s:%d", meta.Position.File, len(archives[0].data)+1)
			fx.run(t, 1, "init", "--adopt", "--backup-position", wrong)
			if !strings.Contains(fx.stderr.String(), "回放位点超出 binlog 文件") {
				t.Fatalf("expected rejection of out-of-range position: %s", &fx.stderr)
			}
			fx.run(t, 0, "status")
			if !strings.Contains(fx.out.String(), "尚未初始化") {
				t.Fatalf("invalid position bound the mirror: %s", &fx.out)
			}

			args := []string{"--adopt", "--backup-position", checkpoint}
			if tc.gtid {
				dir := t.TempDir()
				info := filepath.Join(dir, "xtrabackup_binlog_info")
				fixtureFile(t, info, fmt.Sprintf("%s\t%d\t00000000-0000-0000-0000-000000000123:1\n", meta.Position.File, meta.Position.Offset))
				fx.run(t, 1, "init", "--adopt", "--backup-file", info)
				if !strings.Contains(fx.stderr.String(), "目标未记录全量备份的 GTID 集") {
					t.Fatalf("expected rejection of a missing GTID: %s", &fx.stderr)
				}
				fixtureFile(t, info, fmt.Sprintf("%s\t%d\t%s\n", meta.Position.File, meta.Position.Offset, meta.GTIDs))
				fx.run(t, 0, "doctor", "--adopt", "--backup-file", info)
				if !strings.Contains(fx.out.String(), "接管位点 "+checkpoint) {
					t.Fatalf("expected position from xtrabackup_binlog_info: %s", &fx.out)
				}

				input := filepath.Join(dir, "snapshot used for the existing mirror.sql.gz")
				var compressed bytes.Buffer
				writer := gzip.NewWriter(&compressed)
				// This statement would fail if the tool tried to import the dump during adoption.
				_, err := io.WriteString(writer, dump+"\nSIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'adopt imported the dump';\n")
				if err := errors.Join(err, writer.Close()); err != nil {
					t.Fatal(err)
				}
				fixtureFile(t, input, compressed.String())
				args = []string{"--adopt", "--backup-file", input}
			}
			fx.run(t, 0, "doctor", args...)
			fx.run(t, 0, "init", args...)
			fx.run(t, 0, "status")
			if !strings.Contains(fx.out.String(), "回放位点 "+checkpoint) {
				t.Fatalf("initial position = %s, want %s", &fx.out, checkpoint)
			}
			if got := fixtureSQL(t, target, "SELECT value FROM fixture.items WHERE id=1"); got != "19" {
				t.Fatalf("adoption modified the target data, got %q", got)
			}
			fx.run(t, 0, "sync")
			fx.run(t, 0, "status")
			_, tail, ok := strings.Cut(fx.out.String(), "回放位点 ")
			if !ok {
				t.Fatalf("missing replay position after sync: %s", &fx.out)
			}
			position, _, _ := strings.Cut(tail, "\n")
			if position == checkpoint {
				t.Fatalf("sync did not advance the position: %s", &fx.out)
			}
			fx.run(t, 0, "init", args...)
			fx.run(t, 0, "status")
			if !strings.Contains(fx.out.String(), "回放位点 "+position+"\n") {
				t.Fatalf("repeated adoption reset the position: %s", &fx.out)
			}
			fx.run(t, 0, "sync")
			if got := fixtureSQL(t, target, "SELECT value FROM fixture.items WHERE id=1; SELECT COUNT(*) FROM fixture.items; SELECT COUNT(*) FROM fixture.checks"); got != "39\n1\n1" {
				t.Fatalf("incremental result = %q, want 39, 1, 1", got)
			}
		})
	}
}

func shellQuote(value string) string { return "'" + strings.ReplaceAll(value, "'", "'\"'\"'") + "'" }

func interruptAfterFirstArchive(t *testing.T, fx *fixtureCLI, expected int) string {
	t.Helper()
	real, err := exec.LookPath("mysqlbinlog")
	if err != nil {
		t.Fatal(err)
	}
	mysql, err := exec.LookPath("mysql")
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Dir(fx.config)
	trigger := filepath.Join(dir, "interrupt-binlog")
	wrapper := filepath.Join(dir, "mysqlbinlog-fixture")
	script := fmt.Sprintf(`#!/bin/sh
if [ "$1" = "--version" ]; then exec %s --version; fi
if [ -f %s ]; then
  %s "$1" "$2" "$3" "$4" || exit $?
  exec 1>&-
  for attempt in 1 2 3 4 5; do
    value=$(MYSQL_PWD=%s %s --no-defaults --protocol=TCP -h127.0.0.1 -P%d -uroot -Nse 'SELECT value FROM fixture.items WHERE id=1')
    [ "$value" = %d ] && exit 79
    sleep 1
  done
  exit 80
fi
exec %s "$@"
`, shellQuote(real), shellQuote(trigger), shellQuote(real), shellQuote(fixturePassword), shellQuote(mysql), fx.port, expected, shellQuote(real))
	if err := os.WriteFile(wrapper, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(fx.config, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	_, err = fmt.Fprintf(f, "tools:\n  mysqlbinlog: %q\n", wrapper)
	if err = errors.Join(err, f.Close()); err != nil {
		t.Fatal(err)
	}
	fixtureFile(t, trigger, "interrupt")
	return trigger
}

func TestIntegrationGTIDReplayResumesAfterCommittedTransaction(t *testing.T) {
	source, _ := startFixtureMySQL(t, true)
	target, port := startFixtureMySQL(t, true)
	dump, archives := makeArchives(t, source, true)
	var visible atomic.Int32
	var failLists, rejectBark atomic.Bool
	api := serveFixtureArchives(t, dump, archives, &visible, &failLists, nil, nil)
	alerts := make(chan map[string]string, 8)
	bark := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload map[string]string
		if r.Method != "POST" || r.URL.Path != "/push" || json.NewDecoder(r.Body).Decode(&payload) != nil {
			http.Error(w, "unexpected Bark request", 400)
			return
		}
		alerts <- payload
		if rejectBark.Load() {
			_, _ = io.WriteString(w, `{"code":400,"message":"fixture-device-key"}`)
		} else {
			_, _ = io.WriteString(w, `{"code":200}`)
		}
	}))
	t.Cleanup(bark.Close)
	fx := newFixtureCLI(t, api, bark, port)
	fx.run(t, 0, "init")
	trigger := interruptAfterFirstArchive(t, fx, 26)
	visible.Store(int32(len(archives)))
	fx.run(t, 1, "sync")
	if got := fixtureSQL(t, target, "SELECT value FROM fixture.items WHERE id=1"); got != "26" {
		t.Fatalf("first archive should have committed before interruption, got %q", got)
	}
	select {
	case alert := <-alerts:
		body := alert["body"]
		if alert["device_key"] != "fixture-device-key" || alert["group"] != "mysql-backup-sync" || !strings.Contains(body, "回放 binlog") || strings.Contains(body, "fixture-device-key") {
			t.Fatal("Bark alert omitted the replay stage or exposed a credential")
		}
	default:
		t.Fatal("failed replay did not notify Bark")
	}
	fx.run(t, 0, "status")
	if !strings.Contains(fx.out.String(), "待确认回放") {
		t.Fatal("interrupted replay did not leave a pending batch")
	}
	if err := os.Remove(trigger); err != nil {
		t.Fatal(err)
	}
	fx.run(t, 0, "sync")
	if got := fixtureSQL(t, target, "SELECT value FROM fixture.items WHERE id=1; SELECT COUNT(*) FROM fixture.items; SELECT COUNT(*) FROM fixture.checks"); got != "39\n1\n1" {
		t.Fatalf("resumed insert, update, delete and DDL = %q, want 39, 1, 1", got)
	}
	fx.run(t, 0, "sync")
	if len(alerts) != 0 {
		t.Fatal("successful replay should not send an alert")
	}
	failLists.Store(true)
	rejectBark.Store(true)
	fx.run(t, 1, "sync")
	if len(alerts) != 1 || !strings.Contains(fx.stderr.String(), "DescribeBinlogs") || strings.Contains(fx.stderr.String(), "fixture-secret") {
		t.Fatal("Bark rejection changed the original error, leaked details, or triggered duplicate notifications")
	}
	files, err := filepath.Glob(filepath.Join(fx.work, "logs", "*.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	var barkRejected bool
	for _, path := range files {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		log := string(data)
		barkRejected = barkRejected || strings.Contains(log, "Bark 推送失败")
		for _, forbidden := range []string{fixturePassword, "fixture-secret", "fixture-device-key", "fixture-signature"} {
			if strings.Contains(log, forbidden) {
				t.Fatal("execution log contains fixture credentials or a signed URL")
			}
		}
	}
	if !barkRejected {
		t.Fatal("Bark rejection must be recorded in the execution log")
	}
}

func TestIntegrationFilePositionAndDownloadResume(t *testing.T) {
	source, _ := startFixtureMySQL(t, false)
	target, port := startFixtureMySQL(t, false)
	dump, archives := makeArchives(t, source, false)
	archives = append(archives, writeArchives(t, source,
		"UPDATE fixture.items SET value=value+5 WHERE id=1",
		"UPDATE fixture.items SET value=value+11 WHERE id=1",
	)...)
	var visible atomic.Int32
	var failLists, healed, rangeSeen, refreshLink atomic.Bool
	var initialRequests atomic.Int32
	api := serveFixtureArchives(t, dump, archives, &visible, &failLists, &refreshLink, func(w http.ResponseWriter, r *http.Request, i int, body string) bool {
		if i != 0 {
			return false
		}
		part := len(body) / 2
		if !healed.Load() {
			if initialRequests.Add(1) == 1 {
				w.Header().Set("Content-Length", strconv.Itoa(len(body)))
				_, _ = io.WriteString(w, body[:part])
			} else {
				http.Error(w, "fixture temporarily unavailable", 503)
			}
			return true
		}
		if r.URL.Query().Get("signature") != "fixture-refreshed" {
			refreshLink.Store(true)
			http.Error(w, "fixture download link expired", 403)
			return true
		}
		if r.Header.Get("Range") == fmt.Sprintf("bytes=%d-", part) {
			rangeSeen.Store(true)
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", part, len(body)-1, len(body)))
			w.WriteHeader(206)
			_, _ = io.WriteString(w, body[part:])
			return true
		}
		return false
	})
	fx := newFixtureCLI(t, api, nil, port)
	fx.run(t, 0, "init")
	visible.Store(2)
	fx.run(t, 1, "sync")
	if got := initialRequests.Load(); got != 3 {
		t.Fatalf("download attempts = %d, want 3", got)
	}
	if got := fixtureSQL(t, target, "SELECT value FROM fixture.items WHERE id=1"); got != "19" {
		t.Fatalf("interrupted download must not start replay, got %q", got)
	}
	healed.Store(true)
	fx.run(t, 0, "sync")
	if !rangeSeen.Load() {
		t.Fatal("next run did not request the remaining bytes")
	}
	fx.run(t, 0, "sync")
	if got := fixtureSQL(t, target, "SELECT value FROM fixture.items WHERE id=1; SELECT COUNT(*) FROM fixture.items; SELECT COUNT(*) FROM fixture.checks"); got != "39\n1\n1" {
		t.Fatalf("file-position replay result = %q, want 39, 1, 1", got)
	}
	fx.run(t, 0, "status")
	if !strings.Contains(fx.out.String(), "可清理 cdb-fixture_binlog_"+archives[0].name) || strings.Contains(fx.out.String(), "可清理 cdb-fixture_binlog_"+archives[1].name) {
		t.Fatalf("unexpected cleanup candidates: %s", &fx.out)
	}
	fx.run(t, 0, "cleanup", "--dry-run", "--keep-last", "0")
	if !strings.Contains(fx.out.String(), "共 1 个归档") {
		t.Fatal("preview must protect current archive")
	}
	trigger := interruptAfterFirstArchive(t, fx, 44)
	visible.Store(4)
	fx.run(t, 1, "sync")
	if err := os.Remove(trigger); err != nil {
		t.Fatal(err)
	}
	fx.run(t, 1, "sync")
	if !strings.Contains(fx.stderr.String(), "提交范围无法核实") {
		t.Fatalf("expected unresolved file-position replay: %s", &fx.stderr)
	}
	if got := fixtureSQL(t, target, "SELECT value FROM fixture.items WHERE id=1"); got != "44" {
		t.Fatalf("unknown commit must not be replayed, got value %q", got)
	}
}
