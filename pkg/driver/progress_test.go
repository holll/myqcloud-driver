package driver

import (
	"context"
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

func TestUploadProgressDoesNotCountRetries(t *testing.T) {
	const key, data = "object", "retry this file"
	path := filepath.Join(t.TempDir(), "local")
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	var calls int
	var updates []TransferProgress
	c := testClient(t, roundTripFunc(func(req *http.Request) (*http.Response, error) {
		calls++
		if body, err := io.ReadAll(req.Body); string(body) != data || err != nil {
			t.Errorf("PUT %d body: %q, %v", calls, body, err)
		}
		if calls == 1 {
			return xmlResponse(req, http.StatusInternalServerError, `<Error><Code>InternalError</Code></Error>`), nil
		}
		res := xmlResponse(req, http.StatusOK, "")
		res.Header.Set("x-cos-hash-crc64ecma", strconv.FormatUint(crc64.Checksum([]byte(data), crcTable), 10))
		return res, nil
	}))
	c.sdk.Conf.RetryOpt.Count = 2
	if n, err := c.UploadWithOptions(context.Background(), path, key, UploadOptions{
		Progress: func(e TransferProgress) { updates = append(updates, e) },
	}); n != 1 || err != nil || calls != 2 {
		t.Fatalf("UploadWithOptions() = %d, %v in %d requests", n, err, calls)
	}
	want := []TransferProgress{
		{Key: key, Total: int64(len(data))},
		{Key: key, Transferred: int64(len(data)), Total: int64(len(data))},
		{Key: key, Transferred: int64(len(data)), Total: int64(len(data)), Done: true},
	}
	if !reflect.DeepEqual(updates, want) {
		t.Errorf("progress = %+v, want %+v", updates, want)
	}
}

func TestDownloadProgress(t *testing.T) {
	const key = "pre/nested/file"
	for _, tc := range []struct {
		name, data string
		length     int64
		failCRC    bool
	}{
		{"known", "file", 4, false},
		{"unknown", "file", -1, false},
		{"empty", "", 0, false},
		{"bad CRC", "file", 4, true},
		{"truncated", "file", 6, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			var calls []string
			c := testClient(t, roundTripFunc(func(req *http.Request) (*http.Response, error) {
				calls = append(calls, req.URL.Path)
				if req.URL.Path == "/" {
					return xmlResponse(req, http.StatusOK, `<ListBucketResult><EncodingType>url</EncodingType><Contents><Key>pre%2Fempty%2F</Key><Size>0</Size></Contents><Contents><Key>pre%2Fnested%2Ffile</Key><Size>4</Size></Contents></ListBucketResult>`), nil
				}
				if req.URL.Path != "/"+key {
					return nil, fmt.Errorf("unexpected path: %s", req.URL)
				}
				res := xmlResponse(req, http.StatusOK, tc.data)
				res.ContentLength = tc.length
				crc := crc64.Checksum([]byte(tc.data), crcTable)
				if tc.failCRC {
					crc++
				}
				res.Header.Set("x-cos-hash-crc64ecma", strconv.FormatUint(crc, 10))
				return res, nil
			}))
			var updates []TransferProgress
			local := filepath.Join(root, "nested", "file")
			n, err := c.DownloadWithOptions(context.Background(), "pre", root, DownloadOptions{
				Recursive: true,
				Progress: func(e TransferProgress) {
					updates = append(updates, e)
					if _, err := os.Stat(local); (err == nil) != (e.Done && e.Err == nil) {
						t.Errorf("target publication at progress %+v: %v", e, err)
					}
				},
			})
			fail := tc.failCRC || tc.length > int64(len(tc.data))
			if fail {
				if err == nil || n != 0 {
					t.Fatalf("DownloadWithOptions() = %d, %v, want failure", n, err)
				}
			} else if n != 1 || err != nil {
				t.Fatalf("DownloadWithOptions() = %d, %v", n, err)
			}
			if !reflect.DeepEqual(calls, []string{"/", "/" + key}) {
				t.Errorf("requests = %v", calls)
			}
			if info, err := os.Stat(filepath.Join(root, "empty")); err != nil || !info.IsDir() {
				t.Errorf("directory marker not saved: %v, %v", info, err)
			}
			if len(updates) < 2 || updates[0] != (TransferProgress{Key: key, Total: -1}) {
				t.Fatalf("missing initial progress update: %+v", updates)
			}
			last := updates[len(updates)-1]
			for _, e := range updates[:len(updates)-1] {
				if e.Key != key || e.Done || e.Err != nil {
					t.Fatalf("bad intermediate progress update: %+v", e)
				}
			}
			wantTotal := tc.length
			if wantTotal < 0 {
				wantTotal = int64(len(tc.data))
			}
			if !last.Done || (last.Err != nil) != fail || last.Total != wantTotal || last.Transferred != int64(len(tc.data)) {
				t.Errorf("bad final progress update: %+v", last)
			}
		})
	}
}

func TestTransferMeterDiscardsLateUploadEvents(t *testing.T) {
	var updates []TransferProgress
	m := startTransfer(func(e TransferProgress) { updates = append(updates, e) }, "object", 2)
	m.report(1)
	m.finish(context.Canceled)
	m.report(2)
	if len(updates) != 3 || !updates[2].Done || updates[2].Err != context.Canceled || updates[2].Transferred != 1 {
		t.Fatalf("bad progress after canceled transfer: %+v", updates)
	}
}

func TestProgressWriterReportsPartialWrites(t *testing.T) {
	var got int64
	m := startTransfer(func(e TransferProgress) { got = e.Transferred }, "object", 10)
	w := &progressWriter{Writer: shortWriter{}, meter: m}
	if n, err := io.Copy(w, strings.NewReader("data")); n != 1 || err != io.ErrShortWrite || got != 1 {
		t.Fatalf("copy = %d, %v, reported %d bytes", n, err, got)
	}
}

type shortWriter struct{}

func (shortWriter) Write([]byte) (int, error) { return 1, io.ErrShortWrite }
