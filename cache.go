package main

import (
	"crypto/md5"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
)

// Keep the original binlog index layout, including its identity fields.
// Full backup records use a separate suffix so availableLogs never lists them.
type cacheRecord struct {
	artifact
	Bytes  int64  `json:"bytes"`
	Digest string `json:"sha256"`
}

func indexPath(path string, file artifact) string {
	if file.Kind == "binlog" {
		return path + ".json"
	}
	return path + ".full"
}

func checksumFile(path string, file artifact) (cacheRecord, error) {
	var record cacheRecord
	f, err := os.Open(path)
	if err != nil {
		return record, err
	}
	defer f.Close()
	sha := sha256.New()
	var hash io.Writer = sha
	expected := md5.New()
	if file.MD5 != "" {
		hash = io.MultiWriter(sha, expected)
	}
	n, err := io.Copy(hash, f)
	if err != nil {
		return record, err
	}
	if n > file.Size {
		return record, errors.New("缓存文件超过预期大小")
	}
	if n == file.Size && file.MD5 != "" && hex.EncodeToString(expected.Sum(nil)) != file.MD5 {
		return record, errors.New("全量备份 MD5 校验失败，请保留原文件并重新获取完整备份")
	}
	return cacheRecord{artifact: file, Bytes: n, Digest: hex.EncodeToString(sha.Sum(nil))}, nil
}

func writeChecksum(path, index string, file artifact, complete bool) error {
	rec, err := checksumFile(path, file)
	if err != nil {
		return err
	}
	if complete && rec.Bytes != file.Size {
		return errors.New("下载大小校验失败")
	}
	data, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	return atomicFile(index, data, 0600)
}

func verifyCached(path, index string, file artifact, size int64) error {
	var saved cacheRecord
	data, err := os.ReadFile(index)
	if err != nil || json.Unmarshal(data, &saved) != nil || saved.key() != file.key() || saved.Bytes != size || saved.Digest == "" {
		// A cloud checksum is independent evidence for an old complete backup.
		if errors.Is(err, os.ErrNotExist) && size == file.Size && file.MD5 != "" {
			return writeChecksum(path, index, file, true)
		}
		return errors.New("本地文件缺少可信摘要或索引损坏，请保留原文件并重新下载或重建镜像")
	}
	actual, err := checksumFile(path, file)
	if err != nil {
		return err
	}
	if actual.Bytes != saved.Bytes || actual.Digest != saved.Digest {
		return errors.New("本地文件 SHA256 不符，请保留原文件并重新下载或重建镜像")
	}
	return nil
}
