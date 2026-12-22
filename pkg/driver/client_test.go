package driver

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func testConfig() Config {
	return Config{
		Bucket:    "example-1250000000",
		Region:    "ap-guangzhou",
		SecretID:  "test-secret-id",
		SecretKey: "test-secret-key",
	}
}

func testClient(t *testing.T, rt http.RoundTripper) *Client {
	t.Helper()
	c, err := newClient(testConfig(), rt)
	if err != nil {
		t.Fatalf("newClient() error = %v", err)
	}
	return c
}

func xmlResponse(req *http.Request, status int, body string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Status:     fmt.Sprintf("%d %s", status, http.StatusText(status)),
		Header: http.Header{
			"Content-Type":     {"application/xml"},
			"X-Cos-Request-Id": {"test-request-id"},
		},
		Body:    io.NopCloser(strings.NewReader(body)),
		Request: req,
	}
}

func listBucketXML(contents []string, commonPrefixes []string, truncated bool, nextMarker string) string {
	var b strings.Builder
	b.WriteString("<ListBucketResult><Name>example-1250000000</Name><Prefix>pre/</Prefix>")
	b.WriteString("<EncodingType>url</EncodingType><MaxKeys>2</MaxKeys><Delimiter>/</Delimiter>")
	fmt.Fprintf(&b, "<IsTruncated>%t</IsTruncated>", truncated)
	if nextMarker != "" {
		fmt.Fprintf(&b, "<NextMarker>%s</NextMarker>", nextMarker)
	}
	for i, key := range contents {
		fmt.Fprintf(&b, "<Contents><Key>%s</Key><Size>%d</Size><LastModified>2026-01-02T03:04:05.000Z</LastModified><ETag>&quot;etag-%d&quot;</ETag><StorageClass>STANDARD</StorageClass></Contents>", key, i+1, i)
	}
	for _, prefix := range commonPrefixes {
		fmt.Fprintf(&b, "<CommonPrefixes><Prefix>%s</Prefix></CommonPrefixes>", prefix)
	}
	b.WriteString("</ListBucketResult>")
	return b.String()
}

func TestListDecodesURLEncodingAndPaginates(t *testing.T) {
	var listQueries []url.Values
	c := testClient(t, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.Method != http.MethodGet || r.URL.Path != "/" {
			t.Fatalf("unexpected request: %s %s", r.Method, r.URL.String())
		}
		q := r.URL.Query()
		listQueries = append(listQueries, q)
		if q.Get("encoding-type") != "url" {
			t.Errorf("encoding-type = %q, want url", q.Get("encoding-type"))
		}
		if q.Get("delimiter") != "/" {
			t.Errorf("delimiter = %q, want /", q.Get("delimiter"))
		}
		if q.Get("max-keys") != "2" {
			t.Errorf("max-keys = %q, want 2", q.Get("max-keys"))
		}
		if q.Get("prefix") != "pre/" {
			t.Errorf("prefix = %q, want pre/", q.Get("prefix"))
		}
		switch q.Get("marker") {
		case "":
			body := listBucketXML(
				[]string{"pre%2Fp%20x%2Fa.txt"},
				[]string{"pre%2Fp%20x%2Fdir%2F"},
				true,
				"pre%2Fp%20x%2Fb.txt",
			)
			return xmlResponse(r, http.StatusOK, body), nil
		case "pre/p x/b.txt":
			body := listBucketXML(
				[]string{"pre%2Fp%20x%2Fb.txt"},
				nil,
				false,
				"",
			)
			return xmlResponse(r, http.StatusOK, body), nil
		default:
			t.Fatalf("unexpected list marker %q", q.Get("marker"))
			return nil, nil
		}
	}))

	ctx := context.Background()
	page1, err := c.List(ctx, "pre/", "", 2, false)
	if err != nil {
		t.Fatalf("List(page 1) error = %v", err)
	}
	if len(page1.Entries) != 2 {
		t.Fatalf("page1 entries = %d, want 2", len(page1.Entries))
	}
	obj := page1.Entries[0]
	if obj.IsPrefix || obj.Key != "pre/p x/a.txt" || obj.Size != 1 {
		t.Errorf("page1 object = %+v, want decoded key pre/p x/a.txt with size 1", obj)
	}
	if obj.LastModified != "2026-01-02T03:04:05.000Z" || obj.ETag != `"etag-0"` || obj.StorageClass != "STANDARD" {
		t.Errorf("page1 object metadata = %+v", obj)
	}
	prefix := page1.Entries[1]
	if !prefix.IsPrefix || prefix.Key != "pre/p x/dir/" {
		t.Errorf("page1 common prefix = %+v, want decoded pre/p x/dir/", prefix)
	}
	if page1.NextMarker != "pre/p x/b.txt" {
		t.Fatalf("page1 NextMarker = %q, want decoded pre/p x/b.txt", page1.NextMarker)
	}

	page2, err := c.List(ctx, "pre/", page1.NextMarker, 2, false)
	if err != nil {
		t.Fatalf("List(page 2) error = %v", err)
	}
	if len(page2.Entries) != 1 || page2.Entries[0].Key != "pre/p x/b.txt" {
		t.Errorf("page2 entries = %+v", page2.Entries)
	}
	if page2.NextMarker != "" {
		t.Errorf("page2 NextMarker = %q, want empty", page2.NextMarker)
	}
	if len(listQueries) != 2 {
		t.Fatalf("list requests = %d, want 2", len(listQueries))
	}

	// The second page was requested with the decoded marker, not the encoded one.
	if got := listQueries[1].Get("marker"); got != "pre/p x/b.txt" {
		t.Errorf("second request marker = %q, want pre/p x/b.txt", got)
	}
}

func TestListRecursiveUsesLastKeyAsFallbackMarker(t *testing.T) {
	c := testClient(t, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		q := r.URL.Query()
		if q.Get("delimiter") != "" {
			t.Errorf("recursive list sent delimiter %q", q.Get("delimiter"))
		}
		body := listBucketXML([]string{"pre%2Fa.txt", "pre%2Fb.txt"}, nil, true, "")
		return xmlResponse(r, http.StatusOK, body), nil
	}))

	page, err := c.List(context.Background(), "pre/", "", 2, true)
	if err != nil {
		t.Fatalf("List() error = %v", err)
	}
	if page.NextMarker != "pre/b.txt" {
		t.Errorf("NextMarker = %q, want last decoded key pre/b.txt", page.NextMarker)
	}

	// Without the recursive fallback a truncated page with no marker is invalid.
	c = testClient(t, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		body := listBucketXML([]string{"pre%2Fa.txt", "pre%2Fb.txt"}, nil, true, "")
		return xmlResponse(r, http.StatusOK, body), nil
	}))
	if _, err := c.List(context.Background(), "pre/", "", 2, false); err == nil || !strings.Contains(err.Error(), "无效的对象分页游标") {
		t.Errorf("non-recursive List() error = %v, want invalid cursor error", err)
	}
}

func TestListRejectsKeysOutsidePrefix(t *testing.T) {
	c := testClient(t, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		body := listBucketXML([]string{"other%2Fa.txt"}, nil, false, "")
		return xmlResponse(r, http.StatusOK, body), nil
	}))
	if _, err := c.List(context.Background(), "pre/", "", 10, true); err == nil || !strings.Contains(err.Error(), "不属于所请求前缀") {
		t.Errorf("List() error = %v, want prefix mismatch error", err)
	}
}

func TestMoveKeepsSourceWhenCopyReturnsCOSError(t *testing.T) {
	var methods []string
	var copySource string
	var deleteCalls int
	c := testClient(t, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		methods = append(methods, r.Method)
		switch r.Method {
		case http.MethodPut:
			if r.URL.Path != "/dst.txt" {
				t.Errorf("copy destination path = %q, want /dst.txt", r.URL.Path)
			}
			copySource = r.Header.Get("x-cos-copy-source")
			// COS reports a failed copy inside an HTTP 200 response.
			body := "<Error><Code>NoSuchKey</Code><Message>The specified key does not exist.</Message></Error>"
			return xmlResponse(r, http.StatusOK, body), nil
		case http.MethodDelete:
			deleteCalls++
			return xmlResponse(r, http.StatusNoContent, ""), nil
		default:
			t.Fatalf("unexpected request: %s %s", r.Method, r.URL.String())
			return nil, nil
		}
	}))

	err := c.Move(context.Background(), "src.txt", "dst.txt")
	if err == nil {
		t.Fatal("Move() error = nil, want copy error")
	}
	if !strings.Contains(err.Error(), "复制") || !strings.Contains(err.Error(), "NoSuchKey") {
		t.Errorf("Move() error = %v, want copy error containing NoSuchKey", err)
	}
	if deleteCalls != 0 {
		t.Errorf("DELETE calls = %d, want 0 when copy failed", deleteCalls)
	}
	if len(methods) != 1 || methods[0] != http.MethodPut {
		t.Errorf("requests = %v, want only the PUT copy", methods)
	}
	wantSource := "example-1250000000.cos.ap-guangzhou.myqcloud.com/src.txt"
	if copySource != wantSource {
		t.Errorf("x-cos-copy-source = %q, want %q", copySource, wantSource)
	}
}

func TestBucketsUsesTLSAndFollowsPaginationWithoutDefaultBucket(t *testing.T) {
	cfg := testConfig()
	cfg.Bucket, cfg.Region = "", ""
	var calls int
	c, err := newClient(cfg, roundTripFunc(func(req *http.Request) (*http.Response, error) {
		calls++
		if req.URL.Scheme != "https" || req.URL.Host != "service.cos.myqcloud.com" || req.Header.Get("Authorization") == "" {
			t.Errorf("expected authorized HTTPS service request, got %s", req.URL)
		}
		var body string
		switch req.URL.Query().Get("marker") {
		case "":
			body = `<ListAllMyBucketsResult><Buckets><Bucket><Name>first-1250000000</Name><Location>ap-guangzhou</Location></Bucket></Buckets><IsTruncated>true</IsTruncated><NextMarker>next</NextMarker></ListAllMyBucketsResult>`
		case "next":
			body = `<ListAllMyBucketsResult><Buckets><Bucket><Name>second-1250000000</Name><Location>ap-shanghai</Location></Bucket></Buckets><IsTruncated>false</IsTruncated></ListAllMyBucketsResult>`
		default:
			t.Fatalf("unexpected query: %s", req.URL.RawQuery)
		}
		return xmlResponse(req, http.StatusOK, body), nil
	}))
	if err != nil {
		t.Fatal(err)
	}
	buckets, err := c.Buckets(context.Background())
	if err != nil || len(buckets) != 2 || buckets[1].Region != "ap-shanghai" || calls != 2 {
		t.Fatalf("Buckets() = %+v, %v, %d requests", buckets, err, calls)
	}
}

func TestDeletePrefixRejectsXMLReplacementBeforeDelete(t *testing.T) {
	requests := 0
	c := testClient(t, roundTripFunc(func(req *http.Request) (*http.Response, error) {
		requests++
		if req.Method != http.MethodGet {
			t.Fatalf("unexpected write request: %s", req.Method)
		}
		return xmlResponse(req, http.StatusOK, listBucketXML([]string{"pre%2Ffoo%00"}, nil, false, "")), nil
	}))
	n, err := c.DeletePrefix(context.Background(), "pre")
	if err == nil || !strings.Contains(err.Error(), "非 XML 字符") || n != 0 || requests != 1 {
		t.Fatalf("DeletePrefix() = %d, %v, %d requests", n, err, requests)
	}
}

func TestDeletePrefixRefusesBucketRoot(t *testing.T) {
	requests := 0
	c := testClient(t, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		requests++
		return nil, errors.New("unexpected network request")
	}))

	for _, prefix := range []string{"", "/", "///"} {
		deleted, err := c.DeletePrefix(context.Background(), prefix)
		if err == nil || !strings.Contains(err.Error(), "禁止递归删除存储桶根目录") {
			t.Errorf("DeletePrefix(%q) error = %v, want root refusal", prefix, err)
		}
		if deleted != 0 {
			t.Errorf("DeletePrefix(%q) deleted = %d, want 0", prefix, deleted)
		}
	}
	if requests != 0 {
		t.Errorf("network requests = %d, want 0", requests)
	}
}

func TestDeletePrefixReportsPartialDeleteMultiResults(t *testing.T) {
	t.Run("error item after confirmed deletions", func(t *testing.T) {
		var deleteBody string
		c := testClient(t, roundTripFunc(func(r *http.Request) (*http.Response, error) {
			switch {
			case r.Method == http.MethodGet:
				body := listBucketXML(
					[]string{"pre%2Fa.txt", "pre%2Fb.txt", "pre%2Fc.txt"},
					nil,
					false,
					"",
				)
				return xmlResponse(r, http.StatusOK, body), nil
			case r.Method == http.MethodPost && r.URL.RawQuery == "delete":
				b, err := io.ReadAll(r.Body)
				if err != nil {
					t.Fatalf("read DeleteMulti body: %v", err)
				}
				deleteBody = string(b)
				body := `<DeleteResult>
<Deleted><Key>pre/a.txt</Key></Deleted>
<Deleted><Key>pre/b.txt</Key></Deleted>
<Error><Key>pre/c.txt</Key><Code>AccessDenied</Code><Message>Access Denied</Message></Error>
</DeleteResult>`
				return xmlResponse(r, http.StatusOK, body), nil
			default:
				t.Fatalf("unexpected request: %s %s", r.Method, r.URL.String())
				return nil, nil
			}
		}))

		deleted, err := c.DeletePrefix(context.Background(), "pre")
		if err == nil {
			t.Fatal("DeletePrefix() error = nil, want partial failure")
		}
		for _, want := range []string{"批量删除中 1 个对象失败", `"pre/c.txt"`, "AccessDenied", "已确认 2 项"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("DeletePrefix() error = %v, want substring %q", err, want)
			}
		}
		if deleted != 2 {
			t.Errorf("deleted = %d, want 2 confirmed deletions", deleted)
		}
		for _, key := range []string{"pre/a.txt", "pre/b.txt", "pre/c.txt"} {
			if !strings.Contains(deleteBody, "<Key>"+key+"</Key>") {
				t.Errorf("DeleteMulti body missing key %q: %s", key, deleteBody)
			}
		}
	})

	t.Run("objects not acknowledged", func(t *testing.T) {
		c := testClient(t, roundTripFunc(func(r *http.Request) (*http.Response, error) {
			switch r.Method {
			case http.MethodGet:
				return xmlResponse(r, http.StatusOK, listBucketXML([]string{"pre%2Fonly.txt"}, nil, false, "")), nil
			case http.MethodPost:
				return xmlResponse(r, http.StatusOK, "<DeleteResult></DeleteResult>"), nil
			default:
				t.Fatalf("unexpected request: %s %s", r.Method, r.URL.String())
				return nil, nil
			}
		}))

		deleted, err := c.DeletePrefix(context.Background(), "pre/")
		if err == nil || !strings.Contains(err.Error(), "COS 未确认本批次中 1 个对象的删除结果") {
			t.Fatalf("DeletePrefix() error = %v, want unconfirmed deletion error", err)
		}
		if deleted != 0 {
			t.Errorf("deleted = %d, want 0", deleted)
		}
	})

	t.Run("earlier page remains counted when later page fails", func(t *testing.T) {
		deletes := 0
		c := testClient(t, roundTripFunc(func(r *http.Request) (*http.Response, error) {
			switch r.Method {
			case http.MethodGet:
				if r.URL.Query().Get("marker") == "" {
					body := listBucketXML([]string{"pre%2Fa.txt", "pre%2Fb.txt"}, nil, true, "pre%2Fb.txt")
					return xmlResponse(r, http.StatusOK, body), nil
				}
				return xmlResponse(r, http.StatusOK, listBucketXML([]string{"pre%2Fc.txt"}, nil, false, "")), nil
			case http.MethodPost:
				deletes++
				if deletes == 1 {
					body := `<DeleteResult>
<Deleted><Key>pre/a.txt</Key></Deleted>
<Deleted><Key>pre/b.txt</Key></Deleted>
</DeleteResult>`
					return xmlResponse(r, http.StatusOK, body), nil
				}
				body := "<Error><Code>AccessDenied</Code><Message>Access Denied</Message></Error>"
				return xmlResponse(r, http.StatusForbidden, body), nil
			default:
				t.Fatalf("unexpected request: %s %s", r.Method, r.URL.String())
				return nil, nil
			}
		}))

		deleted, err := c.DeletePrefix(context.Background(), "pre/")
		if err == nil || !strings.Contains(err.Error(), "已确认 2 项") {
			t.Fatalf("DeletePrefix() error = %v, want failure after 2 confirmed deletions", err)
		}
		if deleted != 2 {
			t.Errorf("deleted = %d, want 2 from the successful first page", deleted)
		}
		if deletes != 2 {
			t.Errorf("DeleteMulti calls = %d, want 2", deletes)
		}
	})
}

func TestPresignSTSURL(t *testing.T) {
	requests := 0
	cfg := testConfig()
	cfg.SessionToken = "sts-session-token"
	c, err := newClient(cfg, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		requests++
		return nil, errors.New("unexpected network request")
	}))
	if err != nil {
		t.Fatalf("newClient() error = %v", err)
	}

	rawURL, err := c.Presign(context.Background(), "dir/report 2026.txt", 15*time.Minute)
	if err != nil {
		t.Fatalf("Presign() error = %v", err)
	}
	if requests != 0 {
		t.Errorf("network requests = %d, want 0 for presigning", requests)
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		t.Fatalf("parse presigned URL: %v", err)
	}
	if u.Scheme != "https" {
		t.Errorf("scheme = %q, want https", u.Scheme)
	}
	if u.Host != "example-1250000000.cos.ap-guangzhou.myqcloud.com" {
		t.Errorf("host = %q", u.Host)
	}
	if got, want := u.EscapedPath(), "/dir%2Freport%202026.txt"; got != want {
		t.Errorf("escaped path = %q, want %q", got, want)
	}

	q := u.Query()
	want := map[string]string{
		"x-cos-security-token": cfg.SessionToken,
		"q-ak":                 cfg.SecretID,
		"q-sign-algorithm":     "sha1",
	}
	for name, value := range want {
		if got := q.Get(name); got != value {
			t.Errorf("query %s = %q, want %q", name, got, value)
		}
	}
	for _, name := range []string{"q-sign-time", "q-key-time", "q-signature"} {
		if q.Get(name) == "" {
			t.Errorf("query %s is empty", name)
		}
	}
	if list := q.Get("q-url-param-list"); !strings.Contains(list, "x-cos-security-token") {
		t.Errorf("q-url-param-list = %q, want x-cos-security-token signed", list)
	}
	if strings.Contains(rawURL, cfg.SecretKey) {
		t.Errorf("presigned URL leaks secret key: %s", rawURL)
	}

	for _, ttl := range []time.Duration{0, 7*24*time.Hour + time.Second} {
		if _, err := c.Presign(context.Background(), "dir/report 2026.txt", ttl); err == nil {
			t.Errorf("Presign(ttl=%v) error = nil, want validity error", ttl)
		}
	}
}
