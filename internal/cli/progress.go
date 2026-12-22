package cli

import (
	"fmt"
	"io"
	"math"
	"os"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/holll/myqcloud-driver/pkg/driver"
	"golang.org/x/term"
)

const progressInterval = 150 * time.Millisecond

func (a *app) transferProgress(w io.Writer, action string, disabled bool) driver.ProgressFunc {
	f, ok := w.(*os.File)
	if disabled || a.json || !ok || os.Getenv("TERM") == "dumb" || !term.IsTerminal(int(f.Fd())) {
		return nil
	}
	width, _, err := term.GetSize(int(f.Fd()))
	if err != nil || width <= 0 {
		width = 80
	}
	p := &progressLine{w: w, action: action, width: width}
	return func(e driver.TransferProgress) { p.update(e, time.Now()) }
}

type progressLine struct {
	w      io.Writer
	action string
	width  int

	start, last time.Time
	lastWidth   int
	total       int64
	confirming  bool
}

func (p *progressLine) update(e driver.TransferProgress, now time.Time) {
	if p.start.IsZero() {
		p.start = now
	}
	confirming := !e.Done && e.Total >= 0 && e.Transferred >= e.Total
	if !e.Done && now.Sub(p.last) < progressInterval && p.total == e.Total && p.confirming == confirming {
		return
	}
	p.last, p.total, p.confirming = now, e.Total, confirming

	amount := byteSize(float64(e.Transferred))
	status := "[大小未知]"
	if e.Total >= 0 {
		amount += "/" + byteSize(float64(e.Total))
		var fraction float64
		if e.Total > 0 {
			fraction = min(1, float64(e.Transferred)/float64(e.Total))
		}
		if e.Done && e.Err == nil {
			fraction = 1
		}
		const cells = 12
		filled := int(fraction * cells)
		bar := "[" + strings.Repeat("=", filled) + strings.Repeat("-", cells-filled) + "]"
		switch {
		case confirming:
			status = bar + " 确认中"
		case e.Err != nil && fraction >= 1:
			status = bar
		default:
			status = fmt.Sprintf("%s %3d%%", bar, int(fraction*100))
		}
	}
	if e.Done {
		if e.Err != nil {
			status += " 失败"
		} else {
			status += " 完成"
		}
	}
	row := p.action + " " + status + " " + amount
	if seconds := now.Sub(p.start).Seconds(); seconds > 0 && e.Transferred > 0 {
		rate := float64(e.Transferred) / seconds
		row += " " + formatRate(rate)
		if !e.Done && e.Transferred < e.Total {
			eta := formatETA(float64(e.Total-e.Transferred) / rate)
			// Keep the estimate intact even in narrow terminals; truncate the
			// filename first, and use a shorter label if needed.
			for _, label := range []string{" 预计剩余 ", " ETA "} {
				candidate := row + label + eta
				if fitted, _ := fitProgressLine(candidate, p.width-1); fitted == candidate {
					row = candidate
					break
				}
			}
		}
	}
	row, width := fitProgressLine(row+"  "+text(e.Key), p.width-1)
	if p.lastWidth > width {
		row += strings.Repeat(" ", p.lastWidth-width)
	}
	end := ""
	if e.Done {
		end = "\n"
		p.start, p.last, width = time.Time{}, time.Time{}, 0
	}
	_, _ = io.WriteString(p.w, "\r"+row+end)
	p.lastWidth = width
}

// Leave enough room for wide filenames without requiring terminal control codes
// beyond carriage return. Treat non-ASCII as at most two columns per rune.
func fitProgressLine(s string, limit int) (string, int) {
	width := 0
	for i, r := range s {
		cols := 1
		if r >= utf8.RuneSelf {
			cols = 2
		}
		if width+cols > limit {
			return s[:i], width
		}
		width += cols
	}
	return s, width
}

// Round up to whole seconds. Very slow initial samples can yield estimates
// larger than time.Duration can represent; bound the value before converting.
func formatETA(seconds float64) string {
	const maxETA = 999 * 24 * time.Hour
	if seconds > maxETA.Seconds() {
		return ">999d"
	}
	remaining := time.Duration(math.Ceil(seconds)) * time.Second
	if remaining >= 24*time.Hour {
		return fmt.Sprintf("%dd%dh", remaining/(24*time.Hour), (remaining%(24*time.Hour))/time.Hour)
	}
	return remaining.String()
}

func formatRate(bytesPerSecond float64) string {
	if bytesPerSecond < 1_000 {
		return "<0.001 MB/s"
	}
	return fmt.Sprintf("%.3f MB/s", bytesPerSecond/1_000_000)
}

func byteSize(n float64) string {
	if n < 1024 {
		return fmt.Sprintf("%.0f B", n)
	}
	units := [...]string{"KiB", "MiB", "GiB", "TiB", "PiB", "EiB"}
	i := 0
	for n /= 1024; n >= 1024 && i < len(units)-1; n /= 1024 {
		i++
	}
	return fmt.Sprintf("%.1f %s", n, units[i])
}
