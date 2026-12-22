package driver

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"unicode/utf8"

	cos "github.com/tencentyun/cos-go-sdk-v5"
)

// Object describes an object or a common prefix returned by COS.
type Object struct {
	Key            string `json:"key"`
	Size           int64  `json:"size"`
	LastModified   string `json:"last_modified,omitempty"`
	ETag           string `json:"etag,omitempty"`
	StorageClass   string `json:"storage_class,omitempty"`
	StorageTier    string `json:"storage_tier,omitempty"`    // Intelligent-Tiering access tier from HEAD.
	Restore        string `json:"restore,omitempty"`         // Raw x-cos-restore header from HEAD.
	RestoreDetails string `json:"restore_details,omitempty"` // Raw x-cos-restore-status header from HEAD.
	IsPrefix       bool   `json:"is_prefix"`
}

// Page is a page of listed entries. An empty NextMarker indicates the last page.
type Page struct {
	Entries    []Object `json:"entries"`
	NextMarker string   `json:"next_marker"`
}

// List lists one page under an exact prefix. An empty prefix lists from the
// bucket root. Nonrecursive listings group objects by the '/' delimiter.
func (c *Client) List(ctx context.Context, prefix, marker string, limit int, recursive bool) (Page, error) {
	if err := c.requireBucket(); err != nil {
		return Page{}, err
	}
	if limit < 1 || limit > 1000 {
		return Page{}, errors.New("每页条数须在 1 到 1000 之间")
	}
	opt := &cos.BucketGetOptions{Prefix: prefix, Marker: marker, MaxKeys: limit, EncodingType: "url"}
	if !recursive {
		opt.Delimiter = "/"
	}
	res, _, err := c.sdk.Bucket.Get(ctx, opt)
	if err != nil {
		return Page{}, fmt.Errorf("列出对象前缀 %q: %w", prefix, err)
	}
	decode := func(s string) (string, error) {
		if res.EncodingType == "url" {
			return url.PathUnescape(s)
		}
		return s, nil
	}
	page := Page{Entries: make([]Object, 0, len(res.Contents)+len(res.CommonPrefixes))}
	for _, obj := range res.Contents {
		key, err := decode(obj.Key)
		if err != nil {
			return Page{}, fmt.Errorf("解码 COS 对象键: %w", err)
		}
		if key == "" || !strings.HasPrefix(key, prefix) {
			return Page{}, errors.New("COS 返回了不属于所请求前缀的对象键")
		}
		page.Entries = append(page.Entries, Object{
			Key: key, Size: obj.Size, LastModified: obj.LastModified, ETag: obj.ETag, StorageClass: obj.StorageClass,
		})
	}
	for _, s := range res.CommonPrefixes {
		key, err := decode(s)
		if err != nil {
			return Page{}, fmt.Errorf("解码 COS 目录前缀: %w", err)
		}
		if recursive || !strings.HasPrefix(key, prefix) || key == prefix || !strings.HasSuffix(key, "/") {
			return Page{}, errors.New("COS 返回了意外的目录前缀")
		}
		page.Entries = append(page.Entries, Object{Key: key, IsPrefix: true})
	}
	if res.IsTruncated {
		page.NextMarker, err = decode(res.NextMarker)
		if err != nil {
			return Page{}, fmt.Errorf("解码 COS 分页游标: %w", err)
		}
		if page.NextMarker == "" && recursive && len(page.Entries) > 0 {
			// With no delimiter a V1 listing can use its last key as the next marker.
			page.NextMarker = page.Entries[len(page.Entries)-1].Key
		}
		if page.NextMarker == "" || page.NextMarker == marker {
			return Page{}, errors.New("COS 返回了无效的对象分页游标")
		}
	}
	return page, nil
}

// Walk visits every object (including marker objects) under an exact prefix.
// Returning an error from visit stops the walk and returns it to the caller.
func (c *Client) Walk(ctx context.Context, prefix string, visit func(Object) error) error {
	return c.walkPages(ctx, prefix, func(entries []Object) error {
		for _, obj := range entries {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := visit(obj); err != nil {
				return err
			}
		}
		return nil
	})
}

func (c *Client) walkPages(ctx context.Context, prefix string, visit func([]Object) error) error {
	seen := make(map[string]bool)
	for marker := ""; ; {
		if err := ctx.Err(); err != nil {
			return err
		}
		page, err := c.List(ctx, prefix, marker, 1000, true)
		if err != nil {
			return err
		}
		if page.NextMarker != "" && seen[page.NextMarker] {
			return errors.New("COS 对象分页游标重复")
		}
		if err := visit(page.Entries); err != nil {
			return err
		}
		marker = page.NextMarker
		if marker == "" {
			return nil
		}
		seen[marker] = true
	}
}

// Stat returns the metadata of an exact object key.
func (c *Client) Stat(ctx context.Context, key string) (Object, error) {
	if err := c.requireBucket(); err != nil {
		return Object{}, err
	}
	if err := checkKey(key); err != nil {
		return Object{}, err
	}
	resp, err := c.sdk.Object.Head(ctx, key, nil)
	if err != nil {
		return Object{}, fmt.Errorf("查询对象 %q: %w", key, err)
	}
	return Object{
		Key: key, Size: resp.ContentLength, LastModified: resp.Header.Get("Last-Modified"),
		ETag: resp.Header.Get("ETag"), StorageClass: resp.Header.Get("x-cos-storage-class"),
		StorageTier: resp.Header.Get("x-cos-storage-tier"), Restore: resp.Header.Get("x-cos-restore"),
		RestoreDetails: resp.Header.Get("x-cos-restore-status"),
	}, nil
}

// DeletePrefix deletes the current objects under a nonempty directory prefix.
// Successful batches are not rolled back if a later batch fails. It returns the
// count of delete results confirmed by COS, not a count of historical versions.
func (c *Client) DeletePrefix(ctx context.Context, prefix string) (int, error) {
	if err := c.requireBucket(); err != nil {
		return 0, err
	}
	prefix = directoryPrefix(prefix)
	if strings.Trim(prefix, "/") == "" {
		return 0, errors.New("禁止递归删除存储桶根目录")
	}
	if err := checkKey(prefix); err != nil {
		return 0, err
	}
	deleted := 0
	err := c.walkPages(ctx, prefix, func(entries []Object) error {
		if len(entries) == 0 {
			return nil
		}
		if len(entries) > 1000 {
			return errors.New("COS 返回了超出批量删除上限的对象数")
		}
		objects := make([]cos.Object, 0, len(entries))
		requested := make(map[string]bool, len(entries))
		for _, ent := range entries {
			// encoding/xml substitutes invalid XML characters with U+FFFD.
			// Never let that substitution change the target of a deletion.
			if !utf8.ValidString(ent.Key) || strings.ContainsFunc(ent.Key, func(r rune) bool {
				return r < 0x20 && r != '\t' && r != '\n' && r != '\r' || r == 0xfffe || r == 0xffff
			}) {
				return fmt.Errorf("无法安全提交包含非 XML 字符的对象键 %q", ent.Key)
			}
			if requested[ent.Key] {
				return fmt.Errorf("COS 对象列表包含重复键 %q", ent.Key)
			}
			requested[ent.Key] = true
			objects = append(objects, cos.Object{Key: ent.Key})
		}
		res, _, err := c.sdk.Object.DeleteMulti(ctx, &cos.ObjectDeleteMultiOptions{Objects: objects})
		if err != nil {
			return err
		}
		for _, obj := range res.DeletedObjects {
			if requested[obj.Key] {
				deleted++
				delete(requested, obj.Key)
			}
		}
		if len(res.Errors) > 0 {
			first := res.Errors[0]
			return fmt.Errorf("批量删除中 %d 个对象失败，首项 %q: %s (%s)", len(res.Errors), first.Key, first.Message, first.Code)
		}
		if len(requested) > 0 {
			return fmt.Errorf("COS 未确认本批次中 %d 个对象的删除结果", len(requested))
		}
		return nil
	})
	if err != nil {
		return deleted, fmt.Errorf("删除前缀 %q（已确认 %d 项）: %w", prefix, deleted, err)
	}
	return deleted, nil
}
