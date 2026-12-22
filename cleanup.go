package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
)

func verifyPreview(ctx context.Context, cfg config, inv *inventory, d archiveDecision) error {
	path := artifactPath(cfg, d.record.artifact)
	rec, ok := readIndex(path+".json", inv.entries[path+".json"])
	if !ok || rec != d.record {
		return errors.New("索引变化，停止预览")
	}
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !os.SameFile(info, inv.entries[path]) {
		return errors.New("归档身份变化，停止预览")
	}
	hash := sha256.New()
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		_, err = io.CopyN(hash, file, 1<<20)
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
	}
	if hex.EncodeToString(hash.Sum(nil)) != rec.Digest {
		return fmt.Errorf("%s SHA256 不符，停止预览", d.File)
	}
	return nil
}
func (c cli) preview(ctx context.Context, cfg config, keep int) error {
	s, inv, err := inspectWorkspace(cfg)
	if err != nil {
		return err
	}
	if s.Restoring != nil || s.Pending != nil || s.TargetUUID == "" {
		return errors.New("镜像尚未就绪或存在待确认回放，停止预览")
	}
	if !inv.Complete {
		return errors.New("盘点不完整，请核对归档索引和文件后重试")
	}
	remaining := inv.Candidates.Count - keep
	var output strings.Builder
	fmt.Fprintln(&output, "只读预览，保留全部全量、临时文件、日志及元数据")
	var reclaim usage
	for _, d := range inv.Archives {
		if d.Reason != "candidate" {
			fmt.Fprintln(&output, "保留", d.File, reasons[d.Reason])
			continue
		}
		if err := verifyPreview(ctx, cfg, inv, d); err != nil {
			return err
		}
		if remaining <= 0 {
			fmt.Fprintln(&output, "保留", d.File, "最近候选")
			continue
		}
		remaining--
		reclaim.Count++
		reclaim.Bytes += d.Bytes
		fmt.Fprintf(&output, "预计可清理 %s %d 字节 %s\n", d.File, d.Bytes, artifactPath(cfg, d.record.artifact))
	}
	if err := inv.stable(cfg); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	fmt.Fprintf(&output, "共 %d 个归档，预计回收 %d 字节（逻辑大小，未删除文件）\n", reclaim.Count, reclaim.Bytes)
	_, err = io.WriteString(c.out, output.String())
	return err
}
