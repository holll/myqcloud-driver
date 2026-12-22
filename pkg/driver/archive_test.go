package driver

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
)

func TestStatArchiveMetadata(t *testing.T) {
	const (
		key     = "backup/part.tar"
		restore = `ongoing-request="true"`
		details = `tier="standard"; request-date="Thu, 17 Jul 2025 09:31:51 GMT"`
	)
	c := testClient(t, roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.Method != http.MethodHead || req.URL.Path != "/"+key {
			t.Errorf("unexpected request: %s %s", req.Method, req.URL)
		}
		resp := xmlResponse(req, http.StatusOK, "")
		resp.Header.Set("x-cos-storage-class", "INTELLIGENT_TIERING")
		resp.Header.Set("x-cos-storage-tier", "DEEP_ARCHIVE_ACCESS")
		resp.Header.Set("x-cos-restore", restore)
		resp.Header.Set("x-cos-restore-status", details)
		return resp, nil
	}))
	obj, err := c.Stat(context.Background(), key)
	if err != nil || obj.Key != key || obj.StorageClass != "INTELLIGENT_TIERING" || obj.StorageTier != "DEEP_ARCHIVE_ACCESS" || obj.Restore != restore || obj.RestoreDetails != details {
		t.Fatalf("Stat() = %+v, %v", obj, err)
	}
}

func TestRestoreSuccess(t *testing.T) {
	cases := []struct {
		name     string
		key      string
		days     int
		tier     string
		wantTier string
		wantDays bool
	}{
		{name: "default tier and days", key: "pre/a.txt", days: 7, tier: "", wantTier: "Standard", wantDays: true},
		{name: "standard padded mixed case", key: "dir/file name.txt", days: 1, tier: "  StAnDaRd ", wantTier: "Standard", wantDays: true},
		{name: "bulk", key: "a/b.txt", days: 365, tier: "BULK", wantTier: "Bulk", wantDays: true},
		{name: "expedited", key: "a.txt", days: 30, tier: "Expedited", wantTier: "Expedited", wantDays: true},
		{name: "intelligent tiering omits days", key: "it.txt", days: 0, tier: "standard", wantTier: "Standard", wantDays: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var gotMethod, gotPath, gotQuery, gotBody string
			c := testClient(t, roundTripFunc(func(r *http.Request) (*http.Response, error) {
				gotMethod, gotPath, gotQuery = r.Method, r.URL.EscapedPath(), r.URL.RawQuery
				b, err := io.ReadAll(r.Body)
				if err != nil {
					t.Fatalf("reading request body: %v", err)
				}
				gotBody = string(b)
				return xmlResponse(r, http.StatusAccepted, ""), nil
			}))
			status, err := c.Restore(context.Background(), tc.key, tc.days, tc.tier)
			if err != nil {
				t.Fatalf("Restore() error = %v", err)
			}
			if status != http.StatusAccepted {
				t.Errorf("Restore() status = %d, want %d", status, http.StatusAccepted)
			}
			if gotMethod != http.MethodPost {
				t.Errorf("request method = %q, want POST", gotMethod)
			}
			if gotQuery != "restore" {
				t.Errorf("request query = %q, want restore", gotQuery)
			}
			wantPath := "/" + url.PathEscape(tc.key)
			if gotPath != wantPath {
				t.Errorf("request path = %q, want %q", gotPath, wantPath)
			}
			wantBody := "<RestoreRequest>"
			if tc.wantDays {
				wantBody += fmt.Sprintf("<Days>%d</Days>", tc.days)
			}
			wantBody += fmt.Sprintf("<CASJobParameters><Tier>%s</Tier></CASJobParameters></RestoreRequest>", tc.wantTier)
			if gotBody != wantBody {
				t.Errorf("request body = %q, want %q", gotBody, wantBody)
			}
		})
	}
}

func TestRestoreValidation(t *testing.T) {
	cases := []struct {
		name string
		key  string
		days int
		tier string
	}{
		{name: "empty key", key: "", days: 7, tier: "Standard"},
		{name: "dot segment key", key: "a/../b", days: 7, tier: "Standard"},
		{name: "negative days", key: "a.txt", days: -1, tier: "Standard"},
		{name: "days over limit", key: "a.txt", days: 366, tier: "Standard"},
		{name: "unknown tier", key: "a.txt", days: 7, tier: "fast"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			called := false
			c := testClient(t, roundTripFunc(func(r *http.Request) (*http.Response, error) {
				called = true
				return xmlResponse(r, http.StatusAccepted, ""), nil
			}))
			status, err := c.Restore(context.Background(), tc.key, tc.days, tc.tier)
			if err == nil {
				t.Fatal("Restore() error = nil, want validation error")
			}
			if status != 0 {
				t.Errorf("Restore() status = %d, want 0", status)
			}
			if called {
				t.Error("Restore() issued an HTTP request for invalid input")
			}
		})
	}
}

func TestRestoreRequiresBucket(t *testing.T) {
	called := false
	c, err := newClient(Config{SecretID: "id", SecretKey: "key"}, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		called = true
		return xmlResponse(r, http.StatusAccepted, ""), nil
	}))
	if err != nil {
		t.Fatalf("newClient() error = %v", err)
	}
	status, err := c.Restore(context.Background(), "a.txt", 7, "Standard")
	if err == nil || status != 0 {
		t.Errorf("Restore() = (%d, %v), want (0, error)", status, err)
	}
	if called {
		t.Error("Restore() issued an HTTP request without a bucket")
	}
}

func TestRestoreError(t *testing.T) {
	c := testClient(t, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return xmlResponse(r, http.StatusConflict, "<Error><Code>InvalidObjectState</Code><Message>object is not archived</Message></Error>"), nil
	}))
	status, err := c.Restore(context.Background(), "a.txt", 7, "Standard")
	if err == nil {
		t.Fatal("Restore() error = nil, want error")
	}
	if status != 0 {
		t.Errorf("Restore() status = %d, want 0", status)
	}
	if !strings.Contains(err.Error(), "恢复归档对象") || !strings.Contains(err.Error(), "a.txt") {
		t.Errorf("Restore() error = %q, want wrapped key context", err)
	}
	if !strings.Contains(err.Error(), "409") {
		t.Errorf("Restore() error = %q, want HTTP status context", err)
	}
}
