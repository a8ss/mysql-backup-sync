package main

import (
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

type diskSpace struct{ device, free uint64 }
type spaceNeed struct {
	path    string
	bytes   uint64
	unknown bool
}

func freeSpace(path string) (diskSpace, error) {
	var stat unix.Stat_t
	if err := unix.Stat(path, &stat); err != nil {
		return diskSpace{}, err
	}
	var fs unix.Statfs_t
	if err := unix.Statfs(path, &fs); err != nil {
		return diskSpace{}, err
	}
	count, size := uint64(fs.Bavail), uint64(fs.Bsize)
	if size == 0 || count > math.MaxUint64/size {
		return diskSpace{}, errors.New("无法计算文件系统可用空间")
	}
	return diskSpace{uint64(stat.Dev), count * size}, nil
}

func (j *job) checkSpace(stage string, needs ...spaceNeed) error {
	probe := j.probeSpace
	if probe == nil {
		probe = freeSpace
	}
	totals := make(map[uint64]uint64)
	for _, need := range needs {
		space, err := probe(need.path)
		if err != nil {
			if need.unknown && need.bytes == 0 && (errors.Is(err, os.ErrNotExist) || errors.Is(err, os.ErrPermission)) {
				fmt.Fprintf(j.cli.out, "%s %s 的可用空间与增量未知，请在目标实例核对\n", stage, need.path)
				continue
			}
			return fmt.Errorf("%s 检查 %s 空间: %w", stage, need.path, err)
		}
		total := totals[space.device]
		if need.bytes > math.MaxUint64-total {
			return fmt.Errorf("%s %s 所需空间计算溢出", stage, need.path)
		}
		total += need.bytes
		totals[space.device] = total
		if total > space.free || need.unknown && space.free == total {
			return fmt.Errorf("%s %s 空间不足，至少需要 %d 字节，可用 %d 字节，请释放空间后重试", stage, need.path, max(total, 1), space.free)
		}
		if need.unknown {
			fmt.Fprintf(j.cli.out, "%s %s 额外空间未知，已知下限 %d 字节，可用 %d 字节\n", stage, need.path, total, space.free)
		}
	}
	return nil
}

func downloadBytes(cfg config, file artifact) (uint64, error) {
	if file.Size <= 0 {
		return 0, errors.New("下载大小无效")
	}
	path := artifactPath(cfg, file)
	if info, err := os.Lstat(path); err == nil && info.Mode().IsRegular() && info.Size() == file.Size {
		return 0, nil
	}
	if part, err := os.Lstat(path + ".part"); err == nil && part.Mode().IsRegular() && part.Size() <= file.Size {
		return uint64(file.Size - part.Size()), nil
	}
	return uint64(file.Size), nil
}

func (j *job) checkDownloads(files []artifact) error {
	var total uint64
	for _, file := range files {
		bytes, err := downloadBytes(j.cfg, file)
		if err != nil {
			return err
		}
		if bytes > math.MaxUint64-total {
			return errors.New("积压归档所需空间计算溢出")
		}
		total += bytes
	}
	return j.checkSpace("下载", spaceNeed{path: j.cfg.WorkDir, bytes: total})
}

func (j *job) checkFullSpace(backup fullBackup, packed bool, target string) error {
	var bytes uint64
	if backup.path == "" {
		var err error
		bytes, err = downloadBytes(j.cfg, backup.artifact)
		if err != nil {
			return err
		}
	}
	needs := []spaceNeed{{path: j.cfg.WorkDir, bytes: bytes, unknown: packed}}
	if target != "" {
		needs = append(needs, spaceNeed{path: target, unknown: true})
	}
	return j.checkSpace("全量恢复", needs...)
}

func treeBytes(dir string) (uint64, error) {
	var total uint64
	err := filepath.WalkDir(dir, func(path string, e os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !e.Type().IsRegular() {
			return nil
		}
		info, err := e.Info()
		if err != nil {
			return err
		}
		if uint64(info.Size()) > math.MaxUint64-total {
			return errors.New("物理复制所需空间计算溢出")
		}
		total += uint64(info.Size())
		return nil
	})
	return total, err
}
