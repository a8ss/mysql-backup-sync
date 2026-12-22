package main

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func timedEvent(event string, stamp uint32) string {
	b := []byte(event)
	binary.LittleEndian.PutUint32(b, stamp)
	return string(b)
}
func TestEventTime(t *testing.T) {
	start := "\xfebin" + timedEvent(sampleEvent(15, "v4"), 200)
	rotate := timedEvent(sampleEvent(4, "12345678binlog.000002"), 220)
	tx := sampleQuery("BEGIN") + timedEvent(sampleEvent(16, "12345678"), 99)
	ddl := timedEvent(sampleQuery("ALTER TABLE t ADD i INT"), 81)
	for _, tc := range []struct {
		body string
		skip int
		want int
	}{
		{rotate, 0, -1}, {tx + rotate, len(tx), -1}, {tx + ddl + rotate, 0, 81}, {tx, 0, 99}, {sampleQuery("BEGIN") + timedEvent(sampleQuery("COMMIT"), 42), 0, 42}, {sampleQuery("BEGIN") + sampleQuery("ROLLBACK"), 0, -1}, {sampleQuery("CREATE TABLE x(a INT)"), 0, 0},
	} {
		path := filepath.Join(t.TempDir(), "sample")
		fixtureFile(t, path, start+tc.body)
		m, err := inspectBinlog(path, uint64(len(start)+tc.skip))
		if err != nil || (m.EventUnix == nil) != (tc.want < 0) || m.EventUnix != nil && int(*m.EventUnix) != tc.want {
			t.Fatal(tc, err)
		}
	}
}
func TestReplayFreshness(t *testing.T) {
	j := restoreFixture(t)
	j.state.TargetUUID = testSID
	j.state.Position = position{File: "binlog.000001", Offset: 4}
	now := time.Unix(1090, 0)
	j.cli.clock = func() time.Time { return now }
	if err := os.MkdirAll(filepath.Join(j.cfg.WorkDir, "downloads"), 0700); err != nil {
		t.Fatal(err)
	}
	add := func(i int, body string) {
		data := "\xfebin" + sampleEvent(15, "v4") + body + sampleEvent(4, fmt.Sprintf("12345678binlog.%06d", i+1))
		f := artifact{Kind: "binlog", Name: fmt.Sprintf("binlog.%06d", i), Size: int64(len(data))}
		path := artifactPath(j.cfg, f)
		fixtureFile(t, path, data)
		if err := writeChecksum(path, path+".json", f, true); err != nil {
			t.Fatal(err)
		}
	}
	add(1, timedEvent(sampleQuery("CREATE TABLE x(a INT)"), 1020))
	add(2, timedEvent(sampleQuery("DROP TABLE x"), 1000))
	run := func() {
		t.Helper()
		if err := j.sync(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	run()
	run()
	add(3, "")
	run()
	out := j.cli.out.(*bytes.Buffer)
	for _, tc := range []struct {
		when         int64
		status, text string
	}{{1090, "known", "距今 90 秒"}, {999, "clock_skew", "时钟偏差"}, {0, "missing_timestamp", "时间缺失"}} {
		if tc.when == 0 {
			add(4, sampleQuery("CREATE TABLE y(a INT)"))
			run()
		}
		now = time.Unix(tc.when, 0)
		out.Reset()
		if err := j.cli.status(j.cfg); err != nil || !strings.Contains(out.String(), tc.text) {
			t.Fatal(err, out)
		}
		out.Reset()
		var v statusView
		if err := j.cli.showStatus(j.cfg, true); err != nil || json.Unmarshal(out.Bytes(), &v) != nil || v.EventStatus != tc.status || (v.Age != nil) != (tc.status == "known") || v.Age != nil && *v.Age != 90 {
			t.Fatal(err, out)
		}
	}
}
