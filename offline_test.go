package main

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestOfflineConfig(t *testing.T) {
	j := restoreFixture(t)
	data, err := os.ReadFile(j.configPath)
	if err != nil {
		t.Fatal(err)
	}
	for name, s := range map[string]string{
		"ok":       string(data),
		"unknown":  string(data) + "new_field: fixture-secret\n",
		"two":      string(data) + "---\nversion: 1\n",
		"remote":   strings.Replace(string(data), "127.0.0.1", "192.0.2.5", 1),
		"relative": strings.Replace(string(data), j.cfg.WorkDir, "relative", 1),
	} {
		t.Run(name, func(t *testing.T) {
			fixtureFile(t, j.configPath, s)
			_, err := readConfig(j.configPath)
			if (err == nil) != (name == "ok") || err != nil && strings.Contains(err.Error(), "fixture-secret") {
				t.Fatal("unexpected config result")
			}
		})
	}
	if _, err := readSecret(j.cfg.Source.CredentialsFile); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(j.cfg.Source.CredentialsFile, 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := readSecret(j.cfg.Source.CredentialsFile); err == nil || strings.Contains(err.Error(), "fixture-secret") {
		t.Fatal("permissions or redaction")
	}
}
func TestOfflinePositions(t *testing.T) {
	for value, ok := range map[string]bool{"mysql-bin.000001:4": true, "wrong": false, "a:9": false, "bin.1:3": false, "bin.1:-5": false, "bin.1:18446744073709551616": false} {
		if _, err := parseBackupPosition(value); (err == nil) != ok {
			t.Fatal(value)
		}
	}
	for _, tc := range []struct {
		name, body string
		gzip, ok   bool
	}{
		{"a.sql", testDump, false, true}, {"b.sql", "SELECT 1", false, false},
		{"ok.gz", testDump, true, true}, {"bad.gz", "no metadata", true, false},
		{"truncated.gz", "\x1f\x8b", false, false},
		{"xtrabackup_binlog_info", "binlog.000001 157 " + testSID + ":1-4", false, true},
		{"xtrabackup_binlog_info", "binlog.000001", false, false},
		{"xtrabackup_binlog_info", "binlog.000001 0", false, false},
		{"xtrabackup_binlog_info", "binlog.000001 157 " + testSID + ":1-", false, false},
		{"cut.sql", testDump + "\nSET @@GLOBAL.GTID_PURGED='" + testSID + ":1-", false, false},
	} {
		j := job{backupFile: filepath.Join(t.TempDir(), tc.name)}
		if tc.gzip {
			var b bytes.Buffer
			gz := gzip.NewWriter(&b)
			if _, err := gz.Write([]byte(tc.body)); err != nil {
				t.Fatal(err)
			}
			if err := gz.Close(); err != nil {
				t.Fatal(err)
			}
			tc.body = b.String()
		}
		fixtureFile(t, j.backupFile, tc.body)
		got, err := j.adoptionMetadata()
		if (err == nil) != tc.ok || tc.ok && got.Position.Offset != 157 {
			t.Errorf("%s %v: %v", tc.name, tc.ok, err)
		}
	}
	if got, ok := normalizedGTIDs(testSID + ":7-8:2-3:1:3-5:7"); !ok || got != testSID+":1-5:7-8" {
		t.Fatal(got)
	}
	if _, err := previousGTIDs([]byte{1, 0, 0, 0, 0, 0, 0, 0, 3}); err == nil {
		t.Fatal("accepted cut header")
	}
}
func TestOfflineState(t *testing.T) {
	j := restoreFixture(t)
	empty := *j.state
	if empty.Source == "" || empty.Version != 1 || empty.TargetUUID != "" {
		t.Fatal(empty)
	}
	pos := position{File: "mysql-bin.000001", Offset: 4}
	ok := empty
	ok.TargetUUID = testSID
	ok.Position = pos
	if err := saveState(j.cfg, &ok); err != nil {
		t.Fatal(err)
	}
	got, err := readState(j.cfg)
	if err != nil || got.Position != pos || got.TargetUUID != testSID {
		t.Fatal(got, err)
	}
	for _, name := range []string{"version", "source", "json", "pending", "offset", "wrong-start"} {
		t.Run(name, func(t *testing.T) {
			s := ok
			switch name {
			case "version":
				s.Version = 99
			case "source":
				s.Source += "x"
			case "pending":
				s.Pending = &batch{}
			case "offset":
				s.Position.Offset = 1
			case "wrong-start":
				s.Pending = &batch{Start: position{File: pos.File, Offset: 5}, End: position{File: pos.File, Offset: 25}, Files: []artifact{{Kind: "binlog", Name: pos.File, Size: 25}}}
			}
			data, err := json.Marshal(s)
			if err != nil {
				t.Fatal(err)
			}
			if name == "json" {
				data = data[:len(data)-1]
			}
			fixtureFile(t, statePath(j.cfg), string(data))
			if _, err := readState(j.cfg); err == nil {
				t.Fatal("accepted invalid state")
			}
			if code := j.cli.run(t.Context(), []string{"sync", "--config", j.configPath}); code != 1 {
				t.Fatal(code)
			}
			after, err := os.ReadFile(statePath(j.cfg))
			if err != nil || !bytes.Equal(after, data) {
				t.Fatal("invalid state overwritten")
			}
		})
	}
}
func TestOfflineLock(t *testing.T) {
	dir := t.TempDir()
	acquire := func(path string) *os.File {
		f, err := tryLock(path)
		if err != nil || f == nil {
			t.Fatal(err)
		}
		return f
	}
	a := acquire(dir)
	if b, e := tryLock(dir); e != nil || b != nil {
		t.Fatal("double lock")
	}
	acquire(t.TempDir()).Close()
	a.Close()
	acquire(dir).Close()
}
