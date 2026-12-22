package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

type mysqlInfo struct {
	UUID, DataDir, Version, GTIDMode string
	Schemas                          int
}

var uuidPattern = regexp.MustCompile(`^[[:xdigit:]]{8}(-[[:xdigit:]]{4}){3}-[[:xdigit:]]{12}$`)
var mysqlErrorNumber = regexp.MustCompile(`(?m)^ERROR ([0-9]+) \(([A-Z0-9]+)\)(?: at line ([0-9]+))?`)

func toolPath(configured, name string) (string, error) {
	if configured == "" {
		configured = name
	}
	path, err := exec.LookPath(configured)
	if err != nil {
		return "", fmt.Errorf("找不到可执行命令 %s", name)
	}
	return filepath.Abs(path)
}

func (j *job) mysqlCommand(ctx context.Context, args ...string) (*exec.Cmd, error) {
	path, err := toolPath(j.cfg.Tools.MySQL, "mysql")
	if err != nil {
		return nil, err
	}
	if _, err := readSecret(j.cfg.Target.DefaultsFile); err != nil {
		return nil, fmt.Errorf("读取 MySQL 选项文件: %w", err)
	}
	t := j.cfg.Target
	options := []string{"--defaults-file=" + t.DefaultsFile, "--protocol=TCP", "--host=" + t.Host,
		"--port=" + strconv.Itoa(t.Port), "--user=" + t.User, "--batch", "--skip-column-names", "--binary-mode=1",
		"--skip-force", "--skip-reconnect", "--local-infile=0", "--connect-timeout=5"}
	cmd := exec.CommandContext(ctx, path, append(options, args...)...)
	cmd.WaitDelay = 2 * time.Second
	cmd.Env = append(cmd.Environ(), "MYSQL_TEST_LOGIN_FILE="+filepath.Join(j.cfg.WorkDir, ".mysql-login-unused"), "MYSQL_PWD=")
	if j.lock != nil {
		cmd.ExtraFiles = []*os.File{j.lock}
	}
	return cmd, nil
}

func (j *job) mysqlQuery(ctx context.Context, query string) (string, error) {
	cmd, err := j.mysqlCommand(ctx, "--execute="+query)
	if err != nil {
		return "", err
	}
	var stderr diagnostic
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return "", commandError(ctx, "mysql", &stderr, err)
	}
	return strings.TrimRight(string(out), "\r\n"), nil
}

func (j *job) mysqlInfo(ctx context.Context) (mysqlInfo, error) {
	var info mysqlInfo
	value, err := j.mysqlQuery(ctx, `SELECT @@server_uuid, @@datadir, VERSION(), @@GLOBAL.gtid_mode,
(SELECT COUNT(*) FROM information_schema.schemata WHERE schema_name NOT IN ('information_schema','mysql','performance_schema','sys'))`)
	if err != nil {
		return info, err
	}
	fields := strings.Split(value, "\t")
	if len(fields) != 5 || !uuidPattern.MatchString(fields[0]) || !filepath.IsAbs(fields[1]) {
		return info, errors.New("无法核实目标 MySQL 的身份")
	}
	count, err := strconv.Atoi(fields[4])
	if err != nil {
		return info, errors.New("无法核实目标 MySQL 的用户库")
	}
	if err := j.checkTargetVersion(fields[2]); err != nil {
		return info, err
	}
	return mysqlInfo{fields[0], fields[1], fields[2], fields[3], count}, nil
}

func (j *job) mysqlHasGTIDs(ctx context.Context, set string) (bool, error) {
	return j.mysqlHasGTIDsAfter(ctx, set, "")
}

func (j *job) mysqlHasGTIDsAfter(ctx context.Context, set, planned string) (bool, error) {
	if set == "" {
		return true, nil
	}
	if !validGTIDCharacters(set) || !validGTIDCharacters(planned) {
		return false, errors.New("GTID 集包含不支持的格式")
	}
	// Stream the SQL rather than placing a potentially large GTID set on argv.
	query := "SELECT GTID_SUBSET(GTID_SUBTRACT('" + set + "', '" + planned + "'), @@GLOBAL.gtid_executed);\n"
	cmd, err := j.mysqlCommand(ctx)
	if err != nil {
		return false, err
	}
	var stderr diagnostic
	cmd.Stderr = &stderr
	cmd.Stdin = strings.NewReader(query)
	out, err := cmd.Output()
	if err != nil {
		return false, commandError(ctx, "核对 MySQL GTID", &stderr, err)
	}
	return strings.TrimSpace(string(out)) == "1", nil
}

func (j *job) importSQL(ctx context.Context, data io.Reader) error {
	cmd, err := j.mysqlCommand(ctx)
	if err != nil {
		return err
	}
	var stderr diagnostic
	cmd.Stdin, cmd.Stderr, cmd.Stdout = data, &stderr, io.Discard
	if err := cmd.Run(); err != nil {
		return commandError(ctx, "MySQL 全量导入", &stderr, err)
	}
	return nil
}

func (j *job) replay(ctx context.Context, files []artifact, offset uint64) error {
	path, err := toolPath(j.cfg.Tools.MySQLBinlog, "mysqlbinlog")
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	mysql, err := j.mysqlCommand(ctx)
	if err != nil {
		return err
	}
	read, write, err := os.Pipe()
	if err != nil {
		return err
	}
	defer read.Close()
	defer write.Close()
	args := []string{"--no-defaults", "--verify-binlog-checksum", fmt.Sprintf("--start-position=%d", offset)}
	for _, file := range files {
		args = append(args, artifactPath(j.cfg, file))
	}
	decode := exec.CommandContext(ctx, path, args...)
	decode.Env = mysql.Env
	decode.ExtraFiles = mysql.ExtraFiles
	decode.WaitDelay = 2 * time.Second
	var mysqlStderr, decodeStderr diagnostic
	mysql.Stdin, mysql.Stdout, mysql.Stderr = read, io.Discard, &mysqlStderr
	decode.Stdout, decode.Stderr = write, &decodeStderr
	if err := mysql.Start(); err != nil {
		return commandError(ctx, "mysql", &mysqlStderr, err)
	}
	read.Close()
	if err := decode.Start(); err != nil {
		write.Close()
		cancel()
		_ = mysql.Wait()
		return commandError(context.Background(), "mysqlbinlog", &decodeStderr, err)
	}
	write.Close()
	type completion struct {
		name   string
		stderr *diagnostic
		err    error
	}
	done := make(chan completion, 2)
	go func() { done <- completion{"mysql", &mysqlStderr, mysql.Wait()} }()
	go func() { done <- completion{"mysqlbinlog", &decodeStderr, decode.Wait()} }()
	var failure error
	for range 2 {
		result := <-done
		if result.err != nil && failure == nil {
			failure = commandError(ctx, result.name, result.stderr, result.err)
			cancel()
		}
	}
	return failure
}

type diagnostic struct{ bytes.Buffer }

func (d *diagnostic) Write(b []byte) (int, error) {
	if remaining := 8192 - d.Len(); remaining > 0 {
		_, _ = d.Buffer.Write(b[:min(len(b), remaining)])
	}
	return len(b), nil
}

func commandError(ctx context.Context, tool string, stderr *diagnostic, err error) error {
	if ctx.Err() != nil {
		return fmt.Errorf("%s 中断: %w", tool, ctx.Err())
	}
	if match := mysqlErrorNumber.FindStringSubmatch(stderr.String()); match != nil {
		return fmt.Errorf("%s 失败，MySQL 错误 %s (%s)", tool, match[1], match[2])
	}
	var status *exec.ExitError
	if errors.As(err, &status) {
		return fmt.Errorf("%s 失败，退出码 %d", tool, status.ExitCode())
	}
	return fmt.Errorf("%s 无法启动", tool)
}
