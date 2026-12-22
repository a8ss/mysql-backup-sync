package main

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"
)

// Public output deliberately excludes the internal state and file paths.
type statusView struct {
	Storage     *inventory      `json:"storage"`
	SourceEvent *time.Time      `json:"source_event_at"`
	Age         *int64          `json:"source_event_age_seconds"`
	EventStatus string          `json:"source_event_status"`
	LastSync    *time.Time      `json:"last_sync_at"`
	LastAdvance *time.Time      `json:"last_advance_at"`
	Version     int             `json:"version"`
	Phase       string          `json:"phase"`
	Position    *statusPosition `json:"position"`
	Pending     *statusRange    `json:"pending"`
	Last        *statusResult   `json:"last"`
	WorkBytes   int64           `json:"work_bytes"`
}
type statusPosition struct {
	File   string  `json:"file"`
	Offset uint64  `json:"offset"`
	Next   *string `json:"next"`
}
type statusRange struct {
	Start statusPosition `json:"start"`
	End   statusPosition `json:"end"`
}
type statusResult struct {
	Time    time.Time `json:"time"`
	Command string    `json:"command"`
	Outcome string    `json:"outcome"`
}

func (v *statusView) freshness(event *uint32, now time.Time) string {
	v.EventStatus = "no_event"
	if event == nil {
		return "未知（还没有可核实的源事件）"
	}
	if *event == 0 {
		v.EventStatus = "missing_timestamp"
		return "未知（源事件时间缺失）"
	}
	at := time.Unix(int64(*event), 0).UTC()
	v.SourceEvent = &at
	age := now.Unix() - at.Unix()
	if age < 0 {
		v.EventStatus = "clock_skew"
		return displayTime(&at) + "（源事件时间在未来，请核对时钟偏差）"
	}
	v.EventStatus = "known"
	v.Age = &age
	return fmt.Sprintf("%s（距今 %d 秒）", displayTime(&at), age)
}

func displayTime(t *time.Time) string {
	if t == nil {
		return "未知"
	}
	return t.Format(time.RFC3339Nano)
}

func publicLog(name string) string {
	parts := binlogNamePattern.FindStringSubmatch(logName(name))
	if parts == nil {
		return "unknown"
	}
	switch parts[1] {
	case "binlog.", "mysql-bin.", "mysqlbin.":
		return parts[1] + parts[2]
	}
	digest := sha256.Sum256([]byte(parts[1]))
	return fmt.Sprintf("log-%x.%s", digest[:4], parts[2])
}
func publicPosition(p position) statusPosition {
	v := statusPosition{File: publicLog(p.File), Offset: p.Offset}
	if p.Next != "" {
		next := publicLog(p.Next)
		v.Next = &next
	}
	return v
}
func (c cli) status(cfg config) error { return c.showStatus(cfg, false) }
func (c cli) showStatus(cfg config, machine bool) error {
	s, inv, err := inspectWorkspace(cfg)
	if err != nil {
		return err
	}
	view := statusView{Version: 1, Phase: "uninitialized", Storage: inv, WorkBytes: inv.total, LastSync: s.LastSync, LastAdvance: s.LastAdvance}
	if r := s.Restoring; r != nil {
		view.Phase = "interrupted"
		if r.Copied {
			view.Phase = "awaiting_target"
		}
	} else if s.TargetUUID != "" {
		pos := publicPosition(s.Position)
		view.Position = &pos
		view.Phase = "initialized"
	}
	if p := s.Pending; p != nil {
		view.Phase = "pending"
		view.Pending = &statusRange{publicPosition(p.Start), publicPosition(p.End)}
	}
	if last := s.Last; last != nil {
		if !slices.Contains([]string{"init", "sync", "setup", "doctor"}, last.Command) || !slices.Contains([]string{"success", "failed", "waiting"}, last.Outcome) {
			return errors.New("最近运行记录无效")
		}
		view.Last = &statusResult{last.Time, last.Command, last.Outcome}
	}
	freshness := view.freshness(s.EventUnix, c.now())
	if machine {
		return json.NewEncoder(c.out).Encode(view)
	}
	if r := s.Restoring; r != nil {
		if r.Copied {
			fmt.Fprintln(c.out, "物理恢复已复制，等待启动目标 MySQL 后执行 init 复验")
		} else {
			fmt.Fprintln(c.out, r.Kind, s.checkRestore())
		}
	} else if s.TargetUUID != "" {
		fmt.Fprintf(c.out, "回放位点 %s:%d\n", s.Position.File, s.Position.Offset)
	} else {
		fmt.Fprintln(c.out, "本地镜像尚未初始化")
	}
	if s.Pending != nil {
		fmt.Fprintf(c.out, "待确认回放 %s:%d 至 %s:%d\n", s.Pending.Start.File, s.Pending.Start.Offset, s.Pending.End.File, s.Pending.End.Offset)
	}
	if s.Last != nil {
		fmt.Fprintf(c.out, "最近运行 %s %s %s\n日志 %s\n", s.Last.Time.Format(time.RFC3339), s.Last.Command, s.Last.Outcome, s.Last.Log)
	}

	fmt.Fprintln(c.out, "最近同步成功", displayTime(view.LastSync))
	fmt.Fprintln(c.out, "最近位点推进", displayTime(view.LastAdvance))
	fmt.Fprintln(c.out, "已回放源事件", freshness)
	inv.print(c.out, cfg)
	return nil
}
