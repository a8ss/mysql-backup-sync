package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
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

func benchWorkspace(b *testing.B) (string, int) {
	b.Helper()
	n := 4 << 20
	if os.Getenv("MYSQL_BACKUP_SYNC_LARGE_BENCH") == "1" {
		n = 128 << 20
	}
	dir := b.TempDir()
	free, err := freeSpace(dir)
	if err != nil || free.free < uint64(n)*3 {
		b.Fatal("benchmark requires three times sample size in free space")
	}
	return dir, n
}
func BenchmarkDownload(b *testing.B) {
	for _, mode := range []string{"Full", "Resume"} {
		b.Run(mode, func(b *testing.B) {
			b.StopTimer()
			dir, n := benchWorkspace(b)
			body := bytes.Repeat([]byte("a"), n)
			offset := 0
			if mode == "Resume" {
				offset = n / 2
			}
			sent := make(chan int, 1)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				start := 0
				if r.Header.Get("Range") == fmt.Sprintf("bytes=%d-", n/2) {
					start = n / 2
					w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, n-1, n))
					w.WriteHeader(http.StatusPartialContent)
				}
				written, _ := w.Write(body[start:])
				sent <- written
			}))
			defer server.Close()
			j := job{cli: cli{out: io.Discard}, client: server.Client(), log: slog.New(slog.NewTextHandler(io.Discard, nil))}
			j.cfg.WorkDir = dir
			f := artifact{Name: "sample.sql", ID: 1, Size: int64(n), Kind: "logical", URL: server.URL}
			path := artifactPath(j.cfg, f)
			part := path + ".part"
			index := indexPath(path, f)
			if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
				b.Fatal(err)
			}
			digest := fmt.Sprintf("%x", sha256.Sum256(body))
			b.SetBytes(int64(n - offset))
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if i > 0 {
					if err := os.Rename(path, part); err != nil {
						b.Fatal(err)
					}
				}
				if offset != 0 {
					if err := os.WriteFile(part, body[:offset], 0600); err != nil {
						b.Fatal(err)
					}
					if err := writeChecksum(part, index, f, false); err != nil {
						b.Fatal(err)
					}
				} else if i > 0 {
					if err := os.Truncate(part, 0); err != nil {
						b.Fatal(err)
					}
				}
				b.StartTimer()
				got, err := j.download(b.Context(), f)
				b.StopTimer()
				if err != nil || got != path || <-sent != n-offset {
					b.Fatal("download", err)
				}
				rec, err := checksumFile(got, f)
				if err != nil || rec.Bytes != int64(n) || rec.Digest != digest {
					b.Fatal("download result differs")
				}
			}
			b.ReportMetric(float64(n-offset), "transfer-B/op")
			b.ReportMetric(float64(n), "file-B/op")
		})
	}
}
func BenchmarkCache(b *testing.B) {
	b.StopTimer()
	dir, n := benchWorkspace(b)
	path := filepath.Join(dir, "cache")
	f := artifact{Kind: "binlog", Name: "binlog.000001", Size: int64(n)}
	if err := os.WriteFile(path, bytes.Repeat([]byte("a"), n), 0600); err != nil {
		b.Fatal(err)
	}
	index := indexPath(path, f)
	if err := writeChecksum(path, index, f, true); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.SetBytes(f.Size)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		b.StartTimer()
		err := verifyCached(path, index, f, f.Size)
		b.StopTimer()
		if err != nil {
			b.Fatal(err)
		}
	}
}
func BenchmarkInspectBinlog(b *testing.B) {
	for _, width := range []int{1024, 1 << 20} {
		b.Run(fmt.Sprintf("Tx%d", width), func(b *testing.B) {
			b.StopTimer()
			dir, n := benchWorkspace(b)
			path := filepath.Join(dir, "archive")
			file, err := os.Create(path)
			if err != nil {
				b.Fatal(err)
			}
			write := func(s string) {
				if _, err := io.WriteString(file, s); err != nil {
					b.Fatal(err)
				}
			}
			write("\xfebin" + sampleEvent(15, "v4"))
			txs := n / width
			id := make([]byte, 25)
			begin := sampleQuery("BEGIN") + sampleEvent(19, "table")
			end := sampleEvent(16, "12345678")
			row := sampleEvent(30, strings.Repeat("x", width-len(sampleEvent(33, string(id))+begin+end)-19))
			for i := 1; i <= txs; i++ {
				binary.LittleEndian.PutUint64(id[17:], uint64(i))
				write(sampleEvent(33, string(id)))
				write(begin)
				write(row)
				write(end)
			}
			write(sampleEvent(4, "12345678binlog.000002"))
			if err := file.Close(); err != nil {
				b.Fatal(err)
			}
			st, err := os.Stat(path)
			if err != nil || st.Size() != int64(n)+65 {
				b.Fatal("sample size", st, err)
			}
			want := fmt.Sprintf("00000000-0000-0000-0000-000000000000:1-%d", txs)
			b.ReportAllocs()
			b.SetBytes(st.Size())
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				b.StartTimer()
				m, err := inspectBinlog(path, 4)
				b.StopTimer()
				if err != nil || m.End != uint64(st.Size()) || m.Next != "binlog.000002" || m.Units.String() != want {
					b.Fatal("unexpected archive result", err)
				}
			}
			b.ReportMetric(float64(txs), "tx/op")
		})
	}
}
