package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func testPrompts(j *job, input string) prompts {
	return prompts{input: bufio.NewReader(strings.NewReader(input)), out: j.cli.out}
}
func TestPinBackup(t *testing.T) {
	for _, scenario := range []string{"setup", "explicit", "changed", "missing", "encrypted", "running", "mode", "conflict", "refresh"} {
		t.Run(scenario, func(t *testing.T) {
			count := 0
			j := fixtureJob(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/other" {
					t.Error("downloaded other")
					w.WriteHeader(404)
					return
				}
				if r.URL.Path == "/full" {
					if scenario == "refresh" && r.Header.Get("Range") == "" {
						w.WriteHeader(403)
						return
					}
					io.WriteString(w, testDump)
					return
				}
				if r.Header.Get("X-TC-Action") == "DescribeBinlogs" {
					cdbList(w, nil)
					return
				}
				var query struct{ Offset int }
				json.NewDecoder(r.Body).Decode(&query)
				a, b := testFullItem(r, testDump)[0], testFullItem(r, testDump)[0]
				b["BackupId"], b["InternetUrl"] = 2, "http://"+r.Host+"/other"
				if query.Offset == 0 {
					count++
					if count == 1 && scenario != "explicit" {
						cdbList(w, []map[string]any{a})
						return
					}
				} else {
					switch scenario {
					case "missing":
						cdbList(w, nil)
						return
					case "encrypted":
						a["EncryptionFlag"] = "on"
					case "running":
						a["Status"] = "RUNNING"
					case "mode":
						a["Type"] = "physical"
					case "conflict":
						b["BackupId"] = 1
						b["Name"] = "other"
						cdbList(w, []map[string]any{a, b})
						return
					case "changed":
						a["MD5"] = strings.Repeat("0", 32)
					case "refresh":
						if count > 2 {
							a["Size"] = 200
						}
					}
					b = a
				}
				data, _ := json.Marshal(b)
				fmt.Fprintf(w, `{"Response":{"TotalCount":2,"Items":[%s]}}`, data)
			})
			mockTarget(t, j)
			if scenario == "explicit" {
				j.backupID = 1
			}
			err := j.setupWithPrompts(t.Context(), "", testPrompts(j, "1\nyes\nno\n"))
			ok := scenario == "explicit" || scenario == "setup"
			got, e := os.ReadFile(filepath.Join(j.cfg.WorkDir, "import"))
			if ok != (err == nil) || ok && (string(got) != testDump || j.state.BackupID != 1 || j.state.Position.Offset != 157) || !ok && (!os.IsNotExist(e) || j.state.Position.Offset != 0) {
				t.Fatalf("%v, %v, %s", err, j.state, j.cli.out)
			}
			if !strings.Contains(j.cli.out.(*bytes.Buffer).String(), "候选备份 ID 1") {
				t.Fatal("candidate")
			}
		})
	}
}
func TestPinFlags(t *testing.T) {
	j := fixtureJob(t, func(w http.ResponseWriter, r *http.Request) { t.Error("unexpected request") })
	for _, flags := range []string{"--backup-id=", "--backup-id -1", "--backup-id 0", "--backup-id 9223372036854775808", "--backup-id 1 --backup-file x", "--backup-id 1 --adopt", "--backup-id 1 --backup-position binlog.000001:4"} {
		if j.cli.run(t.Context(), append([]string{"init"}, strings.Fields(flags)...)) != 2 {
			t.Error(flags)
		}
	}
	j.state.BackupID = 1
	pos := position{File: "binlog.000001", Offset: 4}
	for _, copied := range []bool{false, true} {
		j.state.TargetUUID = testSID
		j.state.Position = pos
		if copied {
			j.state.TargetUUID = ""
			j.state.Position = position{}
			j.state.Restoring = &restoreProgress{Copied: true, DataDir: "/fixture", Position: pos}
		}
		if err := saveState(j.cfg, j.state); err != nil {
			t.Fatal(err)
		}
		if j.cli.run(t.Context(), []string{"init", "--config", j.configPath, "--backup-id", "2"}) != 1 {
			t.Fatal("reinitialized")
		}
		s, e := readState(j.cfg)
		if e != nil || s.BackupID != 1 || s.Position != j.state.Position || (s.Restoring != nil) != copied {
			t.Fatal(s, e)
		}
	}
}
