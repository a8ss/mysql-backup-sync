package main

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strings"
	"time"

	cdb "github.com/tencentcloud/tencentcloud-sdk-go/tencentcloud/cdb/v20170320"
	"github.com/tencentcloud/tencentcloud-sdk-go/tencentcloud/common"
	sdkerrors "github.com/tencentcloud/tencentcloud-sdk-go/tencentcloud/common/errors"
	"github.com/tencentcloud/tencentcloud-sdk-go/tencentcloud/common/profile"
)

type artifact struct {
	Name       string `json:"name"`
	ID         int64  `json:"id,omitempty"`
	Size       int64  `json:"size"`
	Date       string `json:"date,omitempty"`
	Kind       string `json:"kind"`
	URL        string `json:"-"`
	MD5        string `json:"-"`
	CloudGTIDs string `json:"-"`
}

func (a artifact) key() string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(fmt.Sprintf("%s/%d/%s/%d/%s", a.Kind, a.ID, a.Name, a.Size, a.Date))))
}

func (a artifact) sameMetadata(b artifact) bool {
	return a.key() == b.key() && a.MD5 == b.MD5 &&
		(a.CloudGTIDs == b.CloudGTIDs || sameGTIDs(a.CloudGTIDs, b.CloudGTIDs))
}

type retryError struct{ error }

func (j *job) retry(ctx context.Context, fn func() error) error {
	for {
		err := fn()
		var temporary retryError
		if ctx.Err() != nil || j.retries == 0 || !errors.As(err, &temporary) {
			return err
		}
		j.retries--
		j.log.Warn("重试失败的步骤", "stage", j.stage, "remaining", j.retries, "error", err)
		timer := time.NewTimer(time.Duration(2-j.retries) * 300 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

func (j *job) getCDB() (*cdb.Client, error) {
	if j.cdb != nil {
		return j.cdb, nil
	}
	data, err := readSecret(j.cfg.Source.CredentialsFile)
	if err != nil {
		return nil, fmt.Errorf("读取 CAM 凭据: %w", err)
	}
	var creds cdbCredentials
	if err := decodeYAML(data, &creds); err != nil || creds.SecretID == "" || creds.SecretKey == "" {
		return nil, errors.New("CAM 凭据需要 secret_id 和 secret_key")
	}
	p := profile.NewClientProfile()
	p.HttpProfile.ReqTimeout = 20
	p.NetworkFailureMaxRetries = 0
	p.RateLimitExceededMaxRetries = 0
	p.UnsafeRetryOnConnectionFailure = false
	if endpoint := j.cli.cdbEndpoint; endpoint != nil {
		p.HttpProfile.Scheme = endpoint.Scheme
		p.HttpProfile.Endpoint = endpoint.Host
	}
	j.cdb, err = cdb.NewClient(common.NewCredential(creds.SecretID, creds.SecretKey), j.cfg.Source.Region, p)
	return j.cdb, err
}

func apiError(action string, err error) error {
	if errors.Is(err, context.Canceled) {
		return err
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return retryError{fmt.Errorf("%s 请求超时", action)}
	}
	var sdk *sdkerrors.TencentCloudSDKError
	if !errors.As(err, &sdk) {
		return retryError{fmt.Errorf("%s 请求失败", action)}
	}
	code, request := sdk.GetCode(), sdk.GetRequestId()
	if !identifier.MatchString(code) {
		code = "Unknown"
	}
	if !identifier.MatchString(request) {
		request = "-"
	}
	safe := fmt.Errorf("%s 失败 (%s, request_id=%s)", action, code, request)
	switch {
	case strings.HasPrefix(code, "RequestLimitExceeded"), strings.HasPrefix(code, "InternalError"),
		code == "ClientError.IOError", code == "ClientError.NetworkError",
		code == "ClientError.HttpStatusCodeError" && temporaryHTTPStatus(sdk.GetMessage()):
		return retryError{safe}
	default:
		return safe
	}
}

func temporaryHTTPStatus(message string) bool {
	status, ok := strings.CutPrefix(message, "Request fail with http status code: ")
	return ok && len(status) >= 3 && (status[:3] == "429" || status[0] == '5')
}

func value[T any](p *T) T {
	if p != nil {
		return *p
	}
	var zero T
	return zero
}

const pageSize int64 = 1000

func (j *job) backups(ctx context.Context) ([]artifact, error) {
	client, err := j.getCDB()
	if err != nil {
		return nil, err
	}
	var files []artifact
	byID := make(map[int64]artifact)
	for offset := int64(0); ; {
		req := cdb.NewDescribeBackupsRequest()
		req.InstanceId, req.Offset, req.Limit = &j.cfg.Source.InstanceID, &offset, new(int64)
		*req.Limit = pageSize
		var response *cdb.DescribeBackupsResponse
		if err := j.retry(ctx, func() error {
			var err error
			response, err = client.DescribeBackupsWithContext(ctx, req)
			if err != nil {
				return apiError("DescribeBackups", err)
			}
			return nil
		}); err != nil {
			return nil, err
		}
		if response.Response == nil {
			return nil, errors.New("DescribeBackups 返回空响应")
		}
		for _, item := range response.Response.Items {
			if item != nil && j.backupID != 0 && value(item.BackupId) == j.backupID {
				flag := strings.ToLower(value(item.EncryptionFlag))
				if value(item.Method) != "full" || value(item.Status) != "SUCCESS" || flag != "" && flag != "off" || value(item.Size) <= 0 || !identifier.MatchString(value(item.Name)) || value(item.InternetUrl) == "" {
					return nil, errors.New("指定的全量备份不可用，请核对状态、加密与下载权限")
				}
			}
			if item == nil || value(item.Method) != "full" || value(item.Status) != "SUCCESS" {
				continue
			}
			if flag := strings.ToLower(value(item.EncryptionFlag)); flag != "" && flag != "off" {
				continue
			}
			file := artifact{Name: value(item.Name), ID: value(item.BackupId), Size: value(item.Size), Date: value(item.Date), Kind: value(item.Type), URL: value(item.InternetUrl),
				MD5: strings.ToLower(strings.TrimSpace(value(item.MD5))), CloudGTIDs: strings.TrimSpace(value(item.ExecutedGTIDSet))}
			if file.ID > 0 && file.Size > 0 && identifier.MatchString(file.Name) && file.URL != "" {
				if previous, found := byID[file.ID]; found {
					if !file.sameMetadata(previous) {
						return nil, errors.New("同一全量备份标识的元数据或校验信息冲突")
					}
					continue
				}
				byID[file.ID] = file
				files = append(files, file)
			}
		}
		n := int64(len(response.Response.Items))
		offset += n
		if n == 0 || offset >= value(response.Response.TotalCount) {
			break
		}
	}
	sort.Slice(files, func(i, k int) bool {
		if files[i].Date != files[k].Date {
			return files[i].Date > files[k].Date
		}
		return files[i].ID > files[k].ID
	})
	return files, nil
}

func (j *job) logs(ctx context.Context) ([]artifact, error) {
	client, err := j.getCDB()
	if err != nil {
		return nil, err
	}
	var files []artifact
	seen := make(map[string]bool)
	for offset := int64(0); ; {
		req := cdb.NewDescribeBinlogsRequest()
		req.InstanceId, req.Offset, req.Limit = &j.cfg.Source.InstanceID, &offset, new(int64)
		*req.Limit = pageSize
		var response *cdb.DescribeBinlogsResponse
		if err := j.retry(ctx, func() error {
			var err error
			response, err = client.DescribeBinlogsWithContext(ctx, req)
			if err != nil {
				return apiError("DescribeBinlogs", err)
			}
			return nil
		}); err != nil {
			return nil, err
		}
		if response.Response == nil {
			return nil, errors.New("DescribeBinlogs 返回空响应")
		}
		for _, item := range response.Response.Items {
			if item == nil || (value(item.Status) != "FINISHED" && value(item.Status) != "SUCCESS") {
				continue
			}
			file := artifact{Name: value(item.Name), Size: value(item.Size), Date: value(item.Date), Kind: "binlog", URL: value(item.InternetUrl)}
			if !identifier.MatchString(file.Name) || file.Size <= 0 {
				return nil, errors.New("DescribeBinlogs 返回无效的归档名称或大小")
			}
			if key := file.key(); !seen[key] {
				seen[key] = true
				files = append(files, file)
			}
		}
		n := int64(len(response.Response.Items))
		offset += n
		if n == 0 || offset >= value(response.Response.TotalCount) {
			break
		}
	}
	return files, nil
}

func (j *job) backup(ctx context.Context) (artifact, error) {
	files, err := j.backups(ctx)
	if err != nil {
		return artifact{}, err
	}
	for _, file := range files {
		if j.backupID != 0 && file.ID != j.backupID {
			continue
		}
		if j.selected != nil && !file.sameMetadata(*j.selected) {
			return artifact{}, errors.New("预检后全量备份元数据或校验信息已改变")
		}
		if file.Kind == "logical" && j.cfg.Restore.DataDir == "" || file.Kind == "physical" && j.cfg.Restore.DataDir != "" {
			return file, nil
		}
	}
	if j.backupID != 0 {
		return artifact{}, errors.New("指定的全量备份不存在或与恢复模式不匹配")
	}
	return artifact{}, errors.New("没有匹配恢复模式且可下载的未加密整实例全量备份，物理恢复需要配置 restore.datadir")
}

func (j *job) refresh(ctx context.Context, wanted artifact) (string, error) {
	var files []artifact
	var err error
	if wanted.Kind == "binlog" {
		files, err = j.logs(ctx)
	} else {
		files, err = j.backups(ctx)
	}
	if err != nil {
		return "", err
	}
	for _, file := range files {
		if file.key() == wanted.key() && file.URL != "" {
			if !file.sameMetadata(wanted) {
				return "", errors.New("重新取链时备份校验信息已改变")
			}
			return file.URL, nil
		}
	}
	return "", fmt.Errorf("%s 的归档已不可下载", wanted.Name)
}

func downloadURL(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || u.User != nil || u.Fragment != "" || u.Hostname() == "" {
		return nil, errors.New("下载链接无效")
	}
	if u.Scheme == "https" || u.Scheme == "http" && (u.Hostname() == "127.0.0.1" || u.Hostname() == "::1") {
		return u, nil
	}
	return nil, errors.New("下载链接要求 HTTPS")
}
