package main

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

func artifactPath(c config, file artifact) string {
	return filepath.Join(c.WorkDir, "downloads", file.key())
}

func (j *job) download(ctx context.Context, file artifact) (string, error) {
	if file.MD5 != "" {
		if b, err := hex.DecodeString(file.MD5); err != nil || len(b) != md5.Size {
			return "", errors.New("云端全量备份 MD5 格式无效")
		}
	}
	path := artifactPath(j.cfg, file)
	index := indexPath(path, file)
	if file.Kind != "binlog" {
		if file.MD5 == "" {
			j.log.Info("云端未提供 MD5，记录本地 SHA256，恢复前仍需核对文件格式和位点")
		} else {
			j.log.Info("校验全量备份大小、云端 MD5 和本地 SHA256")
		}
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return "", err
	}
	if stat, err := os.Lstat(path); err == nil {
		if !stat.Mode().IsRegular() || stat.Size() != file.Size {
			return "", fmt.Errorf("已保存的 %s 与备份大小不符", file.Name)
		}
		return path, verifyCached(path, index, file, file.Size)
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	link := file.URL
	if err := j.checkDownloads([]artifact{file}); err != nil {
		return "", err
	}
	part := path + ".part"
	err := j.retry(ctx, func() error {
		if link == "" {
			var err error
			link, err = j.refresh(ctx, file)
			if err != nil {
				return err
			}
		}
		err := j.downloadOnce(ctx, file, link, part, index)
		if errors.Is(err, errExpiredLink) {
			link = ""
			return retryError{err}
		}
		return err
	})
	if err != nil {
		if errors.Is(err, syscall.ENOSPC) {
			return "", fmt.Errorf("下载 %s 空间不足，释放空间后重试: %w", file.Name, err)
		}
		return "", fmt.Errorf("下载 %s: %w", file.Name, err)
	}
	if err := writeChecksum(part, index, file, true); err != nil {
		return "", err
	}
	if err := os.Rename(part, path); err != nil {
		return "", err
	}
	j.log.Info("下载已完成并核对大小", "file", file.Name, "bytes", file.Size)
	return path, nil
}

var errExpiredLink = errors.New("下载链接已失效")

func (j *job) downloadOnce(ctx context.Context, file artifact, link, part, index string) error {
	u, err := downloadURL(link)
	if err != nil {
		return err
	}
	if s, e := os.Lstat(part); e == nil && !s.Mode().IsRegular() {
		return errors.New("临时下载必须为普通文件")
	}
	f, err := os.OpenFile(part, os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	stat, err := f.Stat()
	if err != nil {
		return err
	}
	offset := stat.Size()
	if offset > 0 && file.MD5 == "" && verifyCached(part, index, file, offset) != nil {
		j.log.Warn("临时下载无法核实，重新请求完整文件")
		offset = 0
	}
	if offset == file.Size {
		return f.Sync()
	}
	if offset > file.Size {
		return errors.New("临时文件大于备份大小")
	}
	requestCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	idle := time.AfterFunc(time.Minute, cancel)
	defer idle.Stop()
	req, err := http.NewRequestWithContext(requestCtx, http.MethodGet, u.String(), nil)
	if err != nil {
		return errors.New("无法构造下载请求")
	}
	req.Header.Set("Accept-Encoding", "identity")
	if offset != 0 {
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-", offset))
	}
	resp, err := j.client.Do(req)
	if err != nil {
		return retryError{errors.New("下载连接失败")}
	}
	defer resp.Body.Close()
	switch status := resp.StatusCode; {
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return errExpiredLink
	case status == http.StatusTooManyRequests || status >= 500:
		return retryError{fmt.Errorf("下载 HTTP %d", status)}
	case status == http.StatusPartialContent && offset > 0:
		want := fmt.Sprintf("bytes %d-%d/%d", offset, file.Size-1, file.Size)
		if resp.Header.Get("Content-Range") != want {
			if err := f.Truncate(0); err != nil {
				return err
			}
			return retryError{errors.New("下载返回的 Content-Range 与临时文件不符，重新下载")}
		}
	case status == http.StatusRequestedRangeNotSatisfiable && offset > 0:
		if err := f.Truncate(0); err != nil {
			return err
		}
		return retryError{errors.New("服务端拒绝续传范围，重新下载")}
	case status == http.StatusOK:
		if resp.ContentLength != -1 && resp.ContentLength != file.Size {
			return errors.New("HTTP 响应大小与备份列表不符")
		}
		if stat.Size() > 0 {
			if err := f.Truncate(0); err != nil {
				return err
			}
			offset = 0
		}
	default:
		return fmt.Errorf("下载 HTTP %d", status)
	}
	if resp.ContentLength != -1 && resp.ContentLength != file.Size-offset {
		return errors.New("HTTP 响应大小与备份列表不符")
	}
	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		return err
	}
	started := time.Now()
	progress := &downloadProgress{out: j.cli.out, name: file.Name, done: offset, startBytes: offset, total: file.Size, started: started, last: started, idle: idle}
	remaining := file.Size - offset
	n, copyErr := io.Copy(f, io.TeeReader(io.LimitReader(resp.Body, remaining+1), progress))
	if n > remaining {
		if err := f.Truncate(offset); err != nil {
			return err
		}
		return errors.New("下载字节数超过备份大小")
	}
	if err := f.Sync(); err != nil {
		return err
	}
	if copyErr != nil || n != remaining {
		var fileErr *os.PathError
		if errors.As(copyErr, &fileErr) {
			return fmt.Errorf("无法写入下载文件: %w", fileErr)
		}
		if n > 0 && offset+n < file.Size && file.MD5 == "" {
			if err := writeChecksum(part, index, file, false); err != nil {
				return err
			}
		}
		return retryError{fmt.Errorf("下载中断，已保存 %d/%d 字节", offset+n, file.Size)}
	}
	progress.show(time.Now())
	return nil
}

type downloadProgress struct {
	out                     io.Writer
	name                    string
	done, startBytes, total int64
	started, last           time.Time
	idle                    *time.Timer
}

func (p *downloadProgress) Write(b []byte) (int, error) {
	p.idle.Reset(time.Minute)
	p.done += int64(len(b))
	if now := time.Now(); now.Sub(p.last) >= time.Second {
		p.show(now)
		p.last = now
	}
	return len(b), nil
}

func (p *downloadProgress) show(now time.Time) {
	speed := float64(p.done-p.startBytes) / max(now.Sub(p.started).Seconds(), 0.001)
	eta := "-"
	if speed > 0 {
		eta = (time.Duration(float64(p.total-p.done)/speed) * time.Second).String()
	}
	fmt.Fprintf(p.out, "%s %d/%d 字节 %.1f MiB/s 剩余 %s\n", p.name, p.done, p.total, speed/(1<<20), eta)
}

func (j *job) probeDownload(ctx context.Context, file artifact) (string, error) {
	var prefix string
	err := j.retry(ctx, func() error {
		u, err := downloadURL(file.URL)
		if err != nil {
			return err
		}
		probeCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		request, err := http.NewRequestWithContext(probeCtx, http.MethodGet, u.String(), nil)
		if err != nil {
			return errors.New("无法构造备份试读请求")
		}
		length := min(int64(8), file.Size)
		request.Header.Set("Range", fmt.Sprintf("bytes=0-%d", length-1))
		request.Header.Set("Accept-Encoding", "identity")
		response, err := j.client.Do(request)
		if err != nil {
			return retryError{errors.New("备份试读连接失败")}
		}
		defer response.Body.Close()
		if response.StatusCode == http.StatusTooManyRequests || response.StatusCode >= 500 {
			return retryError{fmt.Errorf("备份试读 HTTP %d", response.StatusCode)}
		}
		if response.StatusCode != 200 && response.StatusCode != 206 {
			return fmt.Errorf("备份试读 HTTP %d", response.StatusCode)
		}
		if response.StatusCode == 206 && response.Header.Get("Content-Range") != fmt.Sprintf("bytes 0-%d/%d", length-1, file.Size) {
			return errors.New("备份试读返回的大小不符")
		}
		buffer := make([]byte, length)
		_, err = io.ReadFull(response.Body, buffer)
		if err != nil {
			return retryError{errors.New("未能读取备份文件头")}
		}
		prefix = string(buffer)
		return nil
	})
	return prefix, err
}
