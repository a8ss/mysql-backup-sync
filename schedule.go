package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/xml"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
)

func writeUnit(path string, data []byte) (bool, error) {
	if previous, err := os.ReadFile(path); err == nil && bytes.Equal(previous, data) {
		return false, nil
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	return true, atomicFile(path, data, 0o600)
}

func (j *job) schedule(ctx context.Context) error {
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	binary, err := os.Executable()
	if err != nil {
		return err
	}
	binary, err = filepath.EvalSymlinks(binary)
	if err != nil {
		return err
	}
	return j.scheduleFor(ctx, runtime.GOOS, home, binary)
}

func (j *job) scheduleFor(ctx context.Context, system, home, binary string) error {
	workDir, err := filepath.EvalSymlinks(j.cfg.WorkDir)
	if err != nil {
		return err
	}
	sum := sha256.Sum256([]byte(workDir))
	name := fmt.Sprintf("mysql-backup-sync-%x", sum[:8])
	args := []string{binary, "sync", "--config", j.configPath}
	switch system {
	case "darwin":
		label := "io.mysql-backup-sync." + name
		dir := filepath.Join(home, "Library", "LaunchAgents")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
		path := filepath.Join(dir, label+".plist")
		var data bytes.Buffer
		fmt.Fprint(&data, `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict><key>Label</key><string>`, label, `</string><key>ProgramArguments</key><array>`)
		for _, arg := range args {
			data.WriteString("<string>")
			if err := xml.EscapeText(&data, []byte(arg)); err != nil {
				return err
			}
			data.WriteString("</string>")
		}
		data.WriteString("</array><key>StartCalendarInterval</key><dict><key>Minute</key><integer>0</integer></dict></dict></plist>\n")
		previous, err := os.ReadFile(path)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		domain := fmt.Sprintf("gui/%d", os.Getuid())
		if exec.CommandContext(ctx, "launchctl", "print", domain+"/"+label).Run() == nil {
			if bytes.Equal(previous, data.Bytes()) {
				break
			}
			if err := j.runTool(ctx, "", "launchctl", nil, "bootout", domain+"/"+label); err != nil {
				return err
			}
		}
		// If bootout fails, keep the old file so a retry detects the change.
		if _, err := writeUnit(path, data.Bytes()); err != nil {
			return err
		}
		if err := j.runTool(ctx, "", "launchctl", nil, "bootstrap", domain, path); err != nil {
			return err
		}
	case "linux":
		dir := filepath.Join(home, ".config", "systemd", "user")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
		escape := strings.NewReplacer("\\", "\\\\", "\"", "\\\"", "%", "%%", "$", "$$", "\n", "\\n", "\r", "\\r", "\t", "\\t")
		for i := range args {
			args[i] = `"` + escape.Replace(args[i]) + `"`
		}
		service := fmt.Sprintf("[Unit]\nDescription=MySQL Backup Sync\n\n[Service]\nType=oneshot\nExecStart=%s\n", strings.Join(args, " "))
		timer := "[Unit]\nDescription=Run MySQL Backup Sync hourly\n\n[Timer]\nOnCalendar=hourly\nPersistent=true\n\n[Install]\nWantedBy=timers.target\n"
		if _, err := writeUnit(filepath.Join(dir, name+".service"), []byte(service)); err != nil {
			return err
		}
		if _, err := writeUnit(filepath.Join(dir, name+".timer"), []byte(timer)); err != nil {
			return err
		}
		if err := j.runTool(ctx, "", "systemctl", nil, "--user", "daemon-reload"); err != nil {
			return err
		}
		if err := j.runTool(ctx, "", "systemctl", nil, "--user", "enable", "--now", name+".timer"); err != nil {
			return err
		}
	default:
		return errors.New("当前系统需要已有调度器直接运行 sync")
	}
	j.log.Info("已启用每小时任务", "name", name)
	fmt.Fprintln(j.cli.out, "已启用每小时任务", name)
	return nil
}
