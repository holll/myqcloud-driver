package driver

import (
	"context"
	"errors"
	"fmt"
	"strings"

	cos "github.com/tencentyun/cos-go-sdk-v5"
)

// Restore requests restoration of an archived object from COS.
// days must be 1–365 for ordinary archive/deep-archive objects; 0 omits the
// Days element for Intelligent-Tiering objects. tier selects the restore mode:
// Standard (the default), Bulk, or Expedited, matched case-insensitively.
// The returned int is the successful HTTP status code, or 0 on error.
func (c *Client) Restore(ctx context.Context, key string, days int, tier string) (int, error) {
	if err := c.requireBucket(); err != nil {
		return 0, err
	}
	if err := checkKey(key); err != nil {
		return 0, err
	}
	if days < 0 || days > 365 {
		return 0, errors.New("恢复天数须为 0 到 365；0 仅用于智能分层存储的归档恢复")
	}
	mode, err := restoreTier(tier)
	if err != nil {
		return 0, err
	}
	opt := &cos.ObjectRestoreOptions{
		Days: days,
		Tier: &cos.CASJobParameters{Tier: mode},
	}
	resp, err := c.sdk.Object.PostRestore(ctx, key, opt)
	if err != nil {
		return 0, fmt.Errorf("恢复归档对象 %q: %w", key, err)
	}
	return resp.StatusCode, nil
}

func restoreTier(tier string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(tier)) {
	case "", "standard":
		return "Standard", nil
	case "bulk":
		return "Bulk", nil
	case "expedited":
		return "Expedited", nil
	default:
		return "", fmt.Errorf("无效的恢复模式 %q（可选 Standard、Bulk、Expedited）", tier)
	}
}
