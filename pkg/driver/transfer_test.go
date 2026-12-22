package driver

import (
	"context"
	"encoding/xml"
	"fmt"
	"hash/crc64"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
)

func TestUploadDirectory(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "empty"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "中文 +.txt"), []byte("local contents"), 0o600); err != nil {
		t.Fatal(err)
	}
	var calls []string
	c := testClient(t, roundTripFunc(func(req *http.Request) (*http.Response, error) {
		calls = append(calls, req.Method+" "+req.URL.Path)
		switch {
		case req.Method == http.MethodHead:
			return xmlResponse(req, http.StatusNotFound, `<Error><Code>NoSuchKey</Code></Error>`), nil
		case req.URL.Path == "/remote/empty/":
			if req.ContentLength != 0 || req.Header.Get("x-cos-forbid-overwrite") != "true" || req.Header.Get("x-cos-storage-class") != "" {
				t.Errorf("directory marker body/header: %d, %v", req.ContentLength, req.Header)
			}
		case req.URL.Path == "/remote/中文 +.txt":
			if got := req.Header.Get("x-cos-storage-class"); got != "DEEP_ARCHIVE" {
				t.Errorf("PUT storage class = %q, want DEEP_ARCHIVE", got)
			}
			body, err := io.ReadAll(req.Body)
			if err != nil || string(body) != "local contents" || req.ContentLength != 14 {
				t.Errorf("file upload body: %q %v, length %d", body, err, req.ContentLength)
			}
			res := xmlResponse(req, http.StatusOK, "")
			res.Header.Set("x-cos-hash-crc64ecma", strconv.FormatUint(crc64.Checksum(body, crcTable), 10))
			return res, nil
		}
		return xmlResponse(req, http.StatusOK, ""), nil
	}))
	var updates []TransferProgress
	n, err := c.UploadWithOptions(context.Background(), dir, "remote", UploadOptions{
		StorageClass: " deep_archive ", Progress: func(e TransferProgress) { updates = append(updates, e) },
	})
	if err != nil || n != 1 {
		t.Fatalf("Upload() = %d, %v", n, err)
	}
	wantUpdates := []TransferProgress{
		{Key: "remote/中文 +.txt", Total: 14},
		{Key: "remote/中文 +.txt", Transferred: 14, Total: 14},
		{Key: "remote/中文 +.txt", Transferred: 14, Total: 14, Done: true},
	}
	if !reflect.DeepEqual(updates, wantUpdates) {
		t.Errorf("progress = %+v, want %+v", updates, wantUpdates)
	}
	if want := []string{"HEAD /remote/empty/", "PUT /remote/empty/", "PUT /remote/中文 +.txt"}; !reflect.DeepEqual(calls, want) {
		t.Errorf("requests = %v, want %v", calls, want)
	}
}

func TestMultipartUploadCompletesOrAborts(t *testing.T) {
	const partSize = DefaultUploadPartSize
	for _, fail := range []bool{false, true} {
		t.Run(fmt.Sprintf("fail=%v", fail), func(t *testing.T) {
			file, err := os.CreateTemp(t.TempDir(), "big-")
			if err != nil {
				t.Fatal(err)
			}
			defer file.Close()
			if err := file.Truncate(partSize + 1); err != nil {
				t.Fatal(err)
			}
			var calls []string
			storageClass := "MAZ_ARCHIVE"
			if fail {
				storageClass = "" // Exercise the default storage class with progress enabled.
			}
			c := testClient(t, roundTripFunc(func(req *http.Request) (*http.Response, error) {
				q := req.URL.Query()
				calls = append(calls, req.Method+" "+req.URL.RawQuery)
				if got := req.Header.Get("x-cos-storage-class"); q.Has("uploads") && got != storageClass || !q.Has("uploads") && got != "" {
					t.Errorf("unexpected storage class %q for %s %s", got, req.Method, req.URL)
				}
				switch {
				case q.Has("uploads"):
					return xmlResponse(req, http.StatusOK, "<InitiateMultipartUploadResult><UploadId>test-id</UploadId></InitiateMultipartUploadResult>"), nil
				case q.Has("partNumber"):
					want := partSize
					if q.Get("partNumber") == "2" {
						want = 1
						if fail {
							return xmlResponse(req, http.StatusForbidden, "<Error><Code>AccessDenied</Code></Error>"), nil
						}
					}
					h := crc64.New(crcTable)
					if n, err := io.Copy(h, req.Body); n != want || err != nil || req.ContentLength != want {
						t.Errorf("part %s: %d bytes, header %d, want %d, err %v", q.Get("partNumber"), n, req.ContentLength, want, err)
					}
					res := xmlResponse(req, http.StatusOK, "")
					res.Header.Set("x-cos-hash-crc64ecma", strconv.FormatUint(h.Sum64(), 10))
					res.Header.Set("ETag", "etag-"+q.Get("partNumber"))
					return res, nil
				case req.Method == http.MethodDelete:
					return xmlResponse(req, http.StatusNoContent, ""), nil
				default:
					var body struct {
						Parts []struct {
							PartNumber int
							ETag       string
						} `xml:"Part"`
					}
					if err := xml.NewDecoder(req.Body).Decode(&body); err != nil || len(body.Parts) != 2 ||
						body.Parts[1].PartNumber != 2 || body.Parts[1].ETag != "etag-2" {
						t.Errorf("complete body = %+v, err = %v", body, err)
					}
					return xmlResponse(req, http.StatusOK, "<CompleteMultipartUploadResult><ETag>complete</ETag></CompleteMultipartUploadResult>"), nil
				}
			}))
			var updates []TransferProgress
			n, err := c.UploadWithOptions(context.Background(), file.Name(), "large", UploadOptions{
				StorageClass: storageClass, Concurrency: 1, Progress: func(e TransferProgress) { updates = append(updates, e) },
			})
			wantBytes := partSize + 1
			if fail {
				wantBytes = partSize
			}
			if len(updates) < 3 || updates[0] != (TransferProgress{Key: "large", Total: partSize + 1}) {
				t.Fatalf("missing initial progress or data events: %d updates", len(updates))
			}
			var previous int64
			for _, e := range updates[:len(updates)-1] {
				if e.Done || e.Err != nil || e.Total != partSize+1 || e.Transferred < previous || e.Transferred > wantBytes {
					t.Fatalf("bad progress update after byte %d: %+v", previous, e)
				}
				previous = e.Transferred
			}
			if e := updates[len(updates)-1]; !e.Done || (e.Err != nil) != fail || e.Transferred != wantBytes {
				t.Fatalf("bad final progress update: %+v", e)
			}
			wantCalls := []string{"POST uploads", "PUT partNumber=1&uploadId=test-id", "PUT partNumber=2&uploadId=test-id"}
			if fail {
				if err == nil || !strings.Contains(err.Error(), "上传分片 2") || n != 0 {
					t.Errorf("Upload() = %d, %v", n, err)
				}
				wantCalls = append(wantCalls, "DELETE uploadId=test-id")
			} else {
				if err != nil || n != 1 {
					t.Errorf("Upload() = %d, %v", n, err)
				}
				wantCalls = append(wantCalls, "POST uploadId=test-id")
			}
			if !reflect.DeepEqual(calls, wantCalls) {
				t.Errorf("calls = %v, want %v", calls, wantCalls)
			}
		})
	}
}

func TestUploadRejectsUnknownStorageClass(t *testing.T) {
	c := testClient(t, roundTripFunc(func(req *http.Request) (*http.Response, error) {
		t.Fatalf("unexpected HTTP request: %s", req.URL)
		return nil, nil
	}))
	if n, err := c.UploadWithOptions(context.Background(), filepath.Join(t.TempDir(), "missing"), "remote", UploadOptions{StorageClass: "deep-archive"}); n != 0 || err == nil || !strings.Contains(err.Error(), "不支持的存储类型") {
		t.Fatalf("UploadWithOptions() = %d, %v", n, err)
	}
}

func TestDownloadStagesAndVerifies(t *testing.T) {
	const data = "raw COS content"
	crc := strconv.FormatUint(crc64.Checksum([]byte(data), crcTable), 10)
	var calls int
	c := testClient(t, roundTripFunc(func(req *http.Request) (*http.Response, error) {
		calls++
		if req.URL.Path != "/dir/中文 +.bin" || req.Header.Get("Accept-Encoding") != "identity" {
			t.Errorf("unexpected request %s, headers %v", req.URL, req.Header)
		}
		res := xmlResponse(req, http.StatusOK, data)
		res.Header.Set("x-cos-hash-crc64ecma", crc)
		res.ContentLength = int64(len(data))
		return res, nil
	}))
	root := t.TempDir()
	const key = "dir/中文 +.bin"
	name := filepath.Join(root, "中文 +.bin")
	if n, err := c.Download(context.Background(), key, root, false, false); n != 1 || err != nil {
		t.Fatalf("first download = %d, %v", n, err)
	}
	if n, err := c.Download(context.Background(), key, name, false, false); n != 0 || err == nil || calls != 1 {
		t.Fatalf("second download = %d, %v, %d requests", n, err, calls)
	}
	if err := os.WriteFile(name, []byte("old contents"), 0o600); err != nil {
		t.Fatal(err)
	}
	crc = "123"
	if n, err := c.Download(context.Background(), key, name, false, true); n != 0 || err == nil || !strings.Contains(err.Error(), "CRC64") {
		t.Fatalf("invalid CRC download = %d, %v", n, err)
	}
	if b, err := os.ReadFile(name); err != nil || string(b) != "old contents" {
		t.Fatalf("previous local file changed: %q, %v", b, err)
	}
	if entries, err := os.ReadDir(root); err != nil || len(entries) != 1 {
		t.Fatalf("temporary file remains: %v, %v", entries, err)
	}
}

func TestRecursiveDownloadRejectsUnsafeObjectPaths(t *testing.T) {
	for _, key := range []string{"pre%2F..%2Foutside", "pre%2F%2Fabsolute", "pre%2Fnested%2F%2Fb", "pre%2Fa%5Cb"} {
		t.Run(key, func(t *testing.T) {
			var requests int
			c := testClient(t, roundTripFunc(func(req *http.Request) (*http.Response, error) {
				requests++
				return xmlResponse(req, http.StatusOK, listBucketXML([]string{key}, nil, false, "")), nil
			}))
			n, err := c.Download(context.Background(), "pre", t.TempDir(), true, false)
			if n != 0 || err == nil || requests != 1 {
				t.Fatalf("Download() = %d, %v, %d requests", n, err, requests)
			}
		})
	}
}

func TestRecursiveDownloadConfinedToDestination(t *testing.T) {
	root, outside := t.TempDir(), t.TempDir()
	if err := os.Symlink(outside, filepath.Join(root, "nested")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	var requests int
	c := testClient(t, roundTripFunc(func(req *http.Request) (*http.Response, error) {
		requests++
		return xmlResponse(req, http.StatusOK, listBucketXML([]string{"pre%2Fnested%2Ffile"}, nil, false, "")), nil
	}))
	if n, err := c.Download(context.Background(), "pre", root, true, true); n != 0 || err == nil || requests != 1 {
		t.Fatalf("Download() = %d, %v, %d requests", n, err, requests)
	}
	if entries, err := os.ReadDir(outside); err != nil || len(entries) != 0 {
		t.Fatalf("outside directory contents = %v, %v", entries, err)
	}
}
