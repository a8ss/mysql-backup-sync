package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestPagedFiles(t *testing.T) {
	for _, empty := range []bool{false, true} {
		var calls atomic.Int32
		j := fixtureJob(t, func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			var req struct{ Offset int }
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Error(err)
			}
			var items []map[string]any
			if req.Offset < 4 {
				for _, n := range map[int][]int{0: {2, 1}, 2: {3, 2}}[req.Offset] {
					item := testFullItem(r, "data")[0]
					item["Name"] = fmt.Sprintf("bin.%06d", n)
					item["BackupId"] = n
					items = append(items, item)
				}
			} else if req.Offset != 4 {
				t.Error("wrong offset")
			}
			total := 4
			if empty {
				total = 6
			}
			json.NewEncoder(w).Encode(map[string]any{"Response": map[string]any{"TotalCount": total, "Items": items}})
		})
		f, err := j.backup(t.Context())
		if err != nil || f.ID != 3 {
			t.Fatal(err, f.ID)
		}
		logs, err := j.logs(t.Context())
		if err != nil || len(logs) != 3 {
			t.Fatal(err, len(logs))
		}
		chain, err := contiguousFiles(logs, "bin.000001")
		if err != nil || len(chain) != 3 || chain[2].Name != "bin.000003" {
			t.Fatal(err)
		}
		if calls.Load() != map[bool]int32{true: 6, false: 4}[empty] {
			t.Fatal("page calls")
		}
		if _, err := j.refresh(t.Context(), artifact{Kind: "binlog", Name: "bin.000001", Size: 10}); err == nil {
			t.Fatal("wrong identity refreshed")
		}
	}
}

func TestRangeResponses(t *testing.T) {
	for _, mode := range []string{"206", "200", "bad-range", "416", "disconnect", "too-long"} {
		t.Run(mode, func(t *testing.T) {
			var calls atomic.Int32
			j := fixtureJob(t, func(w http.ResponseWriter, r *http.Request) {
				n := calls.Add(1)
				expected := ""
				if n == 1 && mode != "disconnect" && mode != "too-long" || n == 2 && mode == "disconnect" {
					expected = "bytes=2-"
				}
				if r.Header.Get("Range") != expected {
					t.Errorf("range %d", n)
				}
				switch {
				case n == 1 && mode == "too-long":
					w.(http.Flusher).Flush()
					io.WriteString(w, "abcde")
				case n == 1 && mode == "disconnect":
					w.Header().Set("Content-Length", "4")
					io.WriteString(w, "ab")
				case n == 1 && mode == "416":
					w.WriteHeader(416)
				case n == 1 && mode == "bad-range":
					w.Header().Set("Content-Range", "bytes 1-3/4")
					w.WriteHeader(206)
				case mode == "206" || n == 2 && mode == "disconnect":
					w.Header().Set("Content-Range", "bytes 2-3/4")
					w.WriteHeader(206)
					io.WriteString(w, "cd")
				default:
					io.WriteString(w, "abcd")
				}
			})
			file := artifact{Kind: "binlog", Name: "bin.000001", Size: 4, URL: j.cli.cdbEndpoint.String() + "/file?sig=fixture-signature"}
			path := artifactPath(j.cfg, file)
			if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
				t.Fatal(err)
			}
			if mode != "disconnect" && mode != "too-long" {
				fixtureFile(t, path+".part", "ab")
				if err := writeChecksum(path+".part", path+".json", file, false); err != nil {
					t.Fatal(err)
				}
			}
			_, err := j.download(t.Context(), file)
			if mode == "too-long" {
				if err == nil || calls.Load() != 1 {
					t.Fatal("oversize")
				}
				if _, err := os.Stat(path); !os.IsNotExist(err) {
					t.Fatal("published oversize")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			body, _ := os.ReadFile(path)
			want := int32(1)
			if mode == "416" || mode == "bad-range" || mode == "disconnect" {
				want = 2
			}
			if string(body) != "abcd" || calls.Load() != want {
				t.Fatal("bytes or calls", calls.Load())
			}
			data, _ := os.ReadFile(path + ".json")
			assertFiltered(t, string(data))
		})
	}
}

func TestSharedRetryBudget(t *testing.T) {
	var api, dl atomic.Int32
	j := fixtureJob(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/full" {
			dl.Add(1)
			w.WriteHeader(503)
			return
		}
		if api.Add(1) == 1 {
			io.WriteString(w, `{"Response":{"Error":{"Code":"RequestLimitExceeded","Message":"test"},"RequestId":"fake"}}`)
			return
		}
		cdbList(w, testFullItem(r, "body"))
	})
	f, err := j.backup(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := j.download(t.Context(), f); err == nil || api.Load() != 2 || dl.Load() != 2 || j.retries != 0 {
		t.Fatal(err, api.Load(), dl.Load())
	}
}

func assertFiltered(t *testing.T, v string) {
	t.Helper()
	for _, word := range []string{"fixture-secret", "fixture-signature", "fixture-device-key", fixturePassword, "INSERT INTO sensitive"} {
		if strings.Contains(v, word) {
			t.Fatal("sensitive fixture in output")
		}
	}
}
func TestNotificationOutcomes(t *testing.T) {
	var requests, alerts atomic.Int32
	var fail atomic.Bool
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := requests.Add(1)
		if fail.Load() {
			io.WriteString(w, `{"Response":{"Error":{"Code":"AuthFailure","Message":"fixture-secret INSERT INTO sensitive fixture-signature"},"RequestId":"fake"}}`)
			return
		}
		if n == 1 {
			io.WriteString(w, `{"Response":{"Error":{"Code":"InternalError","Message":"test"}}}`)
			return
		}
		cdbList(w, nil)
	}))
	defer api.Close()
	bark := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var msg map[string]string
		if json.NewDecoder(r.Body).Decode(&msg) != nil || msg["device_key"] != "fixture-device-key" || !strings.Contains(msg["body"], "AuthFailure") {
			t.Error("alert contents")
		}
		for _, s := range []string{"fixture-secret", "fixture-signature", "fixture-device-key", "INSERT INTO sensitive"} {
			if strings.Contains(msg["body"], s) {
				t.Error("unfiltered body")
			}
		}
		switch alerts.Add(1) {
		case 1:
			io.WriteString(w, `{"code":200}`)
		case 2:
			io.WriteString(w, `{"code":400,"message":"fixture-secret"}`)
		default:
			select {
			case <-r.Context().Done():
			case <-time.After(6 * time.Second):
			}
		}
	}))
	defer bark.Close()
	fx := newFixtureCLI(t, api, bark, 3307)
	cfg, err := readConfig(fx.config)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.WorkDir, 0700); err != nil {
		t.Fatal(err)
	}
	j := job{cfg: cfg}
	mockTarget(t, &j)
	if err := writeConfig(fx.config, j.cfg); err != nil {
		t.Fatal(err)
	}
	s, err := readState(cfg)
	if err != nil {
		t.Fatal(err)
	}
	s.TargetUUID = testSID
	s.Position = position{File: "bin.000001", Offset: 4}
	if err := saveState(cfg, s); err != nil {
		t.Fatal(err)
	}
	lock, err := tryLock(cfg.WorkDir)
	if err != nil || lock == nil {
		t.Fatal(err)
	}
	fx.run(t, 0, "sync")
	lock.Close()
	if requests.Load() != 0 {
		t.Fatal("lock skip")
	}
	fx.run(t, 0, "sync")
	if requests.Load() != 2 || alerts.Load() != 0 {
		t.Fatal("unexpected retry or alert")
	}
	fail.Store(true)
	for n := int32(1); n <= 3; n++ {
		fx.run(t, 1, "sync")
		got, e := readState(cfg)
		if e != nil || got.Position != s.Position || requests.Load() != 2+n || alerts.Load() != n || !strings.Contains(fx.stderr.String(), "AuthFailure") {
			t.Fatal("changed result", e)
		}
		assertFiltered(t, fx.stderr.String()+fx.out.String())
		b, e := os.ReadFile(got.Last.Log)
		if e != nil {
			t.Fatal(e)
		}
		assertFiltered(t, string(b))
		want := []string{"", "Bark 已受理", "Bark 推送失败", "连接失败或超时"}[n]
		if !strings.Contains(string(b), want) {
			t.Error("wrong delivery result", n)
		}
	}
}
