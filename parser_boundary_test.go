package main

import (
	"encoding/binary"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"testing/iotest"
)

func matchingMetadata(file, offset, gtid string) (restoreProgress, restoreProgress, error, error) {
	logical := fmt.Sprintf("-- Server version 8.0.35\n-- CHANGE MASTER TO MASTER_LOG_FILE='%s', MASTER_LOG_POS=%s;\nSET @@GLOBAL.GTID_PURGED='%s';", file, offset, gtid)
	l, le := readLogicalMetadata(strings.NewReader(logical))
	p, pe := readPhysicalMetadata(strings.NewReader(file + " " + offset + " " + gtid))
	return l, p, le, pe
}
func TestMetadataBoundaries(t *testing.T) {
	for _, tc := range []struct {
		file, offset, set string
		ok                bool
	}{
		{"mysql-bin.000001", "4", testSID + ":1-3", true}, {"binlog.1", "18446744073709551615", "", true},
		{"binlog.1", "18446744073709551616", "", false}, {"binlog.1", "3", "", false}, {"", "55", "", false}, {"binlog.1", "", "", false},
		{"binlog.1", "4", testSID + ":8-2", false}, {"binlog.1", "4", testSID + ":0", false},
	} {
		l, p, le, pe := matchingMetadata(tc.file, tc.offset, tc.set)
		if (le == nil) != tc.ok || (pe == nil) != tc.ok || tc.ok && (l.Position != p.Position || l.GTIDs != p.GTIDs || l.SourceVersion != "8.0.35") {
			t.Fatal(tc, l, p, le, pe)
		}
	}
	for _, read := range []func(io.Reader) (restoreProgress, error){readLogicalMetadata, readPhysicalMetadata} {
		if _, e := read(iotest.ErrReader(io.ErrUnexpectedEOF)); e == nil {
			t.Fatal("read failure ignored")
		}
	}
	var raw [48]byte
	for i, n := range map[int]uint64{0: 1, 24: 1, 32: 1, 40: 5} {
		binary.LittleEndian.PutUint64(raw[i:], n)
	}
	for _, sz := range []int{0, 7, 8, 31, 32, 47, 48, 49} {
		body := append(raw[:], 0)[:sz]
		got, err := previousGTIDs(body)
		if (err == nil) != (sz == 48) || err == nil && got.String() != "00000000-0000-0000-0000-000000000000:1-4" {
			t.Fatal(sz, got, err)
		}
	}
	raw[40] = 1
	if _, e := previousGTIDs(raw[:]); e == nil {
		t.Fatal("empty interval")
	}
}
func TestArchiveBoundaries(t *testing.T) {
	header := "\xfebin" + sampleEvent(15, "v4")
	open := sampleQuery("BEGIN") + sampleEvent(19, "table")
	tx := open + sampleEvent(16, "12345678")
	ddl := sampleQuery("CREATE TABLE t(i INT)")
	rotate := sampleEvent(4, "12345678binlog.000002")
	cases := []struct {
		body  string
		start int
		ok    bool
	}{
		{tx, 4, true}, {tx, len(header + tx), true}, {tx, 5, false}, {tx, len(header + open), false}, {open, 4, false}, {ddl, 4, true}, {tx + rotate, 4, true},
		{rotate + ddl, 4, false}, {sampleQuery("XA END 'x'"), 4, false}, {sampleEvent(16, "12345678"), 4, false}, {sampleQuery("COMMIT"), 4, false}, {open + open, 4, false},
		{sampleEvent(2, ""), 4, false}, {sampleEvent(2, strings.Repeat("x", 14)), 4, false}, {sampleQuery(" "), 4, false}, {sampleEvent(4, "short"), 4, false},
		{sampleEvent(33, ""), 4, false}, {sampleEvent(33, strings.Repeat("\x00", 25)), 4, false}, {sampleEvent(35, ""), 4, false}, {sampleEvent(35, strings.Repeat("\x00", 8)), 4, true},
		{sampleEvent(5, "int") + ddl, 4, true}, {sampleEvent(19, "x"), 4, false}, {open + sampleEvent(16, ""), 4, false}, {open + sampleEvent(34, ""), 4, false},
	}
	path := filepath.Join(t.TempDir(), "log")
	for i, tc := range cases {
		fixtureFile(t, path, header+tc.body)
		m, err := inspectBinlog(path, uint64(tc.start))
		if (err == nil) != tc.ok || !tc.ok && m.End != 0 {
			t.Fatalf("case %d %v", i, err)
		}
		if m.Next != "" && tc.ok && verifyArchiveRotation("binlog.000001", "binlog.000001", m.Next) != nil {
			t.Fatal("rotation")
		}
	}
}
func FuzzBackupPosition(f *testing.F) {
	for _, n := range []uint64{0, 3, 4, 157, 1 << 63, ^uint64(0)} {
		f.Add(n, uint32(5))
	}
	f.Fuzz(func(t *testing.T, offset uint64, file uint32) {
		name := fmt.Sprintf("mysql-bin.%06d", file)
		l, p, le, pe := matchingMetadata(name, strconv.FormatUint(offset, 10), "")
		if (le == nil) != (offset >= 4) || (pe == nil) != (offset >= 4) || le == nil && (l.Position != p.Position || p.Position.File != name || p.Position.Offset != offset) {
			t.Fatal("position mismatch")
		}
	})
}
func FuzzGTIDNormalization(f *testing.F) {
	for _, set := range []string{"", testSID + ":1:2-6:1-4", strings.ToUpper(testSID) + ":7-9," + testSID + ":2-3", testSID + ":9223372036854775808", testSID + ":0", testSID + ":4-3"} {
		f.Add(set)
	}
	f.Fuzz(func(t *testing.T, raw string) {
		if len(raw) > 4096 {
			return
		}
		normal, ok := normalizedGTIDs(raw)
		if !ok {
			return
		}
		again, valid := normalizedGTIDs(normal)
		if !valid || again != normal || !sameGTIDs(normal, raw) {
			t.Fatal("normalization not idempotent")
		}
	})
}
func FuzzTransactionBoundary(f *testing.F) {
	for i := byte(0); i < 6; i++ {
		f.Add([]byte{0, 1, 2}, i, uint16(4))
	}
	dir := f.TempDir()
	f.Fuzz(func(t *testing.T, shape []byte, tail byte, offset uint16) {
		if len(shape) > 48 {
			return
		}
		body := "\xfebin" + sampleEvent(15, "v4")
		boundaries := map[int]bool{4: true, len(body): true}
		for _, n := range shape {
			switch n % 3 {
			case 0:
				body += sampleQuery("BEGIN") + sampleEvent(19, "map") + sampleEvent(16, "12345678")
			case 1:
				body += sampleQuery("ALTER TABLE t ADD i INT")
			case 2:
				body += sampleQuery("START TRANSACTION") + sampleQuery("COMMIT")
			}
			boundaries[len(body)] = true
		}
		suffix := []string{"", sampleEvent(4, "12345678binlog.000002"), sampleQuery("BEGIN"), sampleQuery("XA START 'x'"), sampleEvent(30, "orphan"), sampleEvent(2, "bad")}
		kind := int(tail) % len(suffix)
		body += suffix[kind]
		boundaries[len(body)] = true
		start := int(offset) % (len(body) + 2)
		path := filepath.Join(dir, "events")
		if err := os.WriteFile(path, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
		got, err := inspectBinlog(path, uint64(start))
		if (err == nil) != (kind < 2 && boundaries[start]) || err != nil && got.End != 0 || err == nil && got.End != uint64(len(body)) {
			t.Fatal("unexpected replay boundary", start, kind, err)
		}
	})
}
