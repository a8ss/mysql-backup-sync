package main

import (
	"bytes"
	"runtime"
	"strings"
	"testing"
)

func TestVersionCLI(t *testing.T) {
	t.Setenv("HOME", "")
	t.Setenv("PATH", "")
	t.Setenv("USER", "fixture-private")
	var out, diag bytes.Buffer
	c := cli{out: &out, errOut: &diag}
	if c.run(t.Context(), []string{"--version"}) != 0 || out.String() != "mysql-backup-sync dev commit=unknown built=unknown "+runtime.GOOS+"/"+runtime.GOARCH+"\n" || diag.Len() > 0 {
		t.Fatal(out.String(), diag.String())
	}
	out.Reset()
	if c.run(t.Context(), []string{"--version", "init"}) != 2 || out.Len() != 0 {
		t.Fatal("invalid args")
	}
	if c.run(t.Context(), []string{"--help"}) != 0 || !strings.Contains(out.String(), "--version") {
		t.Fatal("help")
	}
}
