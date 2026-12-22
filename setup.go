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
	"runtime"
	"strconv"
	"strings"

	"go.yaml.in/yaml/v3"
	"golang.org/x/term"
)

type prompts struct {
	input *bufio.Reader
	file  *os.File
	out   io.Writer
}

func (c cli) prompts() (prompts, error) {
	if c.promptReader != nil {
		return *c.promptReader, nil
	}
	f, ok := c.in.(*os.File)
	if !ok || !term.IsTerminal(int(f.Fd())) {
		return prompts{}, errors.New("setup 需要交互终端，已有配置可直接运行 doctor、init 和 sync")
	}
	return prompts{bufio.NewReader(f), f, c.out}, nil
}

func (p prompts) ask(question, defaultValue string) string {
	if defaultValue != "" {
		question += " [" + defaultValue + "]"
	}
	fmt.Fprint(p.out, question+" ")
	line, _ := p.input.ReadString('\n')
	if answer := strings.TrimSpace(line); answer != "" {
		return answer
	}
	return defaultValue
}

func (p prompts) secret(question string) (string, error) {
	fmt.Fprint(p.out, question+" ")
	line, err := term.ReadPassword(int(p.file.Fd()))
	fmt.Fprintln(p.out)
	if err != nil || len(line) == 0 {
		return "", errors.New("未读取到凭据")
	}
	return string(line), nil
}

func (c cli) configure(path, home string) (config, error) {
	var cfg config
	p, err := c.prompts()
	if err != nil {
		return cfg, err
	}
	dir := filepath.Dir(path)
	cfg.Version, cfg.Source.Provider = 1, "tencent-cdb"
	cfg.WorkDir = p.ask("工作目录", filepath.Join(home, ".local", "share", "mysql-backup-sync"))
	cfg.Source.Region = p.ask("CDB 地域", "ap-guangzhou")
	cfg.Source.InstanceID = p.ask("CDB 实例 ID", "")
	cfg.Source.CredentialsFile = p.ask("CAM 凭据文件", filepath.Join(dir, "tencent-cloud.yaml"))
	cfg.Target.Host = p.ask("本地 MySQL 地址", "127.0.0.1")
	cfg.Target.Port, _ = strconv.Atoi(p.ask("本地 MySQL 端口", "3307"))
	cfg.Target.User = p.ask("本地 MySQL 回放用户", "backup_sync")
	cfg.Target.DefaultsFile = p.ask("本地 MySQL 选项文件", filepath.Join(dir, "mysql.cnf"))
	cfg.Restore.DataDir = p.ask("物理恢复数据目录，仅在本工具执行物理恢复时填写", "")
	if endpoint := p.ask("Bark HTTPS 服务地址，不启用时留空", ""); endpoint != "" {
		cfg.Notifications.Bark = &barkConfig{endpoint, p.ask("Bark 设备密钥文件", filepath.Join(dir, "bark-device-key"))}
	}
	if err := cfg.validate(); err != nil {
		return cfg, err
	}
	if err := ensureFile(cfg.Source.CredentialsFile, func() ([]byte, error) {
		id, err := p.secret("腾讯云 SecretId")
		if err != nil {
			return nil, err
		}
		key, err := p.secret("腾讯云 SecretKey")
		if err != nil {
			return nil, err
		}
		return yaml.Marshal(cdbCredentials{id, key})
	}); err != nil {
		return cfg, err
	}
	if err := ensureFile(cfg.Target.DefaultsFile, func() ([]byte, error) {
		password, err := p.secret("本地 MySQL 密码")
		if err != nil {
			return nil, err
		}
		escape := strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`, "\r", `\r`, "\t", `\t`, "\b", `\b`)
		return []byte("[client]\npassword=\"" + escape.Replace(password) + "\"\n"), nil
	}); err != nil {
		return cfg, err
	}
	if b := cfg.Notifications.Bark; b != nil {
		if err := ensureFile(b.DeviceKeyFile, func() ([]byte, error) {
			key, err := p.secret("Bark 设备密钥")
			return []byte(key + "\n"), err
		}); err != nil {
			return cfg, err
		}
	}
	return cfg, writeConfig(path, cfg)
}

func ensureFile(path string, contents func() ([]byte, error)) error {
	if _, err := os.Stat(path); err == nil {
		_, err := readSecret(path)
		return err
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	data, err := contents()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, writeErr := f.Write(data)
	return errors.Join(writeErr, f.Close())
}

func writeConfig(path string, cfg config) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	data, err := yaml.Marshal(cfg)
	if err != nil {
		return err
	}
	return atomicFile(path, data, 0o600)
}

func (j *job) setup(ctx context.Context, series string) error {
	if err := j.state.checkRestore(); err != nil {
		return err
	}
	p, err := j.cli.prompts()
	if err != nil {
		return err
	}
	return j.setupWithPrompts(ctx, series, p)
}

func (j *job) setupWithPrompts(ctx context.Context, series string, p prompts) error {
	var err error
	if j.state.TargetUUID == "" && j.state.Restoring == nil && !j.adopt && j.backupFile == "" {
		j.stage = "选择初始化方式"
		fmt.Fprintln(j.cli.out, "1. 从 CDB 下载全量备份\n2. 使用已下载的本地文件\n3. 接管已恢复的本地镜像")
		switch p.ask("选择初始化方式", "1") {
		case "1":
		case "2":
			j.backupFile = p.ask("输入本地全量备份文件路径", "")
			if j.backupFile == "" {
				return errors.New("本地全量备份文件路径不能为空")
			}
		case "3":
			j.adopt = true
		default:
			return errors.New("请选择 1、2 或 3")
		}
	}
	if j.adopt && j.state.TargetUUID == "" && j.state.Restoring == nil && j.backupFile == "" && j.adoptAt.File == "" {
		j.stage = "输入备份位点"
		j.backupFile = p.ask("输入 SQL 备份或 xtrabackup_binlog_info 路径，手动输入位点请直接回车", "")
		if j.backupFile == "" {
			j.adoptAt, err = parseBackupPosition(p.ask("输入已恢复快照的备份位点（binlog 文件名:偏移）", ""))
			if err != nil {
				return err
			}
		}
	}
	if err := j.doctor(ctx, true, series); err != nil {
		return err
	}
	if j.state.TargetUUID == "" {
		question := "确认在专用本地实例恢复全量？输入 yes"
		if j.adopt {
			question = "确认此专用 MySQL 已恢复到所选备份位点？输入 yes"
		}
		if p.ask(question, "no") != "yes" {
			if j.adopt {
				fmt.Fprintln(j.cli.out, "配置已保存，续跑时可用 init --adopt 指定备份文件或位点。")
			} else if j.backupFile == "" {
				fmt.Fprintln(j.cli.out, "配置已保存，可用 init 完成恢复。")
			} else {
				fmt.Fprintln(j.cli.out, "配置已保存，续跑时可用 init --backup-file 指定本地全量文件。")
			}
			return nil
		}
		if err := j.init(ctx); err != nil {
			return err
		}
	}
	if err := j.sync(ctx); err != nil {
		return err
	}
	if p.ask("启用每小时定时同步？输入 yes", "no") == "yes" {
		j.stage = "注册定时任务"
		return j.schedule(ctx)
	}
	return nil
}

func (j *job) doctor(ctx context.Context, install bool, series string) error {
	adopting := j.adopt && j.state.TargetUUID == ""
	if adopting && j.state.Restoring != nil {
		return errors.New("此工作目录有待校验的物理恢复，请直接运行 init 完成初始化")
	}
	physical := !adopting && j.state.TargetUUID == "" && j.cfg.Restore.DataDir != "" && j.state.Restoring == nil
	if physical && runtime.GOOS != "linux" {
		return errors.New("物理备份需要在 Linux 上准备和恢复")
	}
	packedLogical := false
	if !adopting && j.state.TargetUUID == "" && j.state.Restoring == nil {
		j.stage = "检查全量备份"
		backup, err := j.selectFullBackup(ctx)
		if err != nil {
			return err
		}
		name := backup.Name
		if backup.path != "" {
			name = backup.path
		} else {
			j.backupID = backup.ID
			j.selected = &backup.artifact
			fmt.Fprintln(j.cli.out, "候选备份 ID", backup.ID)
		}
		fmt.Fprintf(j.cli.out, "候选全量 %s (%s, %d 字节)\n", name, backup.Kind, backup.Size)
		prefix, err := j.probeFullBackup(ctx, backup)
		if err != nil {
			return err
		}
		packedLogical = !physical && prefix == "XBSTCK01"
		if err := j.checkFullSpace(backup, physical || packedLogical || strings.HasPrefix(prefix, "\x1f\x8b"), j.cfg.Restore.DataDir); err != nil {
			return err
		}
	}
	j.stage = "检查云端归档"
	list := j.logs
	if adopting || j.state.TargetUUID != "" {
		list = j.availableLogs
	}
	logs, err := list(ctx)
	if err != nil {
		return err
	}
	j.stage = "检查外部工具"
	if err := j.checkTools(ctx, install, series, physical, packedLogical); err != nil {
		return err
	}
	if bark := j.cfg.Notifications.Bark; bark != nil {
		if _, err := readSecret(bark.DeviceKeyFile); err != nil {
			return fmt.Errorf("读取 Bark 设备密钥: %w", err)
		}
	}
	if physical && j.state.Restoring == nil {
		entries, err := os.ReadDir(j.cfg.Restore.DataDir)
		if err != nil || len(entries) != 0 {
			return errors.New("物理恢复目录必须存在且为空")
		}
	} else {
		j.stage = "检查目标 MySQL"
		info, err := j.mysqlInfo(ctx)
		if err != nil {
			return err
		}
		if j.state.TargetUUID != "" && info.UUID != j.state.TargetUUID {
			return errors.New("工作目录已绑定其他本地镜像")
		}
		if j.state.TargetUUID == "" && !adopting && j.state.Restoring == nil {
			if err := j.checkSpace("目标导入", spaceNeed{path: info.DataDir, unknown: true}); err != nil {
				return err
			}
		}
		if j.state.TargetUUID != "" {
			start := j.state.Position.File
			if j.state.Position.Next != "" {
				start = j.state.Position.Next
			}
			chain, e := contiguousFiles(logs, start)
			if e != nil {
				return e
			}
			if err := j.checkDownloads(chain); err != nil {
				return err
			}
		}
		if adopting {
			j.stage = "核对接管位点"
			meta, err := j.adoptionMetadata()
			if err != nil {
				return err
			}
			if err := j.verifyBackupGTIDs(ctx, meta, info); err != nil {
				return err
			}
			if _, err := contiguousFiles(logs, meta.Position.File); err != nil {
				return err
			}
			fmt.Fprintf(j.cli.out, "接管位点 %s:%d\n", meta.Position.File, meta.Position.Offset)
		} else if j.state.TargetUUID == "" && j.state.Restoring == nil && info.Schemas != 0 {
			return errors.New("全量恢复要求空的本地镜像")
		}
		fmt.Fprintln(j.cli.out, "目标 MySQL", info.Version)
	}
	if install {
		if err := writeConfig(j.configPath, j.cfg); err != nil {
			return err
		}
	}
	fmt.Fprintln(j.cli.out, "环境检查通过。请核对源库 SELECT VERSION() 与目标及工具系列，未读取到的源版本未验证。")
	return nil
}

type tool struct {
	name string
	path *string
}

var versionNumber = regexp.MustCompile(`\b[0-9]+\.[0-9]+(?:\.[0-9]+)+\b`)

func (j *job) checkTools(ctx context.Context, install bool, series string, physical, packedLogical bool) error {
	tools := []tool{{"mysql", &j.cfg.Tools.MySQL}, {"mysqlbinlog", &j.cfg.Tools.MySQLBinlog}}
	if physical {
		tools = append(tools, tool{"xtrabackup", &j.cfg.Tools.XtraBackup})
	}
	if physical || packedLogical {
		tools = append(tools, tool{"xbstream", &j.cfg.Tools.XBStream}, tool{"qpress", &j.cfg.Tools.QPress})
	}
	var missing []string
	for _, t := range tools {
		path, err := toolPath(*t.path, t.name)
		if err != nil {
			missing = append(missing, t.name)
		} else {
			*t.path = path
		}
	}
	if len(missing) > 0 {
		if !install {
			return fmt.Errorf("缺少 %s，可执行 doctor --install --client-series 8.0 或 8.4", strings.Join(missing, ", "))
		}
		if series == "" {
			if p, err := j.cli.prompts(); err == nil {
				series = p.ask("缺少外部工具，请填写兼容的 MySQL 版本系列 8.0 或 8.4", "")
			}
		}
		if series != "8.0" && series != "8.4" {
			return errors.New("自动安装需要用 --client-series 指定兼容的 8.0 或 8.4 系列")
		}
		prefix, err := j.installTools(ctx, series, missing)
		if err != nil {
			return err
		}
		for _, t := range tools {
			if found, err := toolPath(*t.path, t.name); err == nil {
				*t.path = found
				continue
			}
			configured := ""
			if prefix != "" {
				configured = filepath.Join(prefix, "bin", t.name)
			}
			path, err := toolPath(configured, t.name)
			if err != nil {
				return err
			}
			*t.path = path
		}
	}
	return j.verifyTools(ctx, series, tools...)
}

func (j *job) installTools(ctx context.Context, series string, missing []string) (string, error) {
	var client, restore, qpress bool
	for _, name := range missing {
		switch name {
		case "mysql", "mysqlbinlog":
			client = true
		case "qpress":
			qpress = true
		default:
			restore = true
		}
	}
	switch runtime.GOOS {
	case "darwin":
		if restore || qpress {
			return "", errors.New("此备份需要兼容的 xbstream、XtraBackup 或 qpress，自动安装可在 Linux 环境使用")
		}
		formula := "mysql-client@" + series
		fmt.Fprintln(j.cli.out, "Homebrew 安装", formula)
		j.log.Info("安装依赖", "package", formula)
		if err := j.runTool(ctx, "", "brew", nil, "install", formula); err != nil {
			return "", err
		}
		out, err := exec.CommandContext(ctx, "brew", "--prefix", formula).Output()
		if err != nil || !filepath.IsAbs(strings.TrimSpace(string(out))) {
			return "", errors.New("无法找到 Homebrew 客户端安装目录")
		}
		return strings.TrimSpace(string(out)), nil
	case "linux":
		var packages []string
		if client {
			candidates := []string{"mysql-community-client"}
			if series == "8.0" {
				candidates = append(candidates, "mysql-client-8.0")
			}
			for _, name := range candidates {
				out, _ := exec.CommandContext(ctx, "apt-cache", "policy", name).Output()
				for _, line := range strings.Split(string(out), "\n") {
					if after, ok := strings.CutPrefix(strings.TrimSpace(line), "Candidate:"); ok && strings.HasPrefix(string(versionNumber.Find([]byte(after))), series+".") {
						packages = append(packages, name)
					}
				}
				if len(packages) > 0 {
					break
				}
			}
			if len(packages) == 0 {
				return "", fmt.Errorf("APT 软件源没有 MySQL %s 客户端，需先启用兼容的发行版或 MySQL 官方源", series)
			}
		}
		if restore {
			packages = append(packages, "percona-xtrabackup-"+strings.ReplaceAll(series, ".", ""))
		}
		if qpress {
			packages = append(packages, "qpress")
		}
		args := append([]string{"--no-install-recommends", "install"}, packages...)
		transaction, err := exec.CommandContext(ctx, "apt-get", append([]string{"-s"}, args...)...).Output()
		if err != nil {
			return "", errors.New("APT 未找到兼容的软件包，请核对 MySQL 或 Percona 官方源")
		}
		for _, line := range strings.Split(string(transaction), "\n") {
			fields := strings.Fields(line)
			if len(fields) >= 2 && (fields[0] == "Remv" || fields[0] == "Inst" && strings.Contains(fields[1], "server")) {
				return "", errors.New("APT 安装方案涉及卸载软件包或安装数据库服务端")
			}
		}
		fmt.Fprintln(j.cli.out, "APT 安装", strings.Join(packages, ", "))
		j.log.Info("安装依赖", "packages", packages)
		if os.Geteuid() == 0 {
			return "", j.runTool(ctx, "", "apt-get", nil, append([]string{"-y"}, args...)...)
		}
		return "", j.runTool(ctx, "", "sudo", j.cli.in, append([]string{"apt-get", "-y"}, args...)...)
	default:
		return "", errors.New("当前系统无法由向导自动安装 MySQL 客户端")
	}
}
