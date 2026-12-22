package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func TestCacheEvidence(t *testing.T) {
	for _, kind := range []string{"logical", "binlog"} {
		t.Run(kind, func(t *testing.T) {
			ctx := context.Background()
			var calls atomic.Int32
			j := fixtureJob(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/file" {
					calls.Add(1)
					io.WriteString(w, "data")
					return
				}
				cdbList(w, nil)
			})
			file := artifact{Kind: kind, Name: "binlog.000001", Size: 4, URL: j.cli.cdbEndpoint.String() + "/file?signature=secret"}
			path, err := j.download(ctx, file)
			if err != nil {
				t.Fatal(err)
			}
			index := indexPath(path, file)
			rec, err := os.ReadFile(index)
			if err != nil || strings.Contains(string(rec), "secret") || !strings.Contains(string(rec), "sha256") {
				t.Fatal("unsafe index", err)
			}
			logs, err := j.availableLogs(ctx)
			if err != nil || len(logs) != map[string]int{"logical": 0, "binlog": 1}[kind] {
				t.Fatal(logs, err)
			}
			file.URL = ""
			if _, err := j.download(ctx, file); err != nil {
				t.Fatal(err)
			}
			for _, bad := range []string{"{", fmt.Sprintf("{\"kind\":%q,\"name\":%q,\"size\":4}", kind, file.Name)} {
				fixtureFile(t, index, bad)
				if _, err := j.download(ctx, file); err == nil {
					t.Fatal("trusted old index")
				}
			}
			fixtureFile(t, index, string(rec))
			fixtureFile(t, path, "Data")
			if _, err := j.download(ctx, file); err == nil {
				t.Fatal("accepted equal-length corruption")
			}
			if calls.Load() != 1 {
				t.Fatal(calls.Load())
			}
		})
	}
}
func TestPendingCacheTamper(t *testing.T) {
	ctx := context.Background()
	j := fixtureJob(t, func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "data") })
	mockTarget(t, j)
	file := artifact{Kind: "binlog", Name: "binlog.000001", Size: 4, URL: j.cli.cdbEndpoint.String()}
	path, err := j.download(ctx, file)
	if err != nil {
		t.Fatal(err)
	}
	fixtureFile(t, path, "Data")
	pos := position{File: file.Name, Offset: 4}
	j.state.TargetUUID = testSID
	j.state.GTID = true
	j.state.Position = pos
	j.state.Pending = &batch{Start: pos, End: position{File: file.Name, Offset: 100}, Files: []artifact{file}, GTIDs: testSID + ":1", Resumable: true}
	if err := saveState(j.cfg, j.state); err != nil {
		t.Fatal(err)
	}
	if err := j.sync(ctx); err == nil || !strings.Contains(err.Error(), "SHA256") {
		t.Fatal(err)
	}
	s, err := readState(j.cfg)
	if err != nil || s.Pending == nil || s.Position != pos {
		t.Fatal(s, err)
	}
	body, _ := os.ReadFile(filepath.Join(j.cfg.WorkDir, "import"))
	if !strings.HasPrefix(string(body), "SELECT GTID_SUBSET") || strings.Count(string(body), "\n") != 1 {
		t.Fatal("unexpected target write")
	}
}
func TestPartialCacheEvidence(t *testing.T) {
	for _, broken := range []bool{true, false} {
		j := fixtureJob(t, func(w http.ResponseWriter, r *http.Request) {
			if broken {
				if r.Header.Get("Range") != "" {
					t.Error("trusted damaged part")
				}
				io.WriteString(w, "data")
				return
			}
			if r.Header.Get("Range") != "bytes=2-" {
				t.Error("expected resume")
			}
			w.Header().Set("Content-Range", "bytes 2-3/4")
			w.WriteHeader(206)
			io.WriteString(w, "ta")
		})
		file := artifact{Kind: "binlog", Name: "binlog.000001", Size: 4, URL: j.cli.cdbEndpoint.String()}
		path := artifactPath(j.cfg, file)
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		fixtureFile(t, path+".part", "da")
		if err := writeChecksum(path+".part", path+".json", file, false); err != nil {
			t.Fatal(err)
		}
		if broken {
			fixtureFile(t, path+".part", "XX")
		}
		if _, err := j.download(context.Background(), file); err != nil {
			t.Fatal(err)
		}
		body, _ := os.ReadFile(path)
		if string(body) != "data" {
			t.Fatal("bad bytes")
		}
	}
}
