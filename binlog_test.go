package main

import "testing"

func TestCDBArchiveRotation(t *testing.T) {
	const file = "cdb123_binlog_mysqlbin.000067"
	const source = "mysql-bin.000067"
	if got := archiveLogName(file, source); got != source {
		t.Fatal(got)
	}
	if err := verifyArchiveRotation(file, source, "mysql-bin.000068"); err != nil {
		t.Fatal(err)
	}
	for _, next := range []string{"", "mysqlbin.000068", "mysql-bin.000069", "other.000068"} {
		if verifyArchiveRotation(file, source, next) == nil {
			t.Fatalf("accepted mismatched rotation %q", next)
		}
	}
	if got := archiveLogName(file, "mysqlbin.000067"); got != "mysqlbin.000067" {
		t.Fatalf("changed the original server's filename to %q", got)
	}
	if got := archiveLogName("mysqlbin.000067", source); got != "mysqlbin.000067" {
		t.Fatalf("changed an unwrapped filename to %q", got)
	}
	if verifyArchiveRotation(source, source, "mysql-bin.000069") == nil || verifyArchiveRotation(source, source, "other.000068") == nil {
		t.Fatal("accepted a conflicting final Rotate for a native filename")
	}
}

func TestCDBArchiveChain(t *testing.T) {
	const source = "mysql-bin.000067"
	first := artifact{Name: "cdb123_binlog_mysqlbin.000067"}
	second := artifact{Name: "cdb123_binlog_mysqlbin.000068"}
	chain, err := contiguousFiles([]artifact{second, first}, source)
	if err != nil || len(chain) != 2 || chain[0] != first || chain[1] != second {
		t.Fatalf("unexpected chain %v, %v", chain, err)
	}
	if _, err := contiguousFiles([]artifact{second}, source); err == nil {
		t.Fatal("missing first archive accepted")
	}
	if _, err := contiguousFiles([]artifact{first, {Name: "cdb123_binlog_mysql-bin.000067"}}, source); err == nil {
		t.Fatal("ambiguous archive accepted")
	}
}
