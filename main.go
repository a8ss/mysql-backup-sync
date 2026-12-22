package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	cdb "github.com/tencentcloud/tencentcloud-sdk-go/tencentcloud/cdb/v20170320"
)

// Set once at link time for snapshots and releases.
var (
	buildVersion = "dev"
	buildCommit  = "unknown"
	buildDate    = "unknown"
)

type cli struct {
	promptReader *prompts
	clock        func() time.Time
	in           io.Reader
	out, errOut  io.Writer
	cdbEndpoint  *url.URL
	barkClient   *http.Client
}

func (c cli) now() time.Time {
	if c.clock != nil {
		return c.clock().UTC()
	}
	return time.Now().UTC()
}

type job struct {
	cli        cli
	cfg        config
	configPath string
	backupFile string
	backupID   int64
	selected   *artifact
	adopt      bool
	adoptAt    position
	state      *state
	writeState func(config, *state) error
	lock       *os.File
	log        *slog.Logger
	stage      string
	client     *http.Client
	cdb        *cdb.Client
	retries    int
	versions   map[string]string
	probeSpace func(string) (diskSpace, error)
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := (cli{in: os.Stdin, out: os.Stdout, errOut: os.Stderr}).run(ctx, os.Args[1:])
	stop()
	os.Exit(code)
}

func (c cli) run(ctx context.Context, args []string) int {
	if len(args) > 0 && args[0] == "--version" {
		if len(args) != 1 {
			fmt.Fprintln(c.errOut, "--version 不接受其他参数")
			return 2
		}
		fmt.Fprintf(c.out, "mysql-backup-sync %s commit=%s built=%s %s/%s\n", buildVersion, buildCommit, buildDate, runtime.GOOS, runtime.GOARCH)
		return 0
	}
	if len(args) == 0 || args[0] == "--help" || args[0] == "-h" {
		fmt.Fprintln(c.out, "用法: mysql-backup-sync --version\n       mysql-backup-sync {setup|doctor|init|sync|status} [--config PATH]\n       mysql-backup-sync cleanup --dry-run --keep-last N [--config PATH]")
		return 0
	}
	command := args[0]
	switch command {
	case "setup", "doctor", "init", "sync", "status", "cleanup":
	default:
		fmt.Fprintln(c.errOut, "未知子命令，使用 --help 查看用法")
		return 2
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return c.printError(errors.New("无法确定配置的默认目录"))
	}
	flags := flag.NewFlagSet(command, flag.ContinueOnError)
	flags.SetOutput(c.errOut)
	configPath := flags.String("config", filepath.Join(home, ".config", "mysql-backup-sync", "config.yaml"), "配置文件路径")
	install := command == "setup"
	var dryRun bool
	keepLast := -1
	if command == "cleanup" {
		flags.BoolVar(&dryRun, "dry-run", false, "必须明确预览，仅估算逻辑字节，不删除文件")
		flags.Func("keep-last", "按顺序保留最近 N 个候选归档（非负整数）", func(raw string) error {
			n, err := strconv.ParseUint(raw, 10, strconv.IntSize-1)
			if err != nil || keepLast >= 0 {
				return errors.New("请指定一个非负整数")
			}
			keepLast = int(n)
			return nil
		})
	}
	var jsonStatus bool
	if command == "status" {
		flags.BoolVar(&jsonStatus, "json", false, "以脱敏 JSON 输出只读状态")
	}
	var series, backupFile string
	var backupID int64
	if command == "doctor" || command == "init" {
		flags.Func("backup-id", "固定 CDB 全量备份的正整数 ID，不能与本地恢复或接管合用", func(raw string) error {
			n, err := strconv.ParseUint(raw, 10, 63)
			if err != nil || n == 0 || backupID != 0 {
				return errors.New("请仅指定一次有效的正整数备份 ID")
			}
			backupID = int64(n)
			return nil
		})
	}
	var adopt bool
	var adoptAt position
	if command == "doctor" {
		flags.BoolVar(&install, "install", false, "自动补齐缺少的工具")
	}
	if command == "setup" || command == "doctor" {
		flags.StringVar(&series, "client-series", "", "需要安装的 MySQL 客户端系列，例如 8.0 或 8.4")
	}
	if command == "setup" || command == "doctor" || command == "init" {
		flags.BoolVar(&adopt, "adopt", false, "接管已恢复的本地镜像，从备份位点接续")
		flags.Func("backup-file", "本地全量备份文件路径，接管时也可使用 xtrabackup_binlog_info", func(path string) error {
			if strings.TrimSpace(path) == "" {
				return errors.New("本地全量备份文件路径不能为空")
			}
			backupFile = path
			return nil
		})
		flags.Func("backup-position", "接管时使用的备份位点，格式为 binlog 文件名:字节偏移", func(text string) error {
			var err error
			adoptAt, err = parseBackupPosition(text)
			return err
		})
	}
	if err := flags.Parse(args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if command == "cleanup" && (!dryRun || keepLast < 0) {
		flags.Usage()
		return 2
	}
	if flags.NArg() != 0 {
		fmt.Fprintln(c.errOut, "子命令仅接受选项")
		return 2
	}
	if backupID != 0 && (backupFile != "" || adopt || adoptAt.File != "") {
		fmt.Fprintln(c.errOut, "--backup-id 不能与 --backup-file、--adopt 或 --backup-position 合用")
		return 2
	}
	missingPosition := backupFile == "" && adoptAt.File == ""
	if adoptAt.File != "" && (!adopt || backupFile != "") || adopt && command != "setup" && missingPosition {
		fmt.Fprintln(c.errOut, "接管现有镜像需搭配 --adopt，并在 --backup-file 和 --backup-position 中选一项")
		return 2
	}
	path, err := filepath.Abs(*configPath)
	if err != nil {
		return c.printError(err)
	}
	cfg, err := readConfig(path)
	if command == "setup" && errors.Is(err, os.ErrNotExist) {
		cfg, err = c.configure(path, home)
	}
	if err != nil {
		if command == "status" || command == "cleanup" {
			return c.printError(errors.New("无法读取状态配置，请核对文件和格式"))
		}
		if f, _, logErr := createLog(filepath.Dir(path), command); logErr == nil {
			slog.New(slog.NewJSONHandler(f, nil)).Error("读取配置失败", "error", err)
			f.Close()
			fmt.Fprintln(c.errOut, "日志", f.Name())
		}
		return c.printError(err)
	}
	if command == "cleanup" {
		if err := c.preview(ctx, cfg, keepLast); err != nil {
			return c.printError(err)
		}
		return 0
	}
	if command == "status" {
		if err := c.showStatus(cfg, jsonStatus); err != nil {
			if jsonStatus {
				return c.printError(errors.New("状态不可用，请核对运行状态、源身份与工作目录"))
			}
			return c.printError(err)
		}
		return 0
	}
	file, runID, err := createLog(cfg.WorkDir, command)
	if err != nil {
		return c.printError(fmt.Errorf("创建执行日志: %w", err))
	}
	defer file.Close()
	fmt.Fprintln(c.out, "日志", file.Name())
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.ResponseHeaderTimeout = 20 * time.Second
	defer transport.CloseIdleConnections()
	downloads := &http.Client{Transport: transport, CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if len(via) >= 5 {
			return errors.New("下载重定向过多")
		}
		_, err := downloadURL(req.URL.String())
		return err
	}}
	j := &job{cli: c, cfg: cfg, configPath: path, backupID: backupID, backupFile: backupFile, adopt: adopt, adoptAt: adoptAt, client: downloads, retries: 2, stage: "读取运行状态",
		log: slog.New(slog.NewJSONHandler(file, nil)).With("command", command, "instance", cfg.Source.InstanceID, "run_id", runID)}
	j.log.Info("运行开始")
	mutates := command != "doctor" || install
	if mutates {
		j.lock, err = tryLock(cfg.WorkDir)
		if err == nil && j.lock == nil {
			j.log.Info("已有任务持锁，本轮跳过")
			fmt.Fprintln(c.out, "已有任务持锁，本轮跳过")
			return 0
		}
		if j.lock != nil {
			defer j.lock.Close()
		}
	}
	if err == nil {
		j.state, err = readState(cfg)
	}
	if err == nil {
		if j.backupID != 0 && (j.state.TargetUUID != "" || j.state.Restoring != nil) && j.state.BackupID != j.backupID {
			err = errors.New("已有镜像或恢复记录与指定备份 ID 不符，不能更换全量")
		} else {
			switch command {
			case "init":
				err = j.init(ctx)
			case "sync":
				err = j.sync(ctx)
			case "doctor":
				err = j.doctor(ctx, install, series)
			case "setup":
				err = j.setup(ctx, series)
			}
		}
	}
	outcome := "success"
	if errors.Is(err, errAwaitTarget) {
		outcome, err = "waiting", nil
	} else if err != nil {
		outcome = "failed"
		j.log.Error("运行失败", "stage", j.stage, "error", err)
	}
	if mutates && j.lock != nil && j.state != nil {
		latest, stateErr := readState(cfg)
		if stateErr == nil {
			latest.Last = &result{Time: c.now(), Command: command, Outcome: outcome, Log: file.Name()}
			stateErr = saveState(cfg, latest)
		}
		if stateErr != nil {
			j.log.Error("无法保存最近运行结果", "error", stateErr)
			if err == nil {
				outcome, err, j.stage = "failed", errors.New("无法保存最近运行结果"), "保存运行结果"
			}
		}
	}
	j.log.Info("运行结束", "result", outcome)
	if err != nil {
		j.notify(ctx, command, runID, err)
		return c.printError(fmt.Errorf("%s: %w", j.stage, err))
	}
	return 0
}

func (c cli) printError(err error) int {
	fmt.Fprintln(c.errOut, err)
	return 1
}

func createLog(workDir, command string) (*os.File, string, error) {
	dir := filepath.Join(workDir, "logs")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, "", err
	}
	var random [6]byte
	if _, err := rand.Read(random[:]); err != nil {
		return nil, "", err
	}
	id := hex.EncodeToString(random[:])
	name := time.Now().UTC().Format("20060102T150405Z") + "-" + command + "-" + id + ".jsonl"
	f, err := os.OpenFile(filepath.Join(dir, name), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	return f, id, err
}

func (j *job) notify(ctx context.Context, command, id string, failure error) {
	bark := j.cfg.Notifications.Bark
	if bark == nil {
		return
	}
	key, err := readSecret(bark.DeviceKeyFile)
	if err != nil {
		j.log.Warn("Bark 推送失败", "error", err)
		return
	}
	msg := fmt.Sprintf("%s %s\n%s\n%s\n运行 ID %s", command, j.cfg.Source.InstanceID, j.stage, failure, id)
	payload, _ := json.Marshal(map[string]string{
		"device_key": strings.TrimSpace(string(key)), "title": "MySQL Backup Sync 失败", "body": msg, "group": "mysql-backup-sync",
	})
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(bark.ServerURL, "/")+"/push", bytes.NewReader(payload))
	if err != nil {
		j.log.Warn("Bark 推送失败", "error", "无法构造请求")
		return
	}
	request.Header.Set("Content-Type", "application/json")
	client := http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	if j.cli.barkClient != nil {
		client.Transport = j.cli.barkClient.Transport
	}
	response, err := client.Do(request)
	if err != nil {
		j.log.Warn("Bark 推送失败", "error", "连接失败或超时")
		return
	}
	defer response.Body.Close()
	var reply struct {
		Code int `json:"code"`
	}
	err = json.NewDecoder(io.LimitReader(response.Body, 8192)).Decode(&reply)
	if err != nil || response.StatusCode/100 != 2 || reply.Code != 200 {
		j.log.Warn("Bark 推送失败", "http_status", response.StatusCode, "bark_code", reply.Code)
		return
	}
	j.log.Info("Bark 已受理")
}
