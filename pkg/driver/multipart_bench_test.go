package driver

import (
	"fmt"
	"hash/crc64"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

// Model a per-request transfer bottleneck while exercising the actual SDK,
// file reads and CRC64. This is not a benchmark of a real COS region or disk.
func BenchmarkMultipartUpload(b *testing.B) {
	const size = 128 << 20
	name := filepath.Join(b.TempDir(), "source")
	file, err := os.Create(name)
	if err != nil {
		b.Fatal(err)
	}
	if err := file.Truncate(size); err != nil {
		file.Close()
		b.Fatal(err)
	}
	if err := file.Close(); err != nil {
		b.Fatal(err)
	}
	c, err := newClient(testConfig(), roundTripFunc(func(req *http.Request) (*http.Response, error) {
		q := req.URL.Query()
		switch {
		case q.Has("uploads"):
			return xmlResponse(req, http.StatusOK, "<InitiateMultipartUploadResult><UploadId>bench-id</UploadId></InitiateMultipartUploadResult>"), nil
		case q.Has("partNumber"):
			defer req.Body.Close()
			h := crc64.New(crcTable)
			for left := req.ContentLength; left > 0; {
				n := min(left, 4<<20)
				if _, err := io.CopyN(h, req.Body, n); err != nil {
					return nil, err
				}
				left -= n
				time.Sleep(10 * time.Millisecond)
			}
			r := xmlResponse(req, http.StatusOK, "")
			r.Header.Set("x-cos-hash-crc64ecma", strconv.FormatUint(h.Sum64(), 10))
			r.Header.Set("ETag", "etag-"+q.Get("partNumber"))
			return r, nil
		case req.Method == http.MethodPost && q.Has("uploadId"):
			return xmlResponse(req, http.StatusOK, "<CompleteMultipartUploadResult><ETag>complete</ETag></CompleteMultipartUploadResult>"), nil
		default:
			return nil, fmt.Errorf("unexpected request %s %s", req.Method, req.URL)
		}
	}))
	if err != nil {
		b.Fatal(err)
	}
	b.SetBytes(size)
	b.ReportAllocs()
	for b.Loop() {
		if n, err := c.Upload(b.Context(), name, "benchmark"); n != 1 || err != nil {
			b.Fatalf("Upload() = %d, %v", n, err)
		}
	}
}
