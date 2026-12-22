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
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const testChunk = 11 << 20

func multipartTestInit(req *http.Request) *http.Response {
	return xmlResponse(req, http.StatusOK, `<InitiateMultipartUploadResult><UploadId>test-id</UploadId></InitiateMultipartUploadResult>`)
}

func multipartTestPart(req *http.Request, crc uint64, part int) *http.Response {
	res := xmlResponse(req, http.StatusOK, "")
	res.Header.Set("x-cos-hash-crc64ecma", strconv.FormatUint(crc, 10))
	res.Header.Set("ETag", fmt.Sprintf(`"etag-%d"`, part))
	return res
}

func TestMultipartUploadOverlapsAndCompletesInPartOrder(t *testing.T) {
	// First and last bytes mark each section; the rest may be a sparse file.
	const size = 3 * testChunk
	path := filepath.Join(t.TempDir(), "source")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	for i := range 3 {
		if _, err := f.WriteAt([]byte{byte(i + 1)}, int64(i*testChunk)); err != nil {
			f.Close()
			t.Fatal(err)
		}
		if _, err := f.WriteAt([]byte{byte(i + 1)}, int64((i+1)*testChunk-1)); err != nil {
			f.Close()
			t.Fatal(err)
		}
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var bodyOrder []int
	var active, peak, part2Attempts int
	var completed atomic.Bool
	part1Started, part3Started := make(chan struct{}), make(chan struct{})
	var part1Once, part3Once sync.Once
	var updates []TransferProgress
	c := testClient(t, roundTripFunc(func(req *http.Request) (*http.Response, error) {
		q := req.URL.Query()
		switch {
		case q.Has("uploads"):
			return multipartTestInit(req), nil
		case req.Method == http.MethodPut && q.Has("partNumber"):
			defer req.Body.Close()
			p, err := strconv.Atoi(q.Get("partNumber"))
			if err != nil || p < 1 || p > 3 || req.ContentLength != testChunk {
				return nil, fmt.Errorf("unexpected part request: %s length %d", req.URL, req.ContentLength)
			}
			mu.Lock()
			active++
			peak = max(peak, active)
			mu.Unlock()
			defer func() { mu.Lock(); active--; mu.Unlock() }()
			switch p {
			case 1:
				part1Once.Do(func() { close(part1Started) })
				select {
				case <-part3Started:
				case <-req.Context().Done():
					return nil, req.Context().Err()
				}
			case 3:
				part3Once.Do(func() { close(part3Started) })
				select {
				case <-part1Started:
				case <-req.Context().Done():
					return nil, req.Context().Err()
				}
			}
			var first, last [1]byte
			hash := crc64.New(crcTable)
			body := io.TeeReader(req.Body, hash)
			if _, err := io.ReadFull(body, first[:]); err != nil {
				return nil, err
			}
			if _, err := io.CopyN(io.Discard, body, testChunk-2); err != nil {
				return nil, err
			}
			if _, err := io.ReadFull(body, last[:]); err != nil {
				return nil, err
			}
			if first[0] != byte(p) || last[0] != byte(p) {
				t.Errorf("part %d contains file section markers %v, %v", p, first, last)
			}
			mu.Lock()
			if p == 2 {
				part2Attempts++
				if part2Attempts == 1 {
					mu.Unlock()
					return xmlResponse(req, http.StatusInternalServerError, `<Error><Code>InternalError</Code></Error>`), nil
				}
			}
			bodyOrder = append(bodyOrder, p)
			mu.Unlock()
			return multipartTestPart(req, hash.Sum64(), p), nil
		case req.Method == http.MethodPost && q.Has("uploadId"):
			defer req.Body.Close()
			var body struct {
				Parts []struct {
					Number int `xml:"PartNumber"`
					ETag   string
				} `xml:"Part"`
			}
			if err := xml.NewDecoder(req.Body).Decode(&body); err != nil {
				return nil, err
			}
			if len(body.Parts) != 3 {
				t.Errorf("completion parts = %+v", body.Parts)
			}
			for i, part := range body.Parts {
				if part.Number != i+1 || part.ETag != fmt.Sprintf(`"etag-%d"`, i+1) {
					t.Errorf("completion part at index %d: %+v", i, part)
				}
			}
			completed.Store(true)
			return xmlResponse(req, http.StatusOK, `<CompleteMultipartUploadResult><ETag>complete</ETag></CompleteMultipartUploadResult>`), nil
		default:
			return nil, fmt.Errorf("unexpected request %s %s", req.Method, req.URL)
		}
	}))
	c.sdk.Conf.RetryOpt.Count = 2
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if n, err := c.UploadWithOptions(ctx, path, "obj", UploadOptions{PartSize: testChunk, Progress: func(e TransferProgress) {
		if e.Done && !completed.Load() {
			t.Errorf("progress finished before completion: %+v", e)
		}
		updates = append(updates, e)
	}}); n != 1 || err != nil {
		t.Fatalf("UploadWithOptions() = %d, %v", n, err)
	}
	if peak != 2 || part2Attempts != 2 || len(bodyOrder) != 3 || bodyOrder[0] != 2 {
		t.Errorf("peak=%d, part2 attempts=%d, body order=%v", peak, part2Attempts, bodyOrder)
	}
	if len(updates) < 3 || updates[0].Transferred != 0 {
		t.Fatalf("missing initial and streaming updates: %d", len(updates))
	}
	// Part 2 sends the first data while part 1 is blocked. It must not
	// count the earlier unsent part or the retransmission of part 2.
	if updates[1].Transferred > testChunk {
		t.Errorf("first update jumped over blocked part: %+v", updates[1])
	}
	for i, e := range updates {
		if e.Transferred > size || e.Total != size || e.Err != nil ||
			(i > 0 && e.Transferred < updates[i-1].Transferred) || e.Done != (i == len(updates)-1) {
			t.Fatalf("invalid progress update %d: %+v", i, e)
		}
	}
	if last := updates[len(updates)-1]; last.Transferred != size {
		t.Errorf("final progress: %+v", last)
	}
}

func TestMultipartUploadCancelsPeerBeforeAbort(t *testing.T) {
	path := filepath.Join(t.TempDir(), "source")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(path, 3*testChunk); err != nil {
		t.Fatal(err)
	}
	peerStarted, peerExited := make(chan struct{}), make(chan struct{})
	var aborts atomic.Int32
	c := testClient(t, roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.Body != nil {
			defer req.Body.Close()
		}
		q := req.URL.Query()
		switch {
		case q.Has("uploads"):
			return multipartTestInit(req), nil
		case q.Get("partNumber") == "1":
			close(peerStarted)
			defer close(peerExited)
			<-req.Context().Done()
			// Hold open briefly so an incorrect immediate abort can be observed.
			time.Sleep(25 * time.Millisecond)
			return nil, req.Context().Err()
		case q.Get("partNumber") == "2":
			select {
			case <-peerStarted:
			case <-req.Context().Done():
				return nil, req.Context().Err()
			}
			return xmlResponse(req, http.StatusForbidden, `<Error><Code>AccessDenied</Code></Error>`), nil
		case req.Method == http.MethodDelete && q.Get("uploadId") == "test-id":
			aborts.Add(1)
			select {
			case <-peerExited:
			default:
				t.Error("aborted before the canceled peer returned")
			}
			if req.Context().Err() != nil {
				t.Errorf("abort context canceled: %v", req.Context().Err())
			}
			return xmlResponse(req, http.StatusNoContent, ""), nil
		default:
			t.Errorf("unexpected request %s %s", req.Method, req.URL)
			return xmlResponse(req, http.StatusBadRequest, ""), nil
		}
	}))
	c.sdk.Conf.RetryOpt.Count = 1
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	n, err := c.UploadWithOptions(ctx, path, "obj", UploadOptions{Concurrency: 2, PartSize: testChunk})
	if n != 0 || err == nil || !strings.Contains(err.Error(), "上传分片 2") || aborts.Load() != 1 {
		t.Fatalf("UploadWithOptions = %d, %v; aborts=%d", n, err, aborts.Load())
	}
}

func TestUploadThresholdAndOptions(t *testing.T) {
	path := filepath.Join(t.TempDir(), "source")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	var lengths [3]int64 // regular PUT, part 1, part 2
	c := testClient(t, roundTripFunc(func(req *http.Request) (*http.Response, error) {
		q := req.URL.Query()
		switch {
		case q.Has("uploads"):
			return multipartTestInit(req), nil
		case req.Method == http.MethodPut:
			defer req.Body.Close()
			p := 0
			if raw := q.Get("partNumber"); raw != "" {
				var err error
				if p, err = strconv.Atoi(raw); err != nil || p < 1 || p > 2 {
					return nil, fmt.Errorf("unexpected part number %q", raw)
				}
			}
			hash := crc64.New(crcTable)
			n, err := io.Copy(hash, req.Body)
			if err != nil || n != req.ContentLength {
				return nil, fmt.Errorf("body length %d, declared %d, err %v", n, req.ContentLength, err)
			}
			lengths[p] = n
			return multipartTestPart(req, hash.Sum64(), p), nil
		case req.Method == http.MethodPost && q.Has("uploadId"):
			return xmlResponse(req, http.StatusOK, `<CompleteMultipartUploadResult><ETag>complete</ETag></CompleteMultipartUploadResult>`), nil
		default:
			return nil, fmt.Errorf("unexpected request %s %s", req.Method, req.URL)
		}
	}))
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	for _, opts := range []UploadOptions{{Concurrency: -1}, {Concurrency: 17}, {PartSize: (1 << 20) - 1}, {PartSize: (5 << 30) + 1}} {
		if n, err := c.UploadWithOptions(ctx, path, "obj", opts); n != 0 || err == nil {
			t.Errorf("invalid upload options %+v accepted: %d, %v", opts, n, err)
		}
	}
	if err := os.Truncate(path, 32<<20); err != nil {
		t.Fatal(err)
	}
	if n, err := c.UploadWithOptions(ctx, path, "obj", UploadOptions{PartSize: testChunk}); n != 1 || err != nil {
		t.Fatalf("plain upload = %d, %v", n, err)
	}
	if lengths != [3]int64{32 << 20} {
		t.Fatalf("at threshold lengths = %v", lengths)
	}
	if err := os.Truncate(path, (32<<20)+1); err != nil {
		t.Fatal(err)
	}
	if n, err := c.Upload(ctx, path, "obj"); n != 1 || err != nil {
		t.Fatalf("multipart upload = %d, %v", n, err)
	}
	if !slices.Equal(lengths[:], []int64{32 << 20, 32 << 20, 1}) {
		t.Errorf("multipart lengths = %v", lengths)
	}
}
