package main

import (
	"bytes"
	"encoding/xml"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
)

func schedulerTools(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("PATH", home)
	t.Setenv("FAIL_UNIT", "")
	for _, name := range []string{"cat", "dirname"} {
		path := "/usr/bin/" + name
		if _, err := os.Stat(path); err != nil {
			path = "/bin/" + name
		}
		if err := os.Symlink(path, filepath.Join(home, name)); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"launchctl", "systemctl"} {
		fakeTool(t, home, name, `
printf '%s\n' "$*" >> "$HOME/calls"
case "$1" in
 print) test -f "$HOME/loaded"; exit $?;;
esac
if [ -n "$FAIL_UNIT" ]; then echo 'fixture-device-key https://invalid?fixture-signature' >&2; exit 1; fi
case "$1" in
 bootstrap) : > "$HOME/loaded";;
esac`)
	}
	return home
}
func TestScheduleUnits(t *testing.T) {
	for _, platform := range []string{"darwin", "linux"} {
		t.Run(platform, func(t *testing.T) {
			j := restoreFixture(t)
			home := schedulerTools(t)
			bin := filepath.Join(home, "bin A%\"$&<>'\\")
			j.configPath = filepath.Join(home, "config %$\"&<>.yaml")
			mask := "Library/LaunchAgents/*.plist"
			if platform == "linux" {
				mask = ".config/systemd/user/*.service"
			}
			schedule := func() {
				t.Helper()
				if err := j.scheduleFor(t.Context(), platform, home, bin); err != nil {
					t.Fatal(err)
				}
			}
			files := func() []string { all, _ := filepath.Glob(filepath.Join(home, mask)); return all }
			for step := 0; step < 3; step++ {
				if step == 2 {
					bin += "2"
					j.configPath += "2"
					if platform == "darwin" {
						t.Setenv("FAIL_UNIT", "1")
						if j.scheduleFor(t.Context(), platform, home, bin) == nil {
							t.Fatal("bootout failure ignored")
						}
						t.Setenv("FAIL_UNIT", "")
					}
				}
				schedule()
				if len(files()) != 1 {
					t.Fatal("duplicate", files())
				}
				data, err := os.ReadFile(files()[0])
				if err != nil {
					t.Fatal(err)
				}
				for _, secret := range []string{fixturePassword, "fixture-device-key", "fixture-signature"} {
					if bytes.Contains(data, []byte(secret)) {
						t.Fatal("private unit")
					}
				}
				var args []string
				if platform == "darwin" {
					var plist struct {
						Args   []string `xml:"dict>array>string"`
						Minute string   `xml:"dict>dict>integer"`
					}
					if xml.Unmarshal(data, &plist) != nil || plist.Minute != "0" || !bytes.Contains(data, []byte("StartCalendarInterval")) {
						t.Fatal(string(data))
					}
					args = plist.Args
				} else {
					timer, err := os.ReadFile(strings.TrimSuffix(files()[0], ".service") + ".timer")
					if err != nil || !strings.Contains(string(timer), "OnCalendar=hourly\nPersistent=true") || !strings.Contains(string(timer), "WantedBy=timers.target") {
						t.Fatal(err, string(timer))
					}
					_, line, _ := strings.Cut(string(data), "ExecStart=")
					for _, q := range regexp.MustCompile(`"(?:[^"\\]|\\.)*"`).FindAllString(line, -1) {
						v, err := strconv.Unquote(q)
						if err != nil {
							t.Fatal(err)
						}
						args = append(args, strings.NewReplacer("%%", "%", "$$", "$").Replace(v))
					}
				}
				if !reflect.DeepEqual(args, []string{bin, "sync", "--config", j.configPath}) {
					t.Fatalf("%q", args)
				}
			}
			calls, _ := os.ReadFile(filepath.Join(home, "calls"))
			if platform == "darwin" && strings.Count(string(calls), "bootstrap gui/") != 2 || platform == "linux" && !strings.Contains(string(calls), "--user enable --now mysql-backup-sync-") {
				t.Fatal(string(calls))
			}
			j.cfg.WorkDir = t.TempDir()
			schedule()
			if len(files()) != 2 {
				t.Fatal("workspace collision")
			}
		})
	}
}
func TestSetupScheduleGate(t *testing.T) {
	for _, mode := range []string{"decline", "no-schedule", "init-fail", "sync-fail", "physical-wait", "retry"} {
		t.Run(mode, func(t *testing.T) {
			var calls atomic.Int32
			j := fixtureJob(t, func(w http.ResponseWriter, r *http.Request) {
				if calls.Add(1) > 2 && mode == "sync-fail" {
					http.Error(w, "fixture", 400)
					return
				}
				cdbList(w, nil)
			})
			mockTarget(t, j)
			file := filepath.Join(j.cfg.WorkDir, "full.sql")
			dump := testDump
			if mode == "init-fail" {
				dump = "no position"
			}
			fixtureFile(t, file, dump)
			if mode == "physical-wait" {
				j.cfg.Restore.DataDir = "/fixture"
				j.state.Restoring = &restoreProgress{Kind: "physical", DataDir: "/fixture", Copied: true, Position: position{File: "binlog.000001", Offset: 4}}
				if err := saveState(j.cfg, j.state); err != nil {
					t.Fatal(err)
				}
			}
			if err := writeConfig(j.configPath, j.cfg); err != nil {
				t.Fatal(err)
			}
			home := schedulerTools(t)
			run := func(input string, want int) {
				t.Helper()
				p := testPrompts(j, input)
				j.cli.promptReader = &p
				if code := j.cli.run(t.Context(), []string{"setup", "--config", j.configPath, "--backup-file", file}); code != want {
					t.Fatalf("exit %d, %s %s", code, j.cli.out, j.cli.errOut)
				}
				for _, s := range []string{"fixture-device-key", "fixture-signature", fixturePassword} {
					if strings.Contains(j.cli.errOut.(*bytes.Buffer).String(), s) {
						t.Fatal("leak")
					}
				}
			}
			switch mode {
			case "decline":
				run("no\nyes\n", 0)
			case "no-schedule":
				run("yes\nno\n", 0)
			case "retry":
				t.Setenv("FAIL_UNIT", "1")
				run("yes\nyes\n", 1)
				s, e := readState(j.cfg)
				if e != nil || s.Last.Outcome != "failed" || s.TargetUUID != testSID || s.LastSync == nil || s.Position.Offset != 157 {
					t.Fatal(e, s)
				}
				t.Setenv("FAIL_UNIT", "")
				run("yes\n", 0)
				run("yes\n", 0)
				body, _ := os.ReadFile(filepath.Join(j.cfg.WorkDir, "import"))
				if string(body) != dump {
					t.Fatal("duplicate import")
				}
				if runtime.GOOS == "darwin" || runtime.GOOS == "linux" {
					if _, e := os.Stat(filepath.Join(home, "calls")); e != nil {
						t.Fatal(e)
					}
				}
				return
			default:
				run("yes\nyes\n", 1)
			}
			if _, e := os.Stat(filepath.Join(home, "calls")); !os.IsNotExist(e) {
				t.Fatal("premature registration")
			}
			if mode == "sync-fail" && calls.Load() < 3 {
				t.Fatal("did not reach sync")
			}
		})
	}
}
