package main

import (
	"context"
	"errors"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func TestSpaceBounds(t *testing.T) {
	j := restoreFixture(t)
	const mb = 1 << 20
	file := artifact{Name: "bin.000001", Kind: "binlog", Size: 100 * mb}
	path := artifactPath(j.cfg, file)
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	fixtureFile(t, path+".part", "")
	if err := os.Truncate(path+".part", 40*mb); err != nil {
		t.Fatal(err)
	}
	if n, e := downloadBytes(j.cfg, file); e != nil || n != 60*mb {
		t.Fatal(n, e)
	}
	var available uint64 = 60 * mb
	j.probeSpace = func(path string) (diskSpace, error) {
		if path == "other" {
			return diskSpace{2, 10}, nil
		}
		return diskSpace{1, available}, nil
	}
	if err := j.checkDownloads([]artifact{file}); err != nil {
		t.Fatal(err)
	}
	available--
	if err := j.checkDownloads([]artifact{file}); err == nil || !strings.Contains(err.Error(), "62914560") {
		t.Fatal(err)
	}
	available = 10
	if err := j.checkSpace("test", spaceNeed{"a", 8, false}, spaceNeed{"b", 3, false}); err == nil {
		t.Fatal("shared disk")
	}
	if err := j.checkSpace("test", spaceNeed{"a", 8, false}, spaceNeed{"other", 10, false}); err != nil {
		t.Fatal(err)
	}
	if err := j.checkSpace("test", spaceNeed{"a", 8, false}, spaceNeed{"other", 11, false}); err == nil {
		t.Fatal("external disk")
	}
	if err := j.checkDownloads([]artifact{{Size: 6, Name: "one"}, {Size: 5, Name: "two"}}); err == nil {
		t.Fatal("backlog")
	}
	if err := j.checkDownloads([]artifact{{Size: math.MaxInt64}, {Size: math.MaxInt64}, {Size: 2}}); err == nil || !strings.Contains(err.Error(), "溢出") {
		t.Fatal(err)
	}
	available = 0
	if err := j.checkFullSpace(fullBackup{path: "local"}, true, "other"); err == nil {
		t.Fatal("local unpack")
	}
	if err := j.init(context.Background()); err == nil || !strings.Contains(err.Error(), "空间不足") {
		t.Fatal(err)
	}
	if j.state.Restoring != nil {
		t.Fatal("started writing")
	}
	if err := os.Truncate(path+".part", file.Size); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path+".part", path); err != nil {
		t.Fatal(err)
	}
	if n, e := downloadBytes(j.cfg, file); e != nil || n != 0 {
		t.Fatal(n, e)
	}
}

type diskFailure struct{}

func (diskFailure) Read([]byte) (int, error) {
	return 0, &os.PathError{Op: "write", Path: "test", Err: syscall.ENOSPC}
}
func (diskFailure) Close() error { return nil }
func (diskFailure) RoundTrip(*http.Request) (*http.Response, error) {
	return &http.Response{StatusCode: 200, ContentLength: 4, Body: diskFailure{}}, nil
}
func TestDownloadNoSpace(t *testing.T) {
	j := restoreFixture(t)
	j.client = &http.Client{Transport: diskFailure{}}
	f := artifact{Kind: "binlog", Name: "bin.1", Size: 4, URL: "https://example.invalid/log"}
	_, err := j.download(context.Background(), f)
	if !errors.Is(err, syscall.ENOSPC) || !strings.Contains(err.Error(), "重试") {
		t.Fatal(err)
	}
	if _, e := os.Stat(artifactPath(j.cfg, f)); !os.IsNotExist(e) || j.state.Position.Offset != 0 {
		t.Fatal("published partial download")
	}
}
