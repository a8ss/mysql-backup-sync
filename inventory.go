package main

import (
	"cmp"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"golang.org/x/sys/unix"
)

type usage struct {
	Count int   `json:"count"`
	Bytes int64 `json:"bytes"`
}

var categories = []string{"full", "binlog", "partial", "restore", "logs", "metadata", "other"}
var categoryLabels = map[string]string{"full": "全量", "binlog": "归档", "partial": "临时下载", "restore": "恢复临时目录", "logs": "日志", "metadata": "元数据", "other": "其他"}

type archiveDecision struct {
	File   string `json:"file"`
	Bytes  int64  `json:"bytes"`
	Reason string `json:"reason"`
	record cacheRecord
	number uint64
}
type inventory struct {
	Categories map[string]usage  `json:"categories"`
	Candidates usage             `json:"candidates"`
	Archives   []archiveDecision `json:"archives"`
	Complete   bool              `json:"complete"`
	total      int64
	entries    map[string]os.FileInfo
}

func (i *inventory) add(kind string, n int64) {
	part := i.Categories[kind]
	part.Count++
	part.Bytes += n
	i.Categories[kind] = part
	i.total += n
}

// A query never creates the writer lock. Check for active writers before
// and after the scan, and reject changes to files or directory membership.
func checkIdle(cfg config) error {
	path := filepath.Join(cfg.WorkDir, "run.lock")
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil || !info.Mode().IsRegular() {
		return errors.New("无法核实工作目录锁")
	}
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	if unix.Flock(int(f.Fd()), unix.LOCK_SH|unix.LOCK_NB) != nil {
		return errors.New("任务持锁，请在写入完成后重试")
	}
	return nil
}
func (i *inventory) stable(cfg config) error {
	for path, before := range i.entries {
		after, err := os.Lstat(path)
		if err != nil || !os.SameFile(before, after) || before.Size() != after.Size() || !before.ModTime().Equal(after.ModTime()) || before.Mode() != after.Mode() {
			return errors.New("盘点期间工作目录变化，请重试")
		}
	}
	return checkIdle(cfg)
}
func readIndex(path string, info os.FileInfo) (cacheRecord, bool) {
	var rec cacheRecord
	if info == nil || !info.Mode().IsRegular() || info.Size() > 1<<20 || info.Mode().Perm()&0444 == 0 {
		return rec, false
	}
	f, err := os.Open(path)
	if err != nil {
		return rec, false
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, 1<<20))
	if err != nil || json.Unmarshal(data, &rec) != nil || rec.Size <= 0 || rec.Bytes != rec.Size || !identifier.MatchString(rec.Name) || len(rec.Digest) != 64 {
		return rec, false
	}
	_, err = hex.DecodeString(rec.Digest)
	return rec, err == nil
}
func inspectWorkspace(cfg config) (*state, *inventory, error) {
	inv := &inventory{Categories: map[string]usage{}, Archives: []archiveDecision{}, Complete: true, entries: map[string]os.FileInfo{}}
	for _, k := range categories {
		inv.Categories[k] = usage{}
	}
	root, err := os.Lstat(cfg.WorkDir)
	if os.IsNotExist(err) {
		s, err := readState(cfg)
		return s, inv, err
	}
	if err != nil || !root.IsDir() {
		return nil, nil, errors.New("盘点需要真实的工作目录")
	}
	if err := checkIdle(cfg); err != nil {
		return nil, nil, err
	}
	err = filepath.WalkDir(cfg.WorkDir, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if path == statePath(cfg) && !d.Type().IsRegular() {
			return errors.New("无法核实工作目录中的运行状态文件")
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			inv.Complete = false
			return nil
		}
		if !info.IsDir() && !info.Mode().IsRegular() {
			inv.Complete = false
			return nil
		}
		inv.entries[path] = info
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	s, err := readState(cfg)
	if err != nil {
		return nil, nil, err
	}
	applied := map[string]bool{}
	counts := map[uint64]int{}
	family, current, _ := logNumber(s.Position.File)
	for _, a := range s.Applied {
		applied[a.key()] = true
	}
	pending := map[string]bool{}
	if s.Pending != nil {
		for _, a := range s.Pending.Files {
			pending[a.key()] = true
		}
	}
	for path, info := range inv.entries {
		if info.IsDir() {
			continue
		}
		rel, _ := filepath.Rel(cfg.WorkDir, path)
		top, leaf, _ := strings.Cut(rel, "/")
		size := info.Size()
		if info.Mode().Perm()&0444 == 0 {
			inv.Complete = false
		}
		switch {
		case strings.HasPrefix(top, "restore-"):
			inv.add("restore", size)
		case top == "logs":
			inv.add("logs", size)
		case top == "state.json" || top == "run.lock" || strings.HasPrefix(top, ".write-"):
			inv.add("metadata", size)
		case top != "downloads" || strings.Contains(leaf, "/"):
			inv.add("other", size)
		case strings.HasSuffix(leaf, ".part"):
			inv.add("partial", size)
		case strings.HasSuffix(leaf, ".json") || strings.HasSuffix(leaf, ".full") || strings.HasPrefix(leaf, ".write-"):
			inv.add("metadata", size)
			if strings.HasSuffix(leaf, ".json") || strings.HasSuffix(leaf, ".full") {
				body := strings.TrimSuffix(path, filepath.Ext(path))
				if inv.entries[body] == nil && inv.entries[body+".part"] == nil {
					inv.Complete = false
				}
			}
		case inv.entries[path+".full"] != nil && inv.entries[path+".json"] == nil:
			inv.add("full", size)
			rec, ok := readIndex(path+".full", inv.entries[path+".full"])
			if !ok || rec.key() != leaf || rec.Size != size || rec.Kind != "physical" && rec.Kind != "logical" {
				inv.Complete = false
			}
		case inv.entries[path+".json"] != nil:
			inv.add("binlog", size)
			rec, ok := readIndex(path+".json", inv.entries[path+".json"])
			name := archiveLogName(rec.Name, s.Position.File)
			prefix, n, valid := logNumber(name)
			decision := archiveDecision{File: publicLog(name), Bytes: size, record: rec, number: n}
			if valid && prefix == family {
				counts[n]++
			}
			switch {
			case !ok || !valid || rec.Kind != "binlog" || rec.key() != leaf || size != rec.Size || inv.entries[path+".full"] != nil || info.Mode().Perm()&0444 == 0:
				inv.Complete = false
				decision.Reason = "unverified"
			case s.Restoring != nil:
				decision.Reason = "restoring"
			case pending[leaf]:
				decision.Reason = "pending"
			case !applied[leaf]:
				decision.Reason = "unapplied"
			case prefix != family || current == 0 || n > current:
				decision.Reason = "unverified"
				inv.Complete = false
			case n == current:
				decision.Reason = "current"
			case inv.entries[path+".part"] != nil:
				decision.Reason = "partial"
			default:
				decision.Reason = "candidate"
			}
			inv.Archives = append(inv.Archives, decision)
		default:
			inv.add("other", size)
			inv.Complete = false
		}
	}
	slices.SortFunc(inv.Archives, func(a, b archiveDecision) int {
		if v := cmp.Compare(a.number, b.number); v != 0 {
			return v
		}
		return cmp.Compare(a.record.key(), b.record.key())
	})
	for n, d := range inv.Archives {
		if d.Reason != "candidate" {
			continue
		}
		if counts[d.number] != 1 {
			inv.Archives[n].Reason = "ambiguous"
			inv.Complete = false
			continue
		}
		inv.Candidates.Count++
		inv.Candidates.Bytes += d.Bytes
	}
	if err = inv.stable(cfg); err != nil {
		return nil, nil, err
	}
	return s, inv, nil
}

var reasons = map[string]string{"unverified": "身份或索引无法核实", "pending": "待确认", "unapplied": "未回放", "current": "当前位点", "partial": "下载中", "ambiguous": "同一序号有多个归档", "restoring": "恢复中", "candidate": "已完整回放"}

func (i *inventory) print(out io.Writer, cfg config) {
	fmt.Fprintf(out, "工作目录占用 %d 字节\n", i.total)
	for _, k := range categories {
		v := i.Categories[k]
		fmt.Fprintf(out, "%s %d 个 %d 字节\n", categoryLabels[k], v.Count, v.Bytes)
	}
	if !i.Complete {
		fmt.Fprintln(out, "盘点不完整，保留未核实项和符号链接")
	}
	for _, d := range i.Archives {
		if d.Reason == "candidate" {
			fmt.Fprintf(out, "可清理 %s %s %d 字节\n", d.record.Name, artifactPath(cfg, d.record.artifact), d.Bytes)
		} else {
			fmt.Fprintln(out, "保留", d.File, reasons[d.Reason])
		}
	}
	fmt.Fprintf(out, "候选归档 %d 个，预计可回收 %d 字节（未复算正文摘要）\n", i.Candidates.Count, i.Candidates.Bytes)
}
