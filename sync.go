package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

func (j *job) availableLogs(ctx context.Context) ([]artifact, error) {
	remote, err := j.logs(ctx)
	if err != nil {
		return nil, err
	}
	seen := make(map[string]bool, len(remote))
	for _, file := range remote {
		seen[file.key()] = true
	}
	catalog, err := filepath.Glob(filepath.Join(j.cfg.WorkDir, "downloads", "*.json"))
	if err != nil {
		return nil, err
	}
	for _, entry := range catalog {
		data, err := os.ReadFile(entry)
		if err != nil {
			return nil, err
		}
		var file artifact
		if json.Unmarshal(data, &file) != nil || file.Kind != "binlog" || file.Size <= 0 || !identifier.MatchString(file.Name) || entry != artifactPath(j.cfg, file)+".json" {
			return nil, errors.New("本地归档索引无效，请重新下载或重建镜像")
		}
		info, err := os.Lstat(artifactPath(j.cfg, file))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil || !info.Mode().IsRegular() || info.Size() != file.Size {
			return nil, fmt.Errorf("本地归档大小不符: %s", file.Name)
		}
		if key := file.key(); !seen[key] {
			seen[key] = true
			remote = append(remote, file)
		}
	}
	return remote, nil
}

func (j *job) sync(ctx context.Context) error {
	if err := j.syncArchives(ctx); err != nil {
		return err
	}
	j.stage = "保存同步结果"
	next := *j.state
	now := j.cli.now()
	next.LastSync = &now
	return j.persist(next)
}

func (j *job) syncArchives(ctx context.Context) error {
	if err := j.state.checkRestore(); err != nil {
		return err
	}
	j.stage = "核对本地镜像"
	if j.state.TargetUUID == "" || j.state.Position.File == "" {
		return errors.New("请先用 init 恢复全量，或用 init --adopt 接管已恢复的本地镜像")
	}
	if err := j.checkTools(ctx, false, "", false, false); err != nil {
		return err
	}
	info, err := j.mysqlInfo(ctx)
	if err != nil {
		return err
	}
	if info.UUID != j.state.TargetUUID {
		return errors.New("当前目标 MySQL 与已初始化的本地镜像不符")
	}
	if j.state.GTID && info.GTIDMode != "ON" {
		return errors.New("目标 MySQL 的 GTID 模式已改变")
	}
	if pending := j.state.Pending; pending != nil {
		j.stage = "核对待确认回放"
		if !pending.Resumable || pending.GTIDs == "" || !j.state.GTID {
			return errors.New("上一批的提交范围无法核实，已保留原回放位点")
		}
		applied, err := j.mysqlHasGTIDs(ctx, pending.GTIDs)
		if err != nil {
			return err
		}
		if !applied {
			if err := j.checkDownloads(pending.Files); err != nil {
				return err
			}
			planned := make(gtidSet)
			for i, file := range pending.Files {
				path, err := j.download(ctx, file)
				if err != nil {
					return err
				}
				offset := uint64(4)
				if i == 0 {
					offset = pending.Start.Offset
				}
				meta, err := inspectBinlog(path, offset)
				if err != nil || meta.Anonymous {
					return errors.New("待确认批次的归档无法复验")
				}
				if err := j.checkSourceVersion(meta.Version); err != nil {
					return err
				}
				planned.merge(meta.Units)
			}
			if planned.String() != pending.GTIDs {
				return errors.New("待确认批次的 GTID 集已改变")
			}
			if err := j.apply(ctx, pending); err != nil {
				return err
			}
		} else if err := j.commitBatch(pending); err != nil {
			return err
		}
		j.log.Info("已核实并完成上次回放")
	}
	j.stage = "查询连续归档"
	files, err := j.availableLogs(ctx)
	if err != nil {
		return err
	}
	start := j.state.Position
	if start.Next != "" {
		start = position{File: start.Next, Offset: 4}
	}
	chain, err := contiguousFiles(files, start.File)
	if err != nil {
		return err
	}
	if len(chain) == 0 {
		fmt.Fprintf(j.cli.out, "当前没有可接续的新归档，位点 %s:%d\n", j.state.Position.File, j.state.Position.Offset)
		return nil
	}
	j.stage = "下载并核对回放范围"
	if err := j.checkDownloads(chain); err != nil {
		return err
	}
	var end position
	var eventUnix *uint32
	gtids := make(gtidSet)
	resumable := j.state.GTID
	for i, file := range chain {
		sourceName := archiveLogName(file.Name, start.File)
		if i > 0 && end.Next != sourceName {
			return fmt.Errorf("无法从 %s 的轮转事件接续 %s", end.File, sourceName)
		}
		if i == 0 && sourceName != start.File {
			return errors.New("归档文件名与回放位点不符")
		}
		if len(j.state.Applied) > 0 {
			last := j.state.Applied[len(j.state.Applied)-1]
			if sourceName == j.state.Position.File && last.key() != file.key() {
				return errors.New("源 binlog 文件标识已改变，无法确认连续性")
			}
		}
		path, err := j.download(ctx, file)
		if err != nil {
			return err
		}
		offset := uint64(4)
		if i == 0 {
			offset = start.Offset
		}
		meta, err := inspectBinlog(path, offset)
		if err != nil {
			return fmt.Errorf("核对 %s: %w", file.Name, err)
		}
		if err := verifyArchiveRotation(file.Name, sourceName, meta.Next); err != nil {
			return err
		}
		if err := j.checkSourceVersion(meta.Version); err != nil {
			return err
		}
		if j.state.GTID {
			complete, err := j.mysqlHasGTIDsAfter(ctx, meta.Prefix.String(), gtids.String())
			if err != nil {
				return err
			}
			if !complete {
				return errors.New("目标缺少归档起点的前序 GTID，无法确认日志连续性")
			}
		}
		resumable = resumable && !meta.Anonymous
		gtids.merge(meta.Units)
		if meta.EventUnix != nil {
			eventUnix = meta.EventUnix
		}
		end = position{File: sourceName, Offset: meta.End, Next: meta.Next}
	}
	if start == end {
		fmt.Fprintf(j.cli.out, "当前没有可接续的新归档，位点 %s:%d\n", end.File, end.Offset)
		return nil
	}
	pending := &batch{EventUnix: eventUnix, Start: start, End: end, Files: chain, GTIDs: gtids.String(), Resumable: resumable && len(gtids) > 0}
	next := *j.state
	next.Pending = pending
	if err := j.persist(next); err != nil {
		return err
	}
	return j.apply(ctx, pending)
}

func (j *job) apply(ctx context.Context, pending *batch) error {
	j.stage = "回放 binlog"
	j.log.Info("开始回放归档", "first", pending.Start.File, "offset", pending.Start.Offset, "last", pending.End.File, "files", len(pending.Files))
	if err := j.replay(ctx, pending.Files, pending.Start.Offset); err != nil {
		return err
	}
	if pending.Resumable {
		complete, err := j.mysqlHasGTIDs(ctx, pending.GTIDs)
		if err != nil {
			return err
		}
		if !complete {
			return errors.New("目标未确认本轮全部源 GTID")
		}
	}
	return j.commitBatch(pending)
}

func (j *job) commitBatch(pending *batch) error {
	j.stage = "保存回放位点"
	next := *j.state
	if next.Position != pending.End {
		now := j.cli.now()
		next.LastAdvance = &now
	}
	if pending.EventUnix != nil {
		next.EventUnix = pending.EventUnix
	}
	next.Position = pending.End
	next.Pending = nil
	next.Applied = nil
	seen := make(map[string]bool)
	for _, file := range append(append([]artifact(nil), j.state.Applied...), pending.Files...) {
		key := file.key()
		if seen[key] {
			continue
		}
		seen[key] = true
		if _, err := os.Stat(artifactPath(j.cfg, file)); err == nil || file.key() == pending.Files[len(pending.Files)-1].key() {
			file.URL = ""
			next.Applied = append(next.Applied, file)
		}
	}
	if err := j.persist(next); err != nil {
		return err
	}
	j.log.Info("回放位点已保存", "file", pending.End.File, "offset", pending.End.Offset, "files", len(pending.Files))
	fmt.Fprintf(j.cli.out, "已回放至 %s:%d\n", pending.End.File, pending.End.Offset)
	return nil
}
