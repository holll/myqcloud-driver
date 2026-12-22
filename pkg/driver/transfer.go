package driver

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"hash/crc64"
	"io"
	"io/fs"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	cos "github.com/tencentyun/cos-go-sdk-v5"
)

const (
	// DefaultUploadConcurrency is the number of simultaneous requests for one large file.
	DefaultUploadConcurrency = 2
	// DefaultUploadPartSize is the preferred multipart chunk size in bytes.
	DefaultUploadPartSize = int64(32 << 20)

	singlePutLimit       = int64(32 << 20)
	minPartSize          = int64(1 << 20)
	maxPartSize          = int64(5 << 30)
	maxPartCount         = 10000
	maxUploadConcurrency = 16
)

// UploadOptions controls how files are uploaded to COS.
type UploadOptions struct {
	// StorageClass is a COS storage class, e.g. DEEP_ARCHIVE. An empty value
	// leaves the choice to COS. Empty directory markers always use that default.
	StorageClass string
	// Concurrency is the maximum number of in-flight parts per file (1–16).
	// Zero uses DefaultUploadConcurrency. Directory files still upload in order.
	Concurrency int
	// PartSize is the preferred multipart chunk size in bytes (1 MiB–5 GiB).
	// Zero uses DefaultUploadPartSize. The size grows if needed to fit the COS
	// part count limit. Files of at most 32 MiB always use a single PUT.
	PartSize int64
	// Progress optionally observes each file as it is uploaded.
	Progress ProgressFunc
}

// Upload uploads a file or directory with the default COS storage class.
func (c *Client) Upload(ctx context.Context, localPath, remote string) (int, error) {
	return c.UploadWithOptions(ctx, localPath, remote, UploadOptions{})
}

// UploadWithOptions uploads a file or the contents of a local directory (including
// empty subdirectories). For a file, an empty or slash-terminated remote path
// appends the local filename; otherwise the remote key is used exactly. The count
// excludes directory markers. Existing destination objects may be overwritten.
func (c *Client) UploadWithOptions(ctx context.Context, localPath, remote string, opts UploadOptions) (int, error) {
	if err := c.requireBucket(); err != nil {
		return 0, err
	}
	if opts.Concurrency == 0 {
		opts.Concurrency = DefaultUploadConcurrency
	}
	if opts.Concurrency < 1 || opts.Concurrency > maxUploadConcurrency {
		return 0, fmt.Errorf("分片并发数须为 1–%d", maxUploadConcurrency)
	}
	if opts.PartSize == 0 {
		opts.PartSize = DefaultUploadPartSize
	}
	if opts.PartSize < minPartSize || opts.PartSize > maxPartSize {
		return 0, errors.New("分片大小须为 1 MiB–5 GiB")
	}
	storageClass := strings.ToUpper(strings.TrimSpace(opts.StorageClass))
	switch storageClass {
	case "", "STANDARD", "STANDARD_IA", "ARCHIVE", "DEEP_ARCHIVE", "INTELLIGENT_TIERING",
		"MAZ_STANDARD", "MAZ_STANDARD_IA", "MAZ_ARCHIVE", "MAZ_INTELLIGENT_TIERING":
	default:
		return 0, fmt.Errorf("不支持的存储类型: %q", opts.StorageClass)
	}
	opts.StorageClass = storageClass
	if localPath == "" {
		return 0, errors.New("本地源路径不能为空")
	}
	localPath = filepath.Clean(localPath)
	info, err := os.Lstat(localPath)
	if err != nil {
		return 0, err
	}
	if !info.IsDir() {
		if !info.Mode().IsRegular() {
			return 0, fmt.Errorf("不是普通文件: %q", localPath)
		}
		if remote == "" || strings.HasSuffix(remote, "/") {
			remote += filepath.Base(localPath)
		}
		if err := c.uploadFile(ctx, func() (*os.File, error) { return os.Open(localPath) }, info, remote, opts); err != nil {
			return 0, err
		}
		return 1, nil
	}
	root, err := os.OpenRoot(localPath)
	if err != nil {
		return 0, err
	}
	defer root.Close()
	prefix := directoryPrefix(remote)
	if prefix != "" {
		if err := checkKey(prefix); err != nil {
			return 0, err
		}
	}
	count := 0
	err = fs.WalkDir(root.FS(), ".", func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		key := prefix
		if name != "." {
			key += name // io/fs supplies slash-separated paths on all platforms.
		}
		if entry.IsDir() {
			// Prefixes with children already appear as directories in COS.
			children, err := fs.ReadDir(root.FS(), name)
			if err != nil {
				return err
			}
			if len(children) == 0 && key != "" {
				return c.Mkdir(ctx, key)
			}
			return nil
		}
		if !entry.Type().IsRegular() {
			return fmt.Errorf("目录包含不支持的文件类型（如符号链接）: %q", name)
		}
		original, err := entry.Info()
		if err != nil {
			return err
		}
		local, err := filepath.Localize(name)
		if err != nil {
			return err
		}
		if err := c.uploadFile(ctx, func() (*os.File, error) { return root.Open(local) }, original, key, opts); err != nil {
			return err
		}
		count++
		return nil
	})
	return count, err
}

func (c *Client) uploadFile(ctx context.Context, open func() (*os.File, error), original fs.FileInfo, key string, opts UploadOptions) (err error) {
	if err := checkKey(key); err != nil {
		return err
	}
	file, err := open()
	if err != nil {
		return err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || !os.SameFile(original, info) {
		return fmt.Errorf("本地文件在上传前被替换: %q", file.Name())
	}
	contentType := mime.TypeByExtension(filepath.Ext(info.Name()))
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	size := info.Size()
	meter := startTransfer(opts.Progress, key, size)
	defer func() { meter.finish(err) }()
	if size <= singlePutLimit {
		var body io.Reader = io.NewSectionReader(file, 0, size)
		if size == 0 {
			body = bytes.NewReader(nil)
		}
		_, err = c.sdk.Object.Put(ctx, key, body, &cos.ObjectPutOptions{
			ObjectPutHeaderOptions: &cos.ObjectPutHeaderOptions{ContentLength: size, ContentType: contentType, XCosStorageClass: opts.StorageClass, Listener: meter.uploadListener()},
		})
	} else {
		err = c.multipartUpload(ctx, key, file, size, contentType, opts, meter)
	}
	if err != nil {
		return fmt.Errorf("上传 %q: %w", key, err)
	}
	return nil
}

func (c *Client) multipartUpload(ctx context.Context, key string, file io.ReaderAt, size int64, contentType string, opts UploadOptions, meter *transferMeter) (err error) {
	if size > maxPartCount*maxPartSize {
		return errors.New("文件大小超过 COS 分片上传上限")
	}
	chunkSize := max(opts.PartSize, (size+maxPartCount-1)/maxPartCount)
	started, _, err := c.sdk.Object.InitiateMultipartUpload(ctx, key, &cos.InitiateMultipartUploadOptions{
		ObjectPutHeaderOptions: &cos.ObjectPutHeaderOptions{ContentType: contentType, XCosStorageClass: opts.StorageClass},
	})
	if err != nil {
		return err
	}
	id := started.UploadID
	if id == "" {
		return errors.New("COS 未返回分片上传 ID")
	}
	defer func() {
		if err != nil {
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			defer cancel()
			if _, abortErr := c.sdk.Object.AbortMultipartUpload(cleanup, key, id); abortErr != nil {
				err = errors.Join(err, fmt.Errorf("清理未完成的分片上传: %w", abortErr))
			}
		}
	}()
	parts := make([]cos.Object, (size+chunkSize-1)/chunkSize)
	partsCtx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	var next atomic.Int32
	worker := func() {
		for partsCtx.Err() == nil {
			i := int(next.Add(1)) - 1
			if i >= len(parts) {
				return
			}
			offset := int64(i) * chunkSize
			n := min(chunkSize, size-offset)
			part := i + 1
			// Independent sections let each request stream and retry without
			// allocating a chunk-sized buffer or sharing a seek position.
			resp, err := c.sdk.Object.UploadPart(partsCtx, key, id, part, io.NewSectionReader(file, offset, n),
				&cos.ObjectUploadPartOptions{ContentLength: n, Listener: meter.uploadListener()})
			if err != nil {
				cancel(fmt.Errorf("上传分片 %d: %w", part, err))
				return
			}
			etag := resp.Header.Get("ETag")
			if etag == "" {
				cancel(fmt.Errorf("COS 未返回分片 %d 的 ETag", part))
				return
			}
			parts[i] = cos.Object{PartNumber: part, ETag: etag}
		}
	}

	// Finish and abort only after every part worker exits. Each worker writes
	// separate indexes, so the final parts list is already in COS request order.
	if workers := min(opts.Concurrency, len(parts)); workers == 1 {
		worker()
	} else {
		var wg sync.WaitGroup
		for range workers {
			wg.Go(worker)
		}
		wg.Wait()
	}
	if err := context.Cause(partsCtx); err != nil {
		return err
	}
	_, _, err = c.sdk.Object.CompleteMultipartUpload(ctx, key, id, &cos.CompleteMultipartUploadOptions{Parts: parts})
	return err
}

// DownloadOptions controls how objects are downloaded to the local filesystem.
type DownloadOptions struct {
	Recursive bool
	Overwrite bool
	// Progress optionally observes each file as it is downloaded.
	Progress ProgressFunc
}

// Download writes one object or all objects below a directory prefix.
func (c *Client) Download(ctx context.Context, remote, localPath string, recursive, overwrite bool) (int, error) {
	return c.DownloadWithOptions(ctx, remote, localPath, DownloadOptions{Recursive: recursive, Overwrite: overwrite})
}

// DownloadWithOptions stages files in their destination directory and publishes
// them only after verification. Recursive downloads stay inside the local root.
func (c *Client) DownloadWithOptions(ctx context.Context, remote, localPath string, opts DownloadOptions) (int, error) {
	if err := c.requireBucket(); err != nil {
		return 0, err
	}
	if localPath == "" {
		return 0, errors.New("本地目标路径不能为空")
	}
	if opts.Recursive {
		return c.downloadDirectory(ctx, remote, localPath, opts)
	}
	if err := checkKey(remote); err != nil {
		return 0, err
	}
	isDir := len(localPath) > 0 && os.IsPathSeparator(localPath[len(localPath)-1])
	info, err := os.Stat(localPath)
	if err == nil {
		isDir = isDir || info.IsDir()
	} else if !errors.Is(err, fs.ErrNotExist) {
		return 0, err
	}
	if isDir {
		name := remote[strings.LastIndex(remote, "/")+1:]
		name, err = localObjectPath(name)
		if err != nil {
			return 0, err
		}
		localPath = filepath.Join(localPath, name)
	}
	dir, name := filepath.Dir(localPath), filepath.Base(localPath)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return 0, err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return 0, err
	}
	defer root.Close()
	if err := c.downloadFile(ctx, root, remote, name, opts); err != nil {
		return 0, err
	}
	return 1, nil
}

func (c *Client) downloadDirectory(ctx context.Context, remote, localPath string, opts DownloadOptions) (int, error) {
	prefix := directoryPrefix(remote)
	if prefix != "" {
		if err := checkKey(prefix); err != nil {
			return 0, err
		}
	}
	if err := os.MkdirAll(localPath, 0o755); err != nil {
		return 0, err
	}
	root, err := os.OpenRoot(localPath)
	if err != nil {
		return 0, err
	}
	defer root.Close()
	count := 0
	found := false
	err = c.Walk(ctx, prefix, func(obj Object) error {
		found = true
		rel := strings.TrimPrefix(obj.Key, prefix)
		isMarker := strings.HasSuffix(obj.Key, "/") && obj.Size == 0
		if isMarker && rel == "" {
			return nil // Marker for the root directory itself.
		}
		if isMarker {
			rel = strings.TrimSuffix(rel, "/")
		}
		name, err := localObjectPath(rel)
		if err != nil {
			return fmt.Errorf("无法将 COS 对象 %q 映射为本地路径: %w", obj.Key, err)
		}
		if isMarker {
			return root.MkdirAll(name, 0o755)
		}
		if err := c.downloadFile(ctx, root, obj.Key, name, opts); err != nil {
			return err
		}
		count++
		return nil
	})
	if err == nil && !found && prefix != "" {
		err = fmt.Errorf("COS 前缀 %q 不存在或没有对象", prefix)
	}
	return count, err
}

func localObjectPath(key string) (string, error) {
	if key == "." || !fs.ValidPath(key) || strings.ContainsAny(key, "\\\x00") {
		return "", fmt.Errorf("不安全或不可表示的文件名 %q", key)
	}
	return filepath.Localize(key)
}

var crcTable = crc64.MakeTable(crc64.ECMA)

func (c *Client) downloadFile(ctx context.Context, root *os.Root, key, name string, opts DownloadOptions) (err error) {
	if err := checkKey(key); err != nil {
		return err
	}
	if !opts.Overwrite {
		if _, err := root.Lstat(name); err == nil {
			return fmt.Errorf("本地目标已存在（如需覆盖请启用 --overwrite）: %q", name)
		} else if !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	dir := filepath.Dir(name)
	if err := root.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tempName := filepath.Join(dir, ".qcloud-"+rand.Text()+".part")
	file, err := root.OpenFile(tempName, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	defer root.Remove(tempName)
	defer file.Close()
	meter := startTransfer(opts.Progress, key, -1)
	defer func() { meter.finish(err) }()
	if err := c.receive(ctx, key, file, meter); err != nil {
		return fmt.Errorf("下载 %q: %w", key, err)
	}
	if err := file.Sync(); err != nil {
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if opts.Overwrite {
		return root.Rename(tempName, name)
	}
	// Link publishes atomically and cannot replace an existing target, even if
	// another process created it after the earlier check.
	return root.Link(tempName, name)
}

func (c *Client) receive(ctx context.Context, key string, dest io.Writer, meter *transferMeter) error {
	// Keep net/http from implicitly inflating an object with gzip metadata.
	headers := http.Header{"Accept-Encoding": {"identity"}}
	resp, err := c.sdk.Object.Get(ctx, key, &cos.ObjectGetOptions{XOptionHeader: &headers})
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("下载响应状态异常: HTTP %d", resp.StatusCode)
	}
	hash := crc64.New(crcTable)
	dest = io.MultiWriter(dest, hash)
	if meter != nil {
		meter.setTotal(resp.ContentLength)
		dest = &progressWriter{Writer: dest, meter: meter}
	}
	n, err := io.Copy(dest, resp.Body)
	if err != nil {
		return err
	}
	if resp.ContentLength >= 0 && n != resp.ContentLength {
		return fmt.Errorf("文件大小校验失败：预期 %d 字节，收到 %d 字节", resp.ContentLength, n)
	}
	if raw := resp.Header.Get("x-cos-hash-crc64ecma"); raw != "" {
		want, err := strconv.ParseUint(raw, 10, 64)
		if err != nil || hash.Sum64() != want {
			return errors.New("COS CRC64 校验失败")
		}
	}
	return nil
}
