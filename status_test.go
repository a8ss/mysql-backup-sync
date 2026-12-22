package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func snapshotTree(t *testing.T, dir string) map[string][32]byte {
	t.Helper()
	files := map[string][32]byte{}
	err := filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if os.IsNotExist(err) && path == dir {
			return nil
		}
		if err != nil {
			return err
		}
		var b []byte
		if d.Type().IsRegular() {
			b, err = os.ReadFile(path)
		}
		files[path] = sha256.Sum256(b)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}
func TestStatusJSON(t *testing.T) {
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { t.Error("cloud") }))
	defer api.Close()
	for _, phase := range []string{"uninitialized", "interrupted", "awaiting_target", "initialized", "pending", "broken", "source", "config"} {
		t.Run(phase, func(t *testing.T) {
			fx := newFixtureCLI(t, api, nil, 3307)
			cfg, _ := readConfig(fx.config)
			s, _ := readState(cfg)
			pos := position{File: "cdb-fixture_binlog_binlog.000001", Offset: 4, Next: "cdb-fixture_binlog_binlog.000002"}
			code := 0
			switch phase {
			case "config":
				fixtureFile(t, fx.config, "invalid")
				code = 1
			case "source":
				s.Source = "other"
				code = 1
			case "broken":
				code = 1
			case "interrupted":
				s.Restoring = &restoreProgress{Kind: "logical"}
			case "awaiting_target":
				s.Restoring = &restoreProgress{Kind: "physical", Copied: true, Position: pos, DataDir: "/private"}
			case "initialized", "pending":
				s.TargetUUID = testSID
				s.Position = pos
				s.Last = &result{Time: time.Unix(40, 0).UTC(), Command: "sync", Outcome: "failed", Log: "/private/secret"}
				if phase == "pending" {
					s.Position = position{File: "binlog.000001", Offset: 4}
					s.Pending = &batch{Start: s.Position, End: position{File: "binlog.000001", Offset: 100}, Files: []artifact{{Name: pos.File, Kind: "binlog", Size: 100}}, GTIDs: "sensitive"}
				}
			}
			if phase != "uninitialized" && phase != "config" {
				if err := os.MkdirAll(fx.work, 0700); err != nil {
					t.Fatal(err)
				}
				if err := saveState(cfg, s); err != nil {
					t.Fatal(err)
				}
				if phase == "broken" {
					fixtureFile(t, statePath(cfg), "{")
				}
			}
			before := snapshotTree(t, filepath.Dir(fx.config))
			fx.run(t, code, "status", "--json")
			for _, x := range []string{testSID, "cdb-fixture", "private", "secret", "sensitive", fx.work} {
				if strings.Contains(fx.out.String()+fx.stderr.String(), x) {
					t.Fatal("leak")
				}
			}
			if code == 0 {
				var view map[string]any
				if json.Unmarshal(fx.out.Bytes(), &view) != nil || view["version"] != float64(1) || view["phase"] != phase || view["work_bytes"] == nil {
					t.Fatal(fx.out.String())
				}
				if (view["pending"] != nil) != (s.Pending != nil) || (view["position"] != nil) != (s.TargetUUID != "") {
					t.Fatal(view)
				}
				if phase == "initialized" && (view["position"].(map[string]any)["next"] != "binlog.000002" || view["last"].(map[string]any)["outcome"] != "failed") {
					t.Fatal(view)
				}
			} else if fx.out.Len() != 0 {
				t.Fatal("partial JSON")
			}
			fx.run(t, code, "status")
			if code == 0 && (!bytes.Contains(fx.out.Bytes(), []byte("工作目录占用")) || s.Last != nil && !strings.Contains(fx.out.String(), "sync failed")) {
				t.Fatal(fx.out.String())
			}
			if !reflect.DeepEqual(before, snapshotTree(t, filepath.Dir(fx.config))) {
				t.Fatal("status wrote files")
			}
		})
	}
}
