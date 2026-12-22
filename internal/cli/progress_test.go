package cli

import (
	"bytes"
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/holll/myqcloud-driver/pkg/driver"
)

func TestProgressLineRendering(t *testing.T) {
	var out bytes.Buffer
	p := &progressLine{w: &out, action: "上传", width: 100}
	now := time.Unix(100, 0)
	e := driver.TransferProgress{Key: "dir/中文\nfile", Total: 4 << 20}
	p.update(e, now)
	if strings.Contains(out.String(), "剩余") {
		t.Errorf("ETA shown before any data moved: %q", out.String())
	}
	e.Transferred = 1 << 20
	before := out.Len()
	p.update(e, now.Add(20*time.Millisecond))
	if out.Len() != before {
		t.Fatalf("progress updates were not throttled: %q", out.String())
	}
	p.update(e, now.Add(time.Second))
	e.Transferred = e.Total
	beforeConfirm := out.Len()
	p.update(e, now.Add(time.Second+time.Millisecond))
	if frame := out.String()[beforeConfirm:]; strings.Contains(frame, "剩余") || !strings.Contains(frame, "确认中") {
		t.Errorf("confirming progress should replace ETA: %q", frame)
	}
	for _, want := range []string{"[===---------]  25%", "1.0 MiB/4.0 MiB", "1.049 MB/s 预计剩余 3s", `dir/中文\nfile`} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("progress missing %q: %q", want, out.String())
		}
	}
	if strings.ContainsAny(out.String(), "\n\x1b") || strings.Contains(out.String(), "100%") {
		t.Errorf("unfinished progress should stay on one line and not say 100%%: %q", out.String())
	}
	e.Done = true
	beforeDone := out.Len()
	p.update(e, now.Add(2*time.Second))
	if frame := out.String()[beforeDone:]; !strings.Contains(frame, "100% 完成") || !strings.HasSuffix(frame, "\n") || strings.Contains(frame, "剩余") {
		t.Errorf("completed bar: %q", frame)
	}
	out.Reset()
	p.update(driver.TransferProgress{Key: "next", Total: 4096}, now.Add(3*time.Second))
	p.update(driver.TransferProgress{Key: "next", Total: 4096, Transferred: 2048}, now.Add(5*time.Second))
	if !strings.Contains(out.String(), "预计剩余 2s") {
		t.Errorf("ETA should reset for each file: %q", out.String())
	}
}

func TestProgressLineUnknownEmptyAndFailure(t *testing.T) {
	var out bytes.Buffer
	p := &progressLine{w: &out, action: "下载", width: 80}
	now := time.Unix(100, 0)
	e := driver.TransferProgress{Key: "unknown", Total: -1}
	p.update(e, now)
	e.Transferred = 512
	p.update(e, now.Add(time.Second))
	if got := out.String(); !strings.Contains(got, "大小未知") || !strings.Contains(got, "<0.001 MB/s") || strings.Contains(got, "%") || strings.Contains(got, "剩余") {
		t.Errorf("unknown length progress: %q", got)
	}
	e.Total, e.Done, e.Err = 512, true, errors.New("CRC64")
	p.update(e, now.Add(2*time.Second))
	if got := out.String(); !strings.Contains(got, "失败") || !strings.HasSuffix(got, "\n") || strings.Contains(got, "100%") {
		t.Errorf("failed progress: %q", got)
	}
	out.Reset()
	p.update(driver.TransferProgress{Key: "empty", Total: 0, Done: true}, now.Add(3*time.Second))
	if got := out.String(); !strings.Contains(got, "100% 完成 0 B/0 B") || !strings.HasSuffix(got, "\n") {
		t.Errorf("zero-byte progress: %q", got)
	}
}

func TestProgressLineETAInNarrowTerminal(t *testing.T) {
	for _, tc := range []struct {
		width int
		want  string
	}{{60, " ETA 3s"}, {52, ""}} {
		var out bytes.Buffer
		p := &progressLine{w: &out, action: "下载", width: tc.width}
		now := time.Unix(100, 0)
		p.update(driver.TransferProgress{Key: "name", Total: 4096}, now)
		out.Reset()
		p.update(driver.TransferProgress{Key: "name", Transferred: 1024, Total: 4096}, now.Add(time.Second))
		got := out.String()
		if strings.Contains(got, "预计") || (tc.want == "" && strings.Contains(got, "ETA")) || !strings.Contains(got, tc.want) {
			t.Errorf("width %d: got %q, want intact ETA %q", tc.width, got, tc.want)
		}
	}
}

func TestFormatETA(t *testing.T) {
	for _, tc := range []struct {
		seconds float64
		want    string
	}{{0.4, "1s"}, {753.5, "12m34s"}, {2*86400 + 3*3600, "2d3h"}, {1e20, ">999d"}} {
		if got := formatETA(tc.seconds); got != tc.want {
			t.Errorf("formatETA(%g) = %q, want %q", tc.seconds, got, tc.want)
		}
	}
}

func TestFitProgressLine(t *testing.T) {
	if got, width := fitProgressLine("ab中文", 5); got != "ab中" || width != 4 {
		t.Errorf("fitProgressLine() = %q, %d", got, width)
	}
}

func TestProgressDisabledWithoutTerminal(t *testing.T) {
	t.Setenv("TERM", "xterm")
	a := &app{}
	if a.transferProgress(&bytes.Buffer{}, "上传", false) != nil {
		t.Error("in-memory stderr should not show progress")
	}
	f, err := os.CreateTemp(t.TempDir(), "stderr-")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if a.transferProgress(f, "下载", false) != nil {
		t.Error("redirected stderr should not show progress")
	}
	for _, cmd := range []string{"upload", "download"} {
		var out, stderr bytes.Buffer
		if code := Execute(context.Background(), []string{cmd, "--no-progress", "--help"}, "vtest", &out, &stderr); code != 0 || !strings.Contains(out.String(), "--no-progress") || stderr.Len() != 0 {
			t.Errorf("%s progress flag: %d, stdout %q, stderr %q", cmd, code, out.String(), stderr.String())
		}
	}
}
