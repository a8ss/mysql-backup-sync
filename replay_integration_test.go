package main

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

func (fx *fixtureCLI) jobForTest(t *testing.T) *job {
	t.Helper()
	cfg, err := readConfig(fx.config)
	if err != nil {
		t.Fatal(err)
	}
	state, err := readState(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return &job{cli: fx.cli, cfg: cfg, state: state, log: slog.New(slog.NewTextHandler(io.Discard, nil)), client: http.DefaultClient, retries: 2}
}

func waitForFixture(t *testing.T, ready func() bool) {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); {
		if ready() {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatal("fixture condition timed out")
}

// Wait for the parent process to be killed while the decoder and mysql still
// hold the original lock. Only the generated fixture wrapper waits on this gate.
func TestIntegrationReplayCrash(t *testing.T) {
	if os.Getenv("MYSQL_BACKUP_SYNC_INTEGRATION") != "1" {
		t.Skip("requires isolated MySQL")
	}
	if cfg := os.Getenv("MYSQL_BACKUP_SYNC_CRASH_CONFIG"); cfg != "" {
		u, err := url.Parse(os.Getenv("MYSQL_BACKUP_SYNC_CRASH_URL"))
		if err != nil || u.Hostname() != "127.0.0.1" {
			t.Fatal("fixture endpoint")
		}
		c := cli{out: io.Discard, errOut: io.Discard, cdbEndpoint: u}
		if c.run(context.Background(), []string{"sync", "--config", cfg}) != 0 {
			t.Fatal("child sync failed")
		}
		return
	}
	source, _ := startFixtureMySQL(t, true)
	target, port := startFixtureMySQL(t, true)
	dump, archives := makeArchives(t, source, true)
	archives = append(archives, writeArchives(t, source, "UPDATE fixture.items SET value=value+2 WHERE id=1")...)
	var visible, alerts atomic.Int32
	api := serveFixtureArchives(t, dump, archives, &visible, new(atomic.Bool), nil, nil)
	bark := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { alerts.Add(1); io.WriteString(w, `{"code":200}`) }))
	defer bark.Close()
	fx := newFixtureCLI(t, api, bark, port)
	fx.run(t, 0, "init")
	visible.Store(2)
	j := fx.jobForTest(t)
	initial := j.state.Position
	before := fixtureSQL(t, target, "SELECT @@GLOBAL.gtid_executed")
	rows := func() string {
		return fixtureSQL(t, target, "SELECT value FROM fixture.items WHERE id=1; SELECT COUNT(*) FROM fixture.items")
	}
	j.writeState = func(config, *state) error { return syscall.ENOSPC }
	if err := j.sync(t.Context()); !errors.Is(err, syscall.ENOSPC) {
		t.Fatal(err)
	}
	if rows() != "19\n2" || fixtureSQL(t, target, "SELECT @@GLOBAL.gtid_executed") != before || fx.jobForTest(t).state.Pending != nil {
		t.Fatal("executed before pending was durable")
	}

	dir := filepath.Dir(fx.config)
	real, err := exec.LookPath("mysqlbinlog")
	if err != nil {
		t.Fatal(err)
	}
	count := filepath.Join(dir, "invocations")
	release := filepath.Join(dir, "release")
	j.cfg.Tools.MySQLBinlog = fakeTool(t, dir, "gate", `
if [ "$1" != --version ]; then
 echo run >> `+shellQuote(count)+`
 i=0
 while [ ! -f `+shellQuote(release)+` ]; do
  sleep 0.1
  i=$((i+1))
  if [ "$i" -gt 200 ]; then exit 1; fi
 done
fi
exec `+shellQuote(real)+` "$@"`)
	if err := writeConfig(fx.config, j.cfg); err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestIntegrationReplayCrash$")
	cmd.Env = append(os.Environ(), "MYSQL_BACKUP_SYNC_CRASH_CONFIG="+fx.config, "MYSQL_BACKUP_SYNC_CRASH_URL="+api.URL)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if cmd.ProcessState == nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
		if _, err := os.Stat(release); os.IsNotExist(err) {
			fixtureFile(t, release, "ok")
		}
	}()
	waitForFixture(t, func() bool { _, err := os.Stat(count); return err == nil })
	checkSkip := func() {
		fx.run(t, 0, "sync")
		if !strings.Contains(fx.out.String(), "持锁") || alerts.Load() != 0 {
			t.Fatal("concurrent job did not skip silently")
		}
	}
	checkSkip()
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err == nil {
		t.Fatal("child should be interrupted")
	}
	checkSkip()
	fixtureFile(t, release, "ok")
	waitForFixture(t, func() bool {
		lock, err := tryLock(fx.work)
		if err != nil {
			t.Fatal(err)
		}
		if lock == nil {
			return false
		}
		lock.Close()
		return true
	})
	interrupted := fx.jobForTest(t)
	if interrupted.state.Position != initial || interrupted.state.Pending == nil || rows() != "39\n1" {
		t.Fatal("lost pending or wrong data")
	}
	if ok, e := interrupted.mysqlHasGTIDs(t.Context(), interrupted.state.Pending.GTIDs); e != nil || !ok {
		t.Fatal("missing committed GTIDs", e)
	}
	fx.run(t, 0, "sync")
	resumed := fx.jobForTest(t)
	if resumed.state.Position != interrupted.state.Pending.End || resumed.state.Pending != nil {
		t.Fatal("failed to confirm batch")
	}
	verifyCalls := func(want string) {
		got, e := os.ReadFile(count)
		if e != nil || string(got) != want {
			t.Fatal("unexpected replay count", string(got), e)
		}
	}
	verifyCalls("run\n")
	visible.Store(3)
	resumed.writeState = func(c config, s *state) error {
		if s.Pending == nil {
			return &os.LinkError{Op: "rename", Err: syscall.EIO}
		}
		return saveState(c, s)
	}
	if err := resumed.sync(t.Context()); !errors.Is(err, syscall.EIO) {
		t.Fatal(err)
	}
	onDisk := fx.jobForTest(t).state
	if onDisk.Pending == nil || onDisk.Position != interrupted.state.Pending.End || rows() != "41\n1" {
		t.Fatal("failed commit should keep pending")
	}
	fx.run(t, 0, "sync")
	fx.run(t, 0, "sync")
	verifyCalls("run\nrun\n")
	if final := fx.jobForTest(t).state; final.Pending != nil || final.Position != onDisk.Pending.End || rows() != "41\n1" {
		t.Fatal("duplicate or lost replay")
	}
}
