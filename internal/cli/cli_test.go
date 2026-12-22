package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"net/url"
	"strings"
	"testing"
)

func TestVersionAndHelpDoNotRequireCredentials(t *testing.T) {
	t.Setenv("COS_SECRET_ID", "")
	t.Setenv("COS_SECRET_KEY", "")
	var out, stderr bytes.Buffer
	if status := Execute(context.Background(), []string{"version", "--json"}, "vtest", &out, &stderr); status != 0 ||
		out.String() != "{\"version\":\"vtest\"}\n" || stderr.Len() != 0 {
		t.Fatalf("version = %d, %q, %q", status, out.String(), stderr.String())
	}
	out.Reset()
	if status := Execute(context.Background(), []string{"--help"}, "vtest", &out, &stderr); status != 0 || !strings.Contains(out.String(), "download") {
		t.Fatalf("help = %d, %q, %q", status, out.String(), stderr.String())
	}
}

func TestRecursiveDeleteRequiresForceAndBlocksRoot(t *testing.T) {
	t.Setenv("COS_BUCKET", "")
	t.Setenv("COS_REGION", "")
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"rm", "-r", "dir", "--json"}, "--force"},
		{[]string{"rm", "-r", "//", "--force", "--json"}, "禁止递归删除存储桶根目录"},
	} {
		var out, stderr bytes.Buffer
		if status := Execute(context.Background(), tc.args, "vtest", &out, &stderr); status != 1 || out.Len() != 0 {
			t.Fatalf("%v status = %d, stdout = %q", tc.args, status, out.String())
		}
		var result map[string]string
		if err := json.Unmarshal(stderr.Bytes(), &result); err != nil || !strings.Contains(result["error"], tc.want) {
			t.Fatalf("%v stderr = %q", tc.args, stderr.String())
		}
	}
}

func TestShareUsesFlagBucketAndExactKey(t *testing.T) {
	t.Setenv("COS_BUCKET", "env-1250000000")
	t.Setenv("COS_REGION", "ap-beijing")
	t.Setenv("COS_SECRET_ID", "fake-id")
	t.Setenv("COS_SECRET_KEY", "fake-key")
	t.Setenv("COS_SESSION_TOKEN", "fake-token")
	var out, stderr bytes.Buffer
	const path = "/parent//中文 +.txt"
	if status := Execute(context.Background(), []string{"--bucket", "flag-1250000000", "share", path, "--region", "ap-shanghai", "--json"}, "vtest", &out, &stderr); status != 0 {
		t.Fatalf("status = %d, stderr = %q", status, stderr.String())
	}
	var result map[string]string
	if err := json.Unmarshal(out.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(result["url"])
	if err != nil || u.Host != "flag-1250000000.cos.ap-shanghai.myqcloud.com" || u.Path != path || u.Query().Get("x-cos-security-token") != "fake-token" {
		t.Fatalf("presign URL = %q, error = %v", result["url"], err)
	}
}

func TestArchiveCommands(t *testing.T) {
	t.Setenv("COS_BUCKET", "example-1250000000")
	t.Setenv("COS_REGION", "ap-guangzhou")
	t.Setenv("COS_SECRET_ID", "fake-id")
	t.Setenv("COS_SECRET_KEY", "fake-key")
	for _, tc := range []struct {
		args []string
		code int
		want string
	}{
		{[]string{"upload", "--help"}, 0, "--storage-class"},
		{[]string{"restore", "--help"}, 0, "--days"},
		{[]string{"upload", "missing", "/backup/", "--storage-class", "invalid"}, 1, "不支持的存储类型"},
		{[]string{"restore", "/"}, 1, "不能使用存储桶根目录"},
		{[]string{"restore", "/backup/file", "--days", "366"}, 1, "恢复天数"},
		{[]string{"restore", "/backup/file", "--tier", "fast"}, 1, "无效的恢复模式"},
	} {
		var out, stderr bytes.Buffer
		if status := Execute(context.Background(), tc.args, "vtest", &out, &stderr); status != tc.code || !strings.Contains(out.String()+stderr.String(), tc.want) {
			t.Fatalf("%v: status = %d, stdout = %q, stderr = %q", tc.args, status, out.String(), stderr.String())
		}
	}
}

func TestUploadTuningFlags(t *testing.T) {
	t.Setenv("COS_BUCKET", "example-1250000000")
	t.Setenv("COS_REGION", "ap-guangzhou")
	t.Setenv("COS_SECRET_ID", "fake-id")
	t.Setenv("COS_SECRET_KEY", "fake-key")
	for _, tc := range []struct{ flag, value, want string }{
		{"--concurrency", "0", "分片并发数"},
		{"--concurrency", "17", "分片并发数"},
		{"--part-size-mib", "0", "--part-size-mib"},
		{"--part-size-mib", "9223372036854775807", "--part-size-mib"},
	} {
		var out, stderr bytes.Buffer
		code := Execute(context.Background(), []string{"upload", "missing", "/backup/", tc.flag, tc.value, "--json"}, "vtest", &out, &stderr)
		var result map[string]string
		if err := json.Unmarshal(stderr.Bytes(), &result); code != 1 || out.Len() != 0 || err != nil || !strings.Contains(result["error"], tc.want) {
			t.Errorf("%s=%s: status %d, stdout %q, stderr %q", tc.flag, tc.value, code, out.String(), stderr.String())
		}
	}
}

func TestCopyTargetDoesNotNormalizeKeys(t *testing.T) {
	for _, tc := range []struct{ src, raw, want string }{
		{"p/a.txt", "/dst//", "dst//a.txt"},
		{"p/a.txt", "/", "a.txt"},
		{"p/a.txt", "/dst", "dst"},
	} {
		if dst, err := copyTarget(tc.src, tc.raw); err != nil || dst != tc.want {
			t.Errorf("copyTarget(%q, %q) = %q, %v; want %q", tc.src, tc.raw, dst, err, tc.want)
		}
	}
}
