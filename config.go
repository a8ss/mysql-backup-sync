package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"go.yaml.in/yaml/v3"
)

type config struct {
	Version int `yaml:"version"`
	Source  struct {
		Provider        string `yaml:"provider"`
		Region          string `yaml:"region"`
		InstanceID      string `yaml:"instance_id"`
		CredentialsFile string `yaml:"credentials_file"`
	} `yaml:"source"`
	Target struct {
		Host         string `yaml:"host"`
		Port         int    `yaml:"port"`
		User         string `yaml:"user"`
		DefaultsFile string `yaml:"mysql_defaults_file"`
	} `yaml:"target"`
	WorkDir string `yaml:"work_dir"`
	Tools   struct {
		MySQL       string `yaml:"mysql,omitempty"`
		MySQLBinlog string `yaml:"mysqlbinlog,omitempty"`
		XBStream    string `yaml:"xbstream,omitempty"`
		QPress      string `yaml:"qpress,omitempty"`
		XtraBackup  string `yaml:"xtrabackup,omitempty"`
	} `yaml:"tools,omitempty"`
	Restore struct {
		DataDir string `yaml:"datadir,omitempty"`
	} `yaml:"restore,omitempty"`
	Notifications struct {
		Bark *barkConfig `yaml:"bark,omitempty"`
	} `yaml:"notifications,omitempty"`
}

type barkConfig struct {
	ServerURL     string `yaml:"server_url"`
	DeviceKeyFile string `yaml:"device_key_file"`
}

type cdbCredentials struct {
	SecretID  string `yaml:"secret_id"`
	SecretKey string `yaml:"secret_key"`
}

var identifier = regexp.MustCompile(`^[a-zA-Z0-9_.-]+$`)

func decodeYAML(data []byte, out any) error {
	d := yaml.NewDecoder(bytes.NewReader(data))
	d.KnownFields(true)
	if err := d.Decode(out); err != nil {
		return errors.New("YAML 无效或包含未知字段")
	}
	if d.Decode(new(any)) != io.EOF {
		return errors.New("YAML 必须只有一个文档")
	}
	return nil
}

func readConfig(path string) (config, error) {
	var cfg config
	file, err := os.Open(path)
	if err != nil {
		return cfg, fmt.Errorf("打开配置文件: %w", err)
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, 1<<20+1))
	if err != nil || len(data) > 1<<20 {
		return cfg, errors.New("无法读取配置文件或文件过大")
	}
	if err := decodeYAML(data, &cfg); err != nil {
		return cfg, err
	}
	if err := cfg.validate(); err != nil {
		return cfg, err
	}
	return cfg, nil
}

func (c config) validate() error {
	if c.Version != 1 || c.Source.Provider != "tencent-cdb" {
		return errors.New("配置要求 version: 1 和 source.provider: tencent-cdb")
	}
	if !identifier.MatchString(c.Source.Region) || !identifier.MatchString(c.Source.InstanceID) || !strings.HasPrefix(c.Source.InstanceID, "cdb-") {
		return errors.New("source.region 或 source.instance_id 无效")
	}
	addr, err := netip.ParseAddr(c.Target.Host)
	if err != nil || !addr.IsLoopback() || c.Target.Port < 1 || c.Target.Port > 65535 || c.Target.User == "" {
		return errors.New("target 要求回环 IP、有效端口和 MySQL 用户")
	}
	for _, field := range []struct{ name, path string }{
		{"work_dir", c.WorkDir}, {"source.credentials_file", c.Source.CredentialsFile},
		{"target.mysql_defaults_file", c.Target.DefaultsFile},
	} {
		if !filepath.IsAbs(field.path) {
			return fmt.Errorf("%s 要求绝对路径", field.name)
		}
	}
	for _, path := range []string{c.Tools.MySQL, c.Tools.MySQLBinlog, c.Tools.XBStream, c.Tools.QPress, c.Tools.XtraBackup, c.Restore.DataDir} {
		if path != "" && !filepath.IsAbs(path) {
			return errors.New("工具及恢复目录要求绝对路径")
		}
	}
	if b := c.Notifications.Bark; b != nil {
		u, err := url.Parse(b.ServerURL)
		if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || !filepath.IsAbs(b.DeviceKeyFile) {
			return errors.New("Bark 要求 HTTPS 服务地址和绝对设备密钥路径")
		}
	}
	return nil
}

func readSecret(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, errors.New("无法打开凭据文件")
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0o077 != 0 || info.Size() > 1<<16 {
		return nil, errors.New("凭据要求普通文件和 0600 或更严格的权限")
	}
	data, err := io.ReadAll(io.LimitReader(f, 1<<16))
	if err != nil || len(bytes.TrimSpace(data)) == 0 {
		return nil, errors.New("凭据文件为空或无法读取")
	}
	return data, nil
}
