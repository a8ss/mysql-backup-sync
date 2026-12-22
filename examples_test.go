package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestExampleConfig(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"config.yaml", "mysql.cnf.example", "tencent-cloud.yaml.example"} {
		b, err := os.ReadFile(filepath.Join("examples", name))
		if err != nil {
			t.Fatal(err)
		}
		data := strings.ReplaceAll(string(b), "/home/sync/.config/mysql-backup-sync", dir)
		data = strings.ReplaceAll(data, "/home/sync/.local/share/mysql-backup-sync", filepath.Join(dir, "work"))
		fixtureFile(t, filepath.Join(dir, strings.TrimSuffix(name, ".example")), data)
	}
	c, err := readConfig(filepath.Join(dir, "config.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if c.Source.InstanceID != "cdb-example" || c.Restore.DataDir != "" || c.Notifications.Bark != nil || c.WorkDir != filepath.Join(dir, "work") {
		t.Fatal("unsafe example defaults")
	}
	creds, err := readSecret(c.Source.CredentialsFile)
	if err != nil {
		t.Fatal(err)
	}
	var cam cdbCredentials
	if decodeYAML(creds, &cam) != nil || cam.SecretID != "REPLACE_WITH_CAM_SECRET_ID" || cam.SecretKey != "REPLACE_WITH_CAM_SECRET_KEY" {
		t.Fatal("CAM template")
	}
	client, err := readSecret(c.Target.DefaultsFile)
	if err != nil || strings.TrimSpace(string(client)) != "[client]\npassword=REPLACE_WITH_MYSQL_PASSWORD" {
		t.Fatal("MySQL template")
	}
	for _, path := range []string{c.Source.CredentialsFile, c.Target.DefaultsFile} {
		if err := os.Chmod(path, 0640); err != nil {
			t.Fatal(err)
		}
		if _, err := readSecret(path); err == nil {
			t.Fatal("accepted group-readable credentials")
		}
	}
}
