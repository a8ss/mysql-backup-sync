package main

import (
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"
)

var dumpPosition = regexp.MustCompile(`(?im)^--[ \t]+CHANGE (?:MASTER|REPLICATION SOURCE) TO (?:MASTER|SOURCE)_LOG_FILE='([^']+)'\s*,\s*(?:MASTER|SOURCE)_LOG_POS=([0-9]+)\s*;`)
var dumpGTIDStart = regexp.MustCompile(`(?im)^[ \t]*SET\s+@@GLOBAL\.GTID_PURGED\s*=`)
var dumpGTIDs = regexp.MustCompile(`(?is)^\s*(?:/\*![^*]*\*/\s*)?'([^']*)'\s*;`)
var dumpVersion = regexp.MustCompile(`(?im)^--\s+Server version\s+([0-9]+\.[0-9]+\.[0-9]+)`)

type fullBackup struct {
	artifact
	path string
}

func (j *job) selectFullBackup(ctx context.Context) (fullBackup, error) {
	if j.backupFile == "" {
		file, err := j.backup(ctx)
		return fullBackup{artifact: file}, err
	}
	path, size, err := localBackupFile(j.backupFile)
	if err != nil {
		return fullBackup{}, err
	}
	kind := "logical"
	if j.cfg.Restore.DataDir != "" {
		kind = "physical"
	}
	return fullBackup{artifact: artifact{Name: filepath.Base(path), Size: size, Kind: kind}, path: path}, nil
}

func localBackupFile(path string) (string, int64, error) {
	if relative, ok := strings.CutPrefix(path, "~/"); ok {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", 0, fmt.Errorf("解析本地全量备份路径: %w", err)
		}
		path = filepath.Join(home, relative)
	}
	path, err := filepath.Abs(path)
	if err != nil {
		return "", 0, fmt.Errorf("解析本地全量备份路径: %w", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		return "", 0, fmt.Errorf("检查本地全量备份: %w", err)
	}
	if !info.Mode().IsRegular() || info.Size() == 0 {
		return "", 0, errors.New("本地全量备份必须是非空的普通文件")
	}
	return path, info.Size(), nil
}

func (j *job) probeFullBackup(ctx context.Context, backup fullBackup) (string, error) {
	if backup.path == "" {
		return j.probeDownload(ctx, backup.artifact)
	}
	f, err := os.Open(backup.path)
	if err != nil {
		return "", fmt.Errorf("打开本地全量备份: %w", err)
	}
	defer f.Close()
	prefix := make([]byte, min(int64(8), backup.Size))
	if _, err := io.ReadFull(f, prefix); err != nil {
		return "", fmt.Errorf("读取本地全量备份文件头: %w", err)
	}
	return string(prefix), nil
}

func newPosition(file, offset string) (position, error) {
	n, err := strconv.ParseUint(offset, 10, 64)
	if err != nil || n < 4 || !binlogNamePattern.MatchString(file) {
		return position{}, errors.New("全量备份的 binlog 文件或偏移无效")
	}
	return position{File: file, Offset: n}, nil
}

func logicalMetadata(path string) (restoreProgress, error) {
	f, err := os.Open(path)
	if err != nil {
		return restoreProgress{}, err
	}
	defer f.Close()
	return readLogicalMetadata(f)
}

func readLogicalMetadata(r io.Reader) (restoreProgress, error) {
	var progress restoreProgress
	data, err := io.ReadAll(io.LimitReader(r, 8<<20))
	if err != nil {
		return progress, err
	}
	match := dumpPosition.FindSubmatch(data)
	if match == nil {
		return progress, errors.New("逻辑全量未提供与快照对应的 binlog 文件和偏移")
	}
	progress.Position, err = newPosition(string(match[1]), string(match[2]))
	if m := dumpVersion.FindSubmatch(data); m != nil {
		progress.SourceVersion = string(m[1])
	}
	if loc := dumpGTIDStart.FindIndex(data); loc != nil {
		match := dumpGTIDs.FindSubmatch(data[loc[1]:])
		if match == nil {
			return restoreProgress{}, errors.New("全量备份的 GTID 元数据不完整")
		}
		progress.GTIDs = string(match[1])
		if _, ok := normalizedGTIDs(progress.GTIDs); progress.GTIDs != "" && !ok {
			return restoreProgress{}, errors.New("全量备份的 GTID 集格式未受支持")
		}
	}
	return progress, err
}

func readPhysicalMetadata(r io.Reader) (restoreProgress, error) {
	const maxMetadataSize = 8 << 20
	data, err := io.ReadAll(io.LimitReader(r, maxMetadataSize+1))
	if err != nil || len(data) > maxMetadataSize {
		return restoreProgress{}, errors.New("无法读取物理备份位点文件")
	}
	parts := strings.Fields(string(data))
	if len(parts) < 2 {
		return restoreProgress{}, errors.New("物理备份位点无效")
	}
	pos, err := newPosition(parts[0], parts[1])
	if err != nil {
		return restoreProgress{}, err
	}
	gtids := strings.Join(parts[2:], "")
	if _, ok := normalizedGTIDs(gtids); gtids != "" && !ok {
		return restoreProgress{}, errors.New("物理备份的 GTID 集格式未受支持")
	}
	return restoreProgress{Position: pos, GTIDs: gtids}, nil
}

func validGTIDCharacters(s string) bool {
	for _, r := range s {
		if !strings.ContainsRune("0123456789abcdefABCDEF-:, \r\n\t", r) {
			return false
		}
	}
	return true
}

func (j *job) runTool(ctx context.Context, tool, name string, input io.Reader, args ...string) error {
	path, err := toolPath(tool, name)
	if err != nil {
		return err
	}
	cmd := exec.CommandContext(ctx, path, args...)
	if j.lock != nil {
		cmd.ExtraFiles = []*os.File{j.lock}
	}
	var stderr diagnostic
	cmd.Stdin, cmd.Stdout, cmd.Stderr = input, io.Discard, &stderr
	cmd.WaitDelay = 2 * time.Second
	if err := cmd.Run(); err != nil {
		return commandError(ctx, name, &stderr, err)
	}
	return nil
}

func (j *job) unpackXB(ctx context.Context, source, dir string) error {
	file, err := os.Open(source)
	if err != nil {
		return err
	}
	defer file.Close()
	if err := j.runTool(ctx, j.cfg.Tools.XBStream, "xbstream", file, "-x", "-C", dir); err != nil {
		return err
	}
	return filepath.WalkDir(dir, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.Type()&os.ModeSymlink != 0 {
			return errors.New("备份解包结果包含符号链接")
		}
		if entry.Type().IsRegular() && strings.HasSuffix(path, ".qp") {
			if err := j.verifyTools(ctx, "", tool{"qpress", &j.cfg.Tools.QPress}); err != nil {
				return err
			}
			if err := j.runTool(ctx, j.cfg.Tools.QPress, "qpress", nil, "-d", path, filepath.Dir(path)); err != nil {
				return err
			}
			return os.Remove(path)
		}
		return nil
	})
}

func (j *job) logicalDump(ctx context.Context, backup string, dir string) (string, error) {
	f, err := os.Open(backup)
	if err != nil {
		return "", err
	}
	defer f.Close()
	var magic [8]byte
	if _, err := io.ReadFull(f, magic[:]); err != nil {
		return "", errors.New("全量备份文件过短")
	}
	switch {
	case string(magic[:]) == "XBSTCK01":
		if err := j.verifyTools(ctx, "", tool{"xbstream", &j.cfg.Tools.XBStream}); err != nil {
			return "", err
		}
		if err := j.unpackXB(ctx, backup, dir); err != nil {
			return "", err
		}
		var dumps []string
		err := filepath.WalkDir(dir, func(path string, entry os.DirEntry, err error) error {
			if err == nil && entry.Type().IsRegular() && strings.HasSuffix(path, ".sql") {
				dumps = append(dumps, path)
			}
			return err
		})
		if err != nil {
			return "", err
		}
		if len(dumps) != 1 {
			return "", errors.New("逻辑备份需要一份完整且带位点的 SQL 文件")
		}
		return dumps[0], nil
	case magic[0] == 0x1f && magic[1] == 0x8b:
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			return "", err
		}
		unzip, err := gzip.NewReader(f)
		if err != nil {
			return "", errors.New("无法读取 gzip 全量备份")
		}
		defer unzip.Close()
		path := filepath.Join(dir, "full.sql")
		out, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err != nil {
			return "", err
		}
		_, copyErr := io.Copy(out, unzip)
		return path, errors.Join(copyErr, out.Close())
	default:
		return backup, nil
	}
}

func (j *job) init(ctx context.Context) error {
	if err := j.state.checkRestore(); err != nil {
		return err
	}
	if j.adopt || j.state.TargetUUID != "" || j.state.Restoring != nil || j.cfg.Restore.DataDir == "" {
		if err := j.verifyTools(ctx, "", tool{"mysql", &j.cfg.Tools.MySQL}); err != nil {
			return err
		}
	}
	if j.state.TargetUUID != "" {
		info, err := j.mysqlInfo(ctx)
		if err != nil {
			return err
		}
		if info.UUID != j.state.TargetUUID {
			return errors.New("工作目录已绑定其他本地镜像，请用新工作目录初始化")
		}
		fmt.Fprintln(j.cli.out, "本地镜像已初始化")
		return nil
	}
	if j.state.Restoring != nil && j.state.Restoring.Copied {
		if j.adopt {
			return errors.New("此工作目录有待校验的物理恢复，请直接运行 init 完成初始化")
		}
		j.stage = "核对恢复结果"
		return j.finishPhysical(ctx)
	}
	if err := saveState(j.cfg, j.state); err != nil {
		return err
	}
	if j.adopt {
		return j.adoptMirror(ctx)
	}
	j.stage = "选择全量备份"
	backup, err := j.selectFullBackup(ctx)
	if err != nil {
		return err
	}
	var info mysqlInfo
	if backup.Kind == "logical" {
		j.stage = "核对空目标"
		info, err = j.mysqlInfo(ctx)
		if err != nil {
			return err
		}
		if info.Schemas != 0 {
			return errors.New("全量恢复需要无用户库的独立 MySQL 实例")
		}
	} else if runtime.GOOS != "linux" {
		return errors.New("物理备份需要在 Linux 上准备和恢复")
	} else if err := j.verifyTools(ctx, "", tool{"xtrabackup", &j.cfg.Tools.XtraBackup}, tool{"xbstream", &j.cfg.Tools.XBStream}); err != nil {
		return err
	}
	path := backup.path
	targetDir := info.DataDir
	if backup.Kind == "physical" {
		targetDir = j.cfg.Restore.DataDir
	}
	if err := j.checkFullSpace(backup, backup.Kind == "physical", targetDir); err != nil {
		return err
	}
	if path == "" {
		j.backupID = backup.ID
		j.stage = "下载全量备份"
		path, err = j.download(ctx, backup.artifact)
		if err != nil {
			return err
		}
	} else {
		j.log.Info("使用本地全量备份", "file", backup.Name, "bytes", backup.Size)
		fmt.Fprintln(j.cli.out, "使用本地全量备份", path)
	}
	dir, err := os.MkdirTemp(j.cfg.WorkDir, "restore-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	if backup.Kind == "physical" {
		return j.restorePhysical(ctx, path, dir, backup.CloudGTIDs)
	}
	j.stage = "读取备份位点"
	if err := j.checkSpace("解包", spaceNeed{path: j.cfg.WorkDir, unknown: true}); err != nil {
		return err
	}
	dump, err := j.logicalDump(ctx, path, dir)
	if err != nil {
		return err
	}
	meta, err := logicalMetadata(dump)
	if err != nil {
		return err
	}
	if err := checkCloudGTIDs(backup.CloudGTIDs, meta.GTIDs); err != nil {
		return err
	}
	if err := j.checkSourceVersion(meta.SourceVersion); err != nil {
		return err
	}
	if meta.GTIDs != "" && info.GTIDMode != "ON" {
		return errors.New("此全量备份需要启用 GTID 的目标 MySQL")
	}
	if _, err := j.checkStartingArchive(ctx, meta.Position); err != nil {
		return err
	}
	j.stage = "恢复逻辑全量"
	if err := j.checkSpace("目标导入", spaceNeed{path: info.DataDir, unknown: true}); err != nil {
		return err
	}
	data, err := os.Open(dump)
	if err != nil {
		return err
	}
	defer data.Close()
	meta.Kind, meta.TargetUUID, meta.Endpoint = "logical", info.UUID, j.targetEndpoint()
	if err := j.recordRestore(meta); err != nil {
		return err
	}
	if err := j.importSQL(ctx, data); err != nil {
		return errors.Join(err, j.state.checkRestore())
	}
	info, err = j.mysqlInfo(ctx)
	if err != nil {
		return err
	}
	if info.UUID != meta.TargetUUID {
		return errors.New("逻辑恢复前后目标 MySQL 身份不符")
	}
	return j.finishRestore(ctx, meta, info)
}

func (j *job) targetEndpoint() string {
	return net.JoinHostPort(j.cfg.Target.Host, strconv.Itoa(j.cfg.Target.Port))
}

func (j *job) recordRestore(meta restoreProgress) error {
	next := *j.state
	next.BackupID = j.backupID
	next.Restoring = &meta
	return j.persist(next)
}

func (j *job) checkStartingArchive(ctx context.Context, start position) (binlogMeta, error) {
	files, err := j.availableLogs(ctx)
	if err != nil {
		return binlogMeta{}, err
	}
	chain, err := contiguousFiles(files, start.File)
	if err != nil || len(chain) == 0 {
		return binlogMeta{}, err
	}
	if archiveLogName(chain[0].Name, start.File) != start.File {
		return binlogMeta{}, errors.New("起始归档文件名与备份位点不符")
	}
	file, err := j.download(ctx, chain[0])
	if err != nil {
		return binlogMeta{}, err
	}
	meta, err := inspectBinlog(file, start.Offset)
	if err != nil {
		return binlogMeta{}, err
	}
	if err := j.checkSourceVersion(meta.Version); err != nil {
		return binlogMeta{}, err
	}
	return meta, verifyArchiveRotation(chain[0].Name, start.File, meta.Next)
}

func (j *job) verifyBackupGTIDs(ctx context.Context, meta restoreProgress, info mysqlInfo) error {
	if meta.GTIDs != "" {
		if info.GTIDMode != "ON" {
			return errors.New("恢复结果的 GTID 模式不符")
		}
		present, err := j.mysqlHasGTIDs(ctx, meta.GTIDs)
		if err != nil {
			return err
		}
		if !present {
			return errors.New("目标未记录全量备份的 GTID 集")
		}
	}
	return nil
}

func (j *job) saveInitialPosition(meta restoreProgress, info mysqlInfo) error {
	next := *j.state
	next.Position, next.TargetUUID, next.GTID = meta.Position, info.UUID, meta.GTIDs != ""
	next.Restoring = nil
	return j.persist(next)
}

func (j *job) finishRestore(ctx context.Context, meta restoreProgress, info mysqlInfo) error {
	j.stage = "核对恢复结果"
	if err := j.verifyBackupGTIDs(ctx, meta, info); err != nil {
		return err
	}
	if err := j.saveInitialPosition(meta, info); err != nil {
		return err
	}
	j.log.Info("全量恢复完成", "file", meta.Position.File, "offset", meta.Position.Offset)
	fmt.Fprintf(j.cli.out, "已初始化 %s:%d\n", meta.Position.File, meta.Position.Offset)
	return nil
}

func (j *job) restorePhysical(ctx context.Context, path, dir, cloudGTIDs string) error {
	j.stage = "核对物理恢复目录"
	dest := filepath.Clean(j.cfg.Restore.DataDir)
	actual, err := filepath.EvalSymlinks(dest)
	if err != nil || actual != dest || dest == "/" {
		return errors.New("物理恢复要求现有的独立空目录，路径需指向真实数据目录")
	}
	entries, err := os.ReadDir(dest)
	if err != nil || len(entries) != 0 {
		return errors.New("物理恢复的数据目录必须为空")
	}
	addr := j.targetEndpoint()
	conn, err := (&net.Dialer{Timeout: time.Second}).DialContext(ctx, "tcp", addr)
	if err == nil {
		conn.Close()
		return errors.New("请先停止目标 MySQL，再恢复物理备份")
	}
	j.stage = "准备物理备份"
	if err := j.checkSpace("物理解包", spaceNeed{path: dir, unknown: true}); err != nil {
		return err
	}
	if err := j.unpackXB(ctx, path, dir); err != nil {
		return err
	}
	if err := j.runTool(ctx, j.cfg.Tools.XtraBackup, "xtrabackup", nil, "--no-defaults", "--decompress", "--remove-original", "--target-dir="+dir); err != nil {
		return err
	}
	source, err := physicalVersion(dir)
	if err != nil {
		return err
	}
	if err := j.checkSourceVersion(source); err != nil {
		return err
	}
	if err := j.runTool(ctx, j.cfg.Tools.XtraBackup, "xtrabackup", nil, "--no-defaults", "--prepare", "--target-dir="+dir); err != nil {
		return err
	}
	f, err := os.Open(filepath.Join(dir, "xtrabackup_binlog_info"))
	if err != nil {
		return errors.New("物理备份缺少 xtrabackup_binlog_info")
	}
	meta, err := readPhysicalMetadata(f)
	f.Close()
	if err != nil {
		return err
	}
	if err := checkCloudGTIDs(cloudGTIDs, meta.GTIDs); err != nil {
		return err
	}
	meta.DataDir = dest
	meta.SourceVersion = source
	if _, err := j.checkStartingArchive(ctx, meta.Position); err != nil {
		return err
	}
	return j.copyPhysical(ctx, dir, meta)
}

func (j *job) copyPhysical(ctx context.Context, dir string, meta restoreProgress) error {
	j.stage = "复制物理备份"
	dest := meta.DataDir
	bytes, err := treeBytes(dir)
	if err != nil {
		return err
	}
	if err := j.checkSpace("物理复制", spaceNeed{path: dest, bytes: bytes}); err != nil {
		return err
	}
	meta.Kind, meta.Endpoint = "physical", j.targetEndpoint()
	if err := j.recordRestore(meta); err != nil {
		return err
	}
	if err := j.runTool(ctx, j.cfg.Tools.XtraBackup, "xtrabackup", nil, "--no-defaults", "--copy-back", "--target-dir="+dir, "--datadir="+dest); err != nil {
		return errors.Join(err, j.state.checkRestore())
	}
	meta.Copied = true
	if err := j.recordRestore(meta); err != nil {
		return err
	}
	fmt.Fprintln(j.cli.out, "已复制物理备份。启动目标 MySQL、配置回放账号后，再执行 init 校验恢复结果。")
	return errAwaitTarget
}

var errAwaitTarget = errors.New("等待启动目标 MySQL 并复验")

func (j *job) finishPhysical(ctx context.Context) error {
	info, err := j.mysqlInfo(ctx)
	if err != nil {
		return err
	}
	meta := *j.state.Restoring
	if err := j.checkSourceVersion(meta.SourceVersion); err != nil {
		return err
	}
	if meta.Endpoint != "" && meta.Endpoint != j.targetEndpoint() || meta.TargetUUID != "" && meta.TargetUUID != info.UUID {
		return errors.New("物理恢复目标身份不符")
	}
	if filepath.Clean(info.DataDir) != meta.DataDir || filepath.Clean(j.cfg.Restore.DataDir) != meta.DataDir {
		return errors.New("目标 MySQL 的数据目录与已恢复目录不符")
	}
	if _, err := j.checkStartingArchive(ctx, meta.Position); err != nil {
		return err
	}
	return j.finishRestore(ctx, meta, info)
}
