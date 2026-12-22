package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"golang.org/x/sys/unix"
)

type position struct {
	File   string `json:"file"`
	Offset uint64 `json:"offset"`
	Next   string `json:"next,omitempty"`
}

type batch struct {
	EventUnix *uint32    `json:"event_unix,omitempty"`
	Start     position   `json:"start"`
	End       position   `json:"end"`
	Files     []artifact `json:"files"`
	GTIDs     string     `json:"gtids,omitempty"`
	Resumable bool       `json:"resumable,omitempty"`
}

type restoreProgress struct {
	SourceVersion string   `json:"source_version,omitempty"`
	Kind          string   `json:"kind,omitempty"`
	TargetUUID    string   `json:"target_uuid,omitempty"`
	Endpoint      string   `json:"endpoint,omitempty"`
	Position      position `json:"position"`
	GTIDs         string   `json:"gtids,omitempty"`
	Copied        bool     `json:"copied,omitempty"`
	DataDir       string   `json:"datadir,omitempty"`
}

type result struct {
	Time    time.Time `json:"time"`
	Command string    `json:"command"`
	Outcome string    `json:"outcome"`
	Log     string    `json:"log"`
}

type state struct {
	EventUnix   *uint32          `json:"event_unix,omitempty"`
	LastSync    *time.Time       `json:"last_sync_at,omitempty"`
	LastAdvance *time.Time       `json:"last_advance_at,omitempty"`
	BackupID    int64            `json:"backup_id,omitempty"`
	Version     int              `json:"version"`
	Source      string           `json:"source"`
	TargetUUID  string           `json:"target_uuid,omitempty"`
	Position    position         `json:"position"`
	GTID        bool             `json:"gtid,omitempty"`
	Restoring   *restoreProgress `json:"restoring,omitempty"`
	Pending     *batch           `json:"pending,omitempty"`
	Applied     []artifact       `json:"applied,omitempty"`
	Last        *result          `json:"last,omitempty"`
}

func statePath(c config) string { return filepath.Join(c.WorkDir, "state.json") }

func readState(c config) (*state, error) {
	source := c.Source.Provider + "/" + c.Source.Region + "/" + c.Source.InstanceID
	data, err := os.ReadFile(statePath(c))
	if errors.Is(err, os.ErrNotExist) {
		return &state{Version: 1, Source: source}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("读取运行状态: %w", err)
	}
	var s state
	if err := json.Unmarshal(data, &s); err != nil || s.Version != 1 || s.Source != source {
		return nil, errors.New("运行状态无效或工作目录已绑定其他源实例")
	}
	if s.TargetUUID != "" && (!uuidPattern.MatchString(s.TargetUUID) || !s.Position.valid()) || s.TargetUUID == "" && (s.Position != (position{}) || s.GTID || len(s.Applied) != 0) {
		return nil, errors.New("镜像身份或回放位点无效")
	}
	if p := s.Pending; p != nil && !s.validPending(p) {
		return nil, errors.New("待确认的回放状态无效")
	}
	if r := s.Restoring; r != nil && (s.TargetUUID != "" || s.Pending != nil || r.Copied && (r.Kind != "" && r.Kind != "physical" || r.DataDir == "" || !binlogNamePattern.MatchString(r.Position.File) || r.Position.Offset < 4)) {
		return nil, errors.New("全量恢复状态无效，请保留工作目录并核实恢复结果")
	}
	return &s, nil
}

func (p position) valid() bool {
	return p.Offset >= 4 && binlogNamePattern.MatchString(p.File) && (p.Next == "" || binlogNamePattern.MatchString(p.Next))
}

func (s *state) validPending(p *batch) bool {
	start := s.Position
	if start.Next != "" {
		start = position{File: start.Next, Offset: 4}
	}
	if s.TargetUUID == "" || p.Start != start || !p.End.valid() || len(p.Files) == 0 {
		return false
	}
	if p.Resumable {
		if _, ok := normalizedGTIDs(p.GTIDs); !ok || !s.GTID {
			return false
		}
	}
	files, err := contiguousFiles(p.Files, start.File)
	if err != nil || len(files) != len(p.Files) {
		return false
	}
	for i, f := range files {
		if f.Kind != "binlog" || f.Size <= 0 || f.key() != p.Files[i].key() {
			return false
		}
	}
	return archiveLogName(files[len(files)-1].Name, start.File) == p.End.File
}

// Update in-memory progress only after the durable write succeeds.
func (j *job) persist(next state) error {
	write := j.writeState
	if write == nil {
		write = saveState
	}
	if err := write(j.cfg, &next); err != nil {
		return err
	}
	*j.state = next
	return nil
}

func (s *state) checkRestore() error {
	if s.Restoring != nil && !s.Restoring.Copied {
		return errors.New("全量恢复未完成，保留旧镜像与工作目录，请在独立空实例和新工作目录重新执行 init 和 sync")
	}
	return nil
}

func saveState(c config, s *state) error {
	data, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	return atomicFile(statePath(c), append(data, '\n'), 0o600)
}

func atomicFile(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".write-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	defer tmp.Close()
	if err := tmp.Chmod(perm); err != nil {
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		return err
	}
	if err := tmp.Sync(); err != nil {
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return err
	}
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}

func tryLock(dir string) (*os.File, error) {
	f, err := os.OpenFile(filepath.Join(dir, "run.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, unix.EWOULDBLOCK) {
			return nil, nil
		}
		return nil, err
	}
	return f, nil
}
