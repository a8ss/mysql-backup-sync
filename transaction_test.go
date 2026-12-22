package main

import (
	"context"
	"encoding/binary"
	"net/http"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func TestDeferredBoundaryCheck(t *testing.T) {
	start := "\xfebin" + sampleEvent(15, "v4") + sampleQuery("BEGIN")
	data := start + sampleEvent(19, "table") + sampleEvent(16, "12345678")
	var ready atomic.Bool
	j := fixtureJob(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/binlog" {
			w.Write([]byte(data))
			return
		}
		if !ready.Load() {
			cdbList(w, nil)
			return
		}
		cdbList(w, []map[string]any{{"Name": "binlog.000001", "Size": len(data), "Status": "SUCCESS", "InternetUrl": "http://" + r.Host + "/binlog"}})
	})
	mockTarget(t, j)
	ctx := context.Background()
	j.adopt = true
	j.adoptAt = position{File: "binlog.000001", Offset: uint64(len(start))}
	if err := j.init(ctx); err != nil {
		t.Fatal(err)
	}
	if err := j.sync(ctx); err != nil {
		t.Fatal(err)
	}
	ready.Store(true)
	if err := j.sync(ctx); err == nil || !strings.Contains(err.Error(), "事务边界") {
		t.Fatal(err)
	}
	s, err := readState(j.cfg)
	if err != nil || s.Pending != nil || s.Position != j.adoptAt {
		t.Fatal(s, err)
	}
}

func sampleEvent(kind byte, body string) string {
	header := make([]byte, 19)
	header[4] = kind
	binary.LittleEndian.PutUint32(header[9:], uint32(19+len(body)))
	return string(header) + body
}
func sampleQuery(s string) string { return sampleEvent(2, string(make([]byte, 14))+s) }
func TestTransactionEdges(t *testing.T) {
	for _, kind := range []byte{33, 34} {
		start := "\xfebin" + sampleEvent(15, "v4")
		id := make([]byte, 25)
		id[17] = 1
		prefix := sampleEvent(kind, string(id))
		open := start + prefix + sampleQuery("BEGIN") + sampleEvent(19, "table") + sampleEvent(30, "row")
		closed := open + sampleEvent(31, "update") + sampleEvent(16, "12345678")
		ddl := closed + prefix + sampleQuery("CREATE TABLE t(a INT)")
		full := ddl + sampleEvent(4, "12345678binlog.000002")
		path := filepath.Join(t.TempDir(), "log")
		fixtureFile(t, path, full)
		for _, offset := range []int{4, len(start), len(closed), len(ddl), len(full)} {
			if _, err := inspectBinlog(path, uint64(offset)); err != nil {
				t.Fatal(offset, err)
			}
		}
		for _, offset := range []int{5, len(start + prefix), len(open), len(full) + 1} {
			if _, err := inspectBinlog(path, uint64(offset)); err == nil {
				t.Fatalf("accepted %d", offset)
			}
		}
		for _, bad := range []string{open, start + prefix, open + sampleEvent(4, "12345678binlog.000002"), start + sampleEvent(99, ""), start + sampleQuery("XA START 't'")} {
			fixtureFile(t, path, bad)
			if _, err := inspectBinlog(path, 4); err == nil {
				t.Fatal("bad EOF or event")
			}
		}
	}
}
