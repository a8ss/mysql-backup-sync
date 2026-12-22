package main

import (
	"bufio"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

func parseBackupPosition(text string) (position, error) {
	file, offset, ok := strings.Cut(strings.TrimSpace(text), ":")
	if !ok {
		return position{}, errors.New("备份位点应为 binlog 文件名:字节偏移")
	}
	return newPosition(file, offset)
}

func (j *job) adoptionMetadata() (restoreProgress, error) {
	if j.adoptAt.File != "" {
		return restoreProgress{Position: j.adoptAt}, nil
	}
	if j.backupFile == "" {
		return restoreProgress{}, errors.New("接管现有镜像需要提供备份位点")
	}
	path, _, err := localBackupFile(j.backupFile)
	if err != nil {
		return restoreProgress{}, err
	}
	file, err := os.Open(path)
	if err != nil {
		return restoreProgress{}, err
	}
	defer file.Close()
	if filepath.Base(path) == "xtrabackup_binlog_info" {
		return readPhysicalMetadata(file)
	}
	reader := bufio.NewReader(file)
	prefix, _ := reader.Peek(8)
	switch {
	case string(prefix) == "XBSTCK01":
		return restoreProgress{}, errors.New("接管使用已解包的 SQL 或 xtrabackup_binlog_info，也可直接提供 --backup-position")
	case len(prefix) >= 2 && prefix[0] == 0x1f && prefix[1] == 0x8b:
		unzip, err := gzip.NewReader(reader)
		if err != nil {
			return restoreProgress{}, errors.New("无法读取 gzip 全量备份")
		}
		defer unzip.Close()
		return readLogicalMetadata(unzip)
	default:
		return readLogicalMetadata(reader)
	}
}

func (j *job) adoptMirror(ctx context.Context) error {
	j.stage = "连接现有本地镜像"
	info, err := j.mysqlInfo(ctx)
	if err != nil {
		return err
	}
	j.stage = "核对接管位点"
	meta, err := j.adoptionMetadata()
	if err != nil {
		return err
	}
	if err := j.checkSourceVersion(meta.SourceVersion); err != nil {
		return err
	}
	if err := j.verifyBackupGTIDs(ctx, meta, info); err != nil {
		return err
	}
	archive, err := j.checkStartingArchive(ctx, meta.Position)
	if err != nil {
		return err
	}
	if meta.GTIDs != "" {
		present, err := j.mysqlHasGTIDs(ctx, archive.Prefix.String())
		if err != nil {
			return err
		}
		if !present {
			return errors.New("目标缺少起始归档所需的前序 GTID")
		}
	}
	if err := j.saveInitialPosition(meta, info); err != nil {
		return err
	}
	j.log.Info("已接管现有本地镜像", "file", meta.Position.File, "offset", meta.Position.Offset)
	fmt.Fprintf(j.cli.out, "已接管现有本地镜像，回放位点 %s:%d\n", meta.Position.File, meta.Position.Offset)
	return nil
}
