package main

import (
	"context"
	"crypto/md5"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const testSID = "abcdefab-1234-5678-9abc-123456789abc"
const testDump = "-- CHANGE REPLICATION SOURCE TO SOURCE_LOG_FILE='binlog.000001', SOURCE_LOG_POS=157;\nCREATE DATABASE fixture;"

func fixtureJob(t *testing.T, handler http.HandlerFunc) *job {
	t.Helper()
	api := httptest.NewServer(handler)
	t.Cleanup(api.Close)
	fx := newFixtureCLI(t, api, nil, 3307)
	cfg, err := readConfig(fx.config)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.MkdirAll(cfg.WorkDir, 0700); err != nil {
		t.Fatal(err)
	}
	state, err := readState(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return &job{cli: fx.cli, cfg: cfg, configPath: fx.config, state: state, log: slog.New(slog.NewTextHandler(io.Discard, nil)), client: api.Client(), retries: 2}
}

func fakeTool(t *testing.T, dir, name, script string) string {
	t.Helper()
	f := filepath.Join(dir, name)
	if err := os.WriteFile(f, []byte("#!/bin/sh\n"+script+"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	return f
}

func mockTarget(t *testing.T, j *job) {
	j.cfg.Tools.MySQL = fakeTool(t, j.cfg.WorkDir, "mysql", `
case "$*" in
 *--version*) echo 'mysql Ver 8.0.40';;
 *--execute*) printf 'abcdefab-1234-5678-9abc-123456789abc\t/tmp/test\t8.0.40\tON\t0\n';;
 *) cat >> "$(dirname "$0")/import";;
esac`)
	j.cfg.Tools.MySQLBinlog = fakeTool(t, j.cfg.WorkDir, "mysqlbinlog", "echo 'mysqlbinlog Ver 8.0.40'")
}
func TestConflictingCloudChecksums(t *testing.T) {
	j := fixtureJob(t, func(w http.ResponseWriter, r *http.Request) {
		a, b := testFullItem(r, testDump)[0], testFullItem(r, testDump)[0]
		a["MD5"], b["MD5"] = strings.Repeat("a", 32), strings.Repeat("b", 32)
		cdbList(w, []map[string]any{a, b})
	})
	if _, err := j.backup(t.Context()); err == nil || !strings.Contains(err.Error(), "冲突") {
		t.Fatal(err)
	}
}

func TestCloudFullChecks(t *testing.T) {
	for _, scenario := range []string{"good", "corrupt", "invalid", "missing", "conflict", "encrypted", "no-position"} {
		t.Run(scenario, func(t *testing.T) {
			body := testDump
			if scenario == "conflict" {
				body += "\nSET @@GLOBAL.GTID_PURGED='" + testSID + ":1';"
			}
			if scenario == "no-position" {
				body = "CREATE DATABASE fixture;"
			}
			j := fixtureJob(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/full" {
					if scenario == "corrupt" {
						io.WriteString(w, body[:len(body)-1]+"!")
					} else {
						io.WriteString(w, body)
					}
					return
				}
				if r.Header.Get("X-TC-Action") == "DescribeBinlogs" {
					cdbList(w, nil)
					return
				}
				item := testFullItem(r, body)[0]
				item["ExecutedGTIDSet"] = testSID + ":2"
				item["MD5"] = fmt.Sprintf("%X", md5.Sum([]byte(body)))
				switch scenario {
				case "encrypted":
					item["EncryptionFlag"] = "on"
				case "missing":
					delete(item, "MD5")
				case "invalid":
					item["MD5"] = "broken"
				}
				items := []map[string]any{item}
				for k, v := range map[string]string{"Status": "RUNNING", "Method": "partial", "EncryptionFlag": "on"} {
					other := testFullItem(r, body)[0]
					other["BackupId"] = 3
					other[k] = v
					other["InternetUrl"] = "http://" + r.Host + "/bad"
					items = append(items, other)
				}
				cdbList(w, items)
			})
			mockTarget(t, j)
			success := scenario == "good" || scenario == "missing"
			err := j.init(context.Background())
			if (err == nil) != success {
				t.Fatalf("init: %v", err)
			}
			if scenario == "corrupt" && j.init(context.Background()) == nil {
				t.Fatal("corrupt part reused")
			}
			got, err := os.ReadFile(filepath.Join(j.cfg.WorkDir, "import"))
			if success && (err != nil || string(got) != body) || !success && !os.IsNotExist(err) {
				t.Fatalf("import: %q %v", got, err)
			}
			s, err := readState(j.cfg)
			if err != nil || (s.Position.Offset == 157) != success {
				t.Fatalf("position: %v %v", s, err)
			}
		})
	}
}
func TestFullResumeIntegrity(t *testing.T) {
	for _, changed := range []bool{false, true} {
		t.Run(fmt.Sprint(changed), func(t *testing.T) {
			j := fixtureJob(t, func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/old":
					w.WriteHeader(403)
				case "/full":
					if r.Header.Get("Range") != "bytes=2-" {
						t.Error("missing range")
					}
					w.Header().Set("Content-Range", "bytes 2-3/4")
					w.WriteHeader(206)
					io.WriteString(w, "cd")
				default:
					item := testFullItem(r, "abcd")[0]
					item["MD5"] = fmt.Sprintf("%x", md5.Sum([]byte("abcd")))
					if changed {
						item["MD5"] = fmt.Sprintf("%x", md5.Sum([]byte("abce")))
					}
					cdbList(w, []map[string]any{item})
				}
			})
			f, err := j.backup(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			f.MD5 = fmt.Sprintf("%x", md5.Sum([]byte("abcd")))
			f.URL = strings.TrimSuffix(f.URL, "full") + "old"
			path := artifactPath(j.cfg, f)
			if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
				t.Fatal(err)
			}
			fixtureFile(t, path+".part", "ab")
			_, err = j.download(context.Background(), f)
			if changed {
				if err == nil || !strings.Contains(err.Error(), "校验信息") {
					t.Fatal(err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			got, _ := os.ReadFile(path)
			if string(got) != "abcd" {
				t.Fatal("bytes")
			}
			fixtureFile(t, path, "abce")
			if _, err = j.download(context.Background(), f); err == nil {
				t.Fatal("bad cache")
			}
		})
	}
	if !sameGTIDs(testSID+":1-4", strings.ToUpper(testSID)+":3-4:1-2") {
		t.Fatal("set order")
	}
}
