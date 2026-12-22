package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

func seriesOf(v string) string {
	match := versionNumber.FindString(v)
	if match == "" {
		return ""
	}
	fields := strings.Split(match, ".")
	return fields[0] + "." + fields[1]
}

func olderSeries(v, required string) bool {
	var major, minor, rm, rn int
	if _, err := fmt.Sscanf(v, "%d.%d", &major, &minor); err != nil {
		return true
	}
	if _, err := fmt.Sscanf(required, "%d.%d", &rm, &rn); err != nil {
		return false
	}
	return major < rm || major == rm && minor < rn
}

func (j *job) verifyTools(ctx context.Context, requested string, tools ...tool) error {
	if j.versions == nil {
		j.versions = map[string]string{}
	}
	for _, t := range tools {
		path, err := toolPath(*t.path, t.name)
		if err != nil {
			return err
		}
		*t.path = path
		arg := "--version"
		if t.name == "xbstream" || t.name == "qpress" {
			arg = "--help"
		}
		probe, cancel := context.WithTimeout(ctx, 10*time.Second)
		out, err := exec.CommandContext(probe, path, arg).CombinedOutput()
		probeErr := probe.Err()
		cancel()
		text := strings.ToLower(string(out))
		named, _ := regexp.MatchString(`\b`+regexp.QuoteMeta(t.name)+`\b`, text)
		if probeErr != nil || !named || strings.Contains(text, "mariadb") || err != nil && arg != "--help" {
			return fmt.Errorf("无法复验 %s 的兼容性", t.name)
		}
		if t.name == "qpress" {
			continue
		}
		version := seriesOf(text)
		if version == "" || olderSeries(version, "8.0") {
			return fmt.Errorf("无法识别或不支持 %s 的版本", t.name)
		}
		if requested != "" && requested != version {
			return fmt.Errorf("%s 系列 %s 与指定系列 %s 不符", t.name, version, requested)
		}
		j.versions[t.name] = version
		j.log.Info("工具路径已核对", "tool", t.name, "version", versionNumber.FindString(text), "path", path)
	}
	for _, pair := range [][2]string{{"mysql", "mysqlbinlog"}, {"xtrabackup", "xbstream"}} {
		a, b := j.versions[pair[0]], j.versions[pair[1]]
		if a != "" && b != "" && a != b {
			return fmt.Errorf("%s 和 %s 的版本系列不符", pair[0], pair[1])
		}
	}
	return nil
}

func (j *job) checkTargetVersion(raw string) error {
	version := seriesOf(raw)
	if strings.Contains(strings.ToLower(raw), "mariadb") || version == "" || olderSeries(version, "8.0") {
		return errors.New("目标版本无法识别或不在 MySQL 8.0 及以上支持范围内")
	}
	if j.versions == nil {
		j.versions = map[string]string{}
	}
	if v := j.versions["mysql"]; v != "" && olderSeries(v, version) {
		return fmt.Errorf("mysql 客户端 %s 低于目标系列 %s", v, version)
	}
	j.versions["target"] = version
	return nil
}

func (j *job) checkSourceVersion(raw string) error {
	if raw == "" {
		fmt.Fprintln(j.cli.out, "缺少源版本证据，尚未验证。请用源库 SELECT VERSION() 核对备份与工具系列。")
		return nil
	}
	version := seriesOf(raw)
	if version == "" {
		return errors.New("无法识别备份源版本")
	}
	if v := j.versions["xtrabackup"]; v != "" && v != version {
		return fmt.Errorf("XtraBackup %s 不匹配物理备份源系列 %s", v, version)
	}
	for _, k := range []string{"mysqlbinlog", "target"} {
		if v := j.versions[k]; v != "" && olderSeries(v, version) {
			return fmt.Errorf("%s 版本 %s 低于备份源系列 %s", k, v, version)
		}
	}
	return nil
}

func physicalVersion(dir string) (string, error) {
	f, err := os.Open(filepath.Join(dir, "xtrabackup_info"))
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	defer f.Close()
	s := bufio.NewScanner(io.LimitReader(f, 1<<20))
	for s.Scan() {
		k, v, ok := strings.Cut(s.Text(), "=")
		if ok && strings.TrimSpace(k) == "server_version" {
			return strings.TrimSpace(v), nil
		}
	}
	return "", s.Err()
}
