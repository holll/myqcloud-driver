// Package driver provides bucket-scoped file operations on Tencent Cloud COS.
package driver

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	cos "github.com/tencentyun/cos-go-sdk-v5"
)

// Config holds the COS credentials and the optional selected bucket. Bucket and
// Region may both be omitted when only listing the account's buckets.
type Config struct {
	Bucket, Region                    string
	SecretID, SecretKey, SessionToken string
}

// Client wraps Tencent Cloud's official COS SDK.
type Client struct {
	sdk    *cos.Client
	bucket BucketInfo
}

var (
	bucketName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*-[0-9]+$`)
	regionName = regexp.MustCompile(`^[a-z0-9]+(?:-[a-z0-9]+)*$`)
)

// New configures a client. Credentials are only used over HTTPS.
func New(cfg Config) (*Client, error) {
	return newClient(cfg, nil)
}

func newClient(cfg Config, transport http.RoundTripper) (*Client, error) {
	if strings.TrimSpace(cfg.SecretID) == "" || strings.TrimSpace(cfg.SecretKey) == "" {
		return nil, errors.New("COS_SECRET_ID 和 COS_SECRET_KEY 均不能为空")
	}
	if (cfg.Bucket == "") != (cfg.Region == "") {
		return nil, errors.New("请同时指定 COS 存储桶和地域（COS_BUCKET、COS_REGION 或 --bucket、--region）")
	}
	// The SDK default for Get Service is HTTP; deliberately use HTTPS instead.
	base := &cos.BaseURL{ServiceURL: &url.URL{Scheme: "https", Host: "service.cos.myqcloud.com"}}
	if cfg.Bucket != "" {
		if len(cfg.Bucket) > 63 || !bucketName.MatchString(cfg.Bucket) {
			return nil, errors.New("COS 存储桶名称须包含 APPID（例如 example-1250000000）")
		}
		if len(cfg.Region) > 63 || !regionName.MatchString(cfg.Region) {
			return nil, errors.New("无效的 COS 地域（例如 ap-guangzhou）")
		}
		var err error
		base.BucketURL, err = cos.NewBucketURL(cfg.Bucket, cfg.Region, true)
		if err != nil {
			return nil, err
		}
	}
	client := cos.NewClient(base, &http.Client{Transport: &cos.AuthorizationTransport{
		SecretID: cfg.SecretID, SecretKey: cfg.SecretKey, SessionToken: cfg.SessionToken,
		Transport: transport,
	}})
	return &Client{sdk: client, bucket: BucketInfo{Name: cfg.Bucket, Region: cfg.Region}}, nil
}

// BucketInfo describes a bucket. CreationDate is available when listing buckets.
type BucketInfo struct {
	Name         string `json:"name"`
	Region       string `json:"region"`
	CreationDate string `json:"creation_date,omitempty"`
}

// Buckets lists the buckets accessible to the current credentials.
func (c *Client) Buckets(ctx context.Context) ([]BucketInfo, error) {
	buckets := make([]BucketInfo, 0)
	seen := make(map[string]bool)
	for marker := ""; ; {
		res, _, err := c.sdk.Service.Get(ctx, &cos.ServiceGetOptions{MaxKeys: 1000, Marker: marker})
		if err != nil {
			return nil, fmt.Errorf("列出存储桶: %w", err)
		}
		for _, b := range res.Buckets {
			buckets = append(buckets, BucketInfo{Name: b.Name, Region: b.Region, CreationDate: b.CreationDate})
		}
		if !res.IsTruncated {
			return buckets, nil
		}
		marker = res.NextMarker
		if marker == "" || seen[marker] {
			return nil, errors.New("COS 返回了无效的存储桶分页游标")
		}
		seen[marker] = true
	}
}

// Info checks access to the selected bucket via HEAD Bucket.
func (c *Client) Info(ctx context.Context) (BucketInfo, error) {
	if err := c.requireBucket(); err != nil {
		return BucketInfo{}, err
	}
	if _, err := c.sdk.Bucket.Head(ctx); err != nil {
		return BucketInfo{}, fmt.Errorf("检查存储桶 %q: %w", c.bucket.Name, err)
	}
	return c.bucket, nil
}

func (c *Client) requireBucket() error {
	if c.bucket.Name == "" {
		return errors.New("请指定存储桶及地域：COS_BUCKET、COS_REGION 或 --bucket、--region")
	}
	return nil
}

func checkKey(key string) error {
	if key == "" || len(key) > 1024 || !utf8.ValidString(key) {
		return errors.New("对象键须为 1 到 1024 字节的 UTF-8 字符串")
	}
	for _, name := range strings.Split(key, "/") {
		if name == "." || name == ".." {
			return fmt.Errorf("对象键 %q 含有不支持的 . 或 .. 路径片段", key)
		}
	}
	return nil
}

func directoryPrefix(prefix string) string {
	if prefix != "" && !strings.HasSuffix(prefix, "/") {
		return prefix + "/"
	}
	return prefix
}

// Mkdir writes a zero-byte marker for the prefix; parent markers are not needed.
// An existing object at the marker key is not intentionally replaced.
func (c *Client) Mkdir(ctx context.Context, prefix string) error {
	if err := c.requireBucket(); err != nil {
		return err
	}
	key := directoryPrefix(prefix)
	if err := checkKey(key); err != nil {
		return err
	}
	exists, err := c.sdk.Object.IsExist(ctx, key)
	if err != nil {
		return fmt.Errorf("检查目录标记 %q: %w", key, err)
	}
	if exists {
		return nil
	}
	headers := http.Header{"X-Cos-Forbid-Overwrite": {"true"}}
	_, err = c.sdk.Object.Put(ctx, key, bytes.NewReader(nil), &cos.ObjectPutOptions{
		ObjectPutHeaderOptions: &cos.ObjectPutHeaderOptions{XOptionHeader: &headers},
	})
	if err != nil {
		return fmt.Errorf("创建目录标记 %q: %w", key, err)
	}
	return nil
}

// Copy performs a server-side copy of a single object within the selected bucket.
// It uses COS PutObjectCopy (source at most 5 GiB) and may overwrite the destination.
func (c *Client) Copy(ctx context.Context, src, dst string) error {
	if err := c.requireBucket(); err != nil {
		return err
	}
	if err := checkKey(src); err != nil {
		return err
	}
	if err := checkKey(dst); err != nil {
		return err
	}
	if src == dst {
		return errors.New("源对象与目标对象相同")
	}
	// The SDK parses this literal as a version selector, not as part of the key.
	if strings.Contains(src, "?versionId=") {
		return errors.New("不支持复制或移动键名包含 ?versionId= 的对象")
	}
	result, _, err := c.sdk.Object.Copy(ctx, dst, c.sdk.BaseURL.BucketURL.Host+"/"+src, nil)
	if err != nil {
		return fmt.Errorf("复制 %q 到 %q: %w", src, dst, err)
	}
	if result.ETag == "" {
		return fmt.Errorf("复制 %q 到 %q: COS 未返回目标对象的 ETag", src, dst)
	}
	return nil
}

// Move copies one object and deletes its source only after the copy succeeds.
// It is not atomic; do not modify the objects concurrently with the move.
func (c *Client) Move(ctx context.Context, src, dst string) error {
	if err := c.Copy(ctx, src, dst); err != nil {
		return err
	}
	if err := c.Delete(ctx, src); err != nil {
		return fmt.Errorf("目标 %q 已复制成功，源对象未确认删除: %w", dst, err)
	}
	return nil
}

// Delete removes a single current object (or writes a delete marker if applicable).
func (c *Client) Delete(ctx context.Context, key string) error {
	if err := c.requireBucket(); err != nil {
		return err
	}
	if err := checkKey(key); err != nil {
		return err
	}
	if _, err := c.sdk.Object.Delete(ctx, key); err != nil {
		return fmt.Errorf("删除 %q: %w", key, err)
	}
	return nil
}

// Presign generates a temporary GET URL without checking whether the object exists.
// With STS credentials it may stop working earlier, when the token expires.
func (c *Client) Presign(ctx context.Context, key string, ttl time.Duration) (string, error) {
	if err := c.requireBucket(); err != nil {
		return "", err
	}
	if err := checkKey(key); err != nil {
		return "", err
	}
	if ttl < time.Second || ttl > 7*24*time.Hour {
		return "", errors.New("有效期须在 1 秒到 7 天之间")
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	u, err := c.sdk.Object.GetPresignedURL3(ctx, http.MethodGet, key, ttl, &cos.PresignedURLOptions{EncodeDelimiter: true})
	if err != nil {
		return "", fmt.Errorf("生成 %q 的临时链接: %w", key, err)
	}
	return u.String(), nil
}
