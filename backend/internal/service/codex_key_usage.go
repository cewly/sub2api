package service

import (
	"context"
	"errors"
	"math"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/pagination"
)

var (
	ErrCodexUsageDenied = errors.New("Codex usage is disabled for this key")
	ErrCodexUsageGroup  = errors.New("a single active OpenAI OAuth account is required")
)

// CodexKeyUsage only exposes quota fields. Never serialize Account or Extra.
type CodexKeyUsage struct {
	UpdatedAt *time.Time      `json:"updated_at"`
	FiveHour  *CodexKeyWindow `json:"five_hour"`
	SevenDay  *CodexKeyWindow `json:"seven_day"`
}

type CodexKeyWindow struct {
	Used      float64    `json:"used_percent"`
	Remaining float64    `json:"remaining_percent"`
	ResetsAt  *time.Time `json:"reset_at"`
}

func codexUsageEnabled(key *APIKey) bool {
	if key == nil || !key.IsActive() || key.IsExpired() || key.IsQuotaExhausted() ||
		key.GroupID == nil || *key.GroupID <= 0 || key.Group == nil || !key.Group.IsActive() ||
		key.Group.ID != *key.GroupID || key.Group.Platform != PlatformOpenAI {
		return false
	}
	id := strconv.FormatInt(*key.GroupID, 10)
	for _, allowed := range strings.Split(os.Getenv("CODEX_USAGE_GROUP_IDS"), ",") {
		if strings.TrimSpace(allowed) == id {
			return true
		}
	}
	return false
}

func (s *GatewayService) CodexUsageForKey(ctx context.Context, key *APIKey) (*CodexKeyUsage, error) {
	if !codexUsageEnabled(key) {
		return nil, ErrCodexUsageDenied
	}
	// Include inactive accounts: temporarily disabling one must not make a pool eligible.
	accounts, _, err := s.accountRepo.ListWithFilters(ctx, pagination.PaginationParams{Page: 1, PageSize: 2}, "", "", "", "", *key.GroupID, "")
	if err != nil {
		return nil, err
	}
	if len(accounts) != 1 || !accounts[0].IsActive() || !accounts[0].IsOpenAIOAuth() || accounts[0].IsShadow() {
		return nil, ErrCodexUsageGroup
	}
	extra := accounts[0].Extra
	out := &CodexKeyUsage{}
	if stamp, ok := extra["codex_usage_updated_at"].(string); ok {
		if updated, err := parseTime(stamp); err == nil {
			out.UpdatedAt = &updated
		}
	}
	now := time.Now()
	out.FiveHour = codexKeyWindow(extra, "5h", now)
	out.SevenDay = codexKeyWindow(extra, "7d", now)
	return out, nil
}

func codexKeyWindow(extra map[string]any, name string, now time.Time) *CodexKeyWindow {
	raw := extra["codex_"+name+"_used_percent"]
	var used float64
	switch value := raw.(type) {
	case float64:
		used = value
	case int:
		used = float64(value)
	case string:
		var err error
		used, err = strconv.ParseFloat(value, 64)
		if err != nil {
			return nil
		}
	default:
		return nil
	}
	if math.IsNaN(used) || used < 0 || used > 100 {
		return nil
	}
	p := buildCodexUsageProgressFromExtra(extra, name, now)
	if p == nil {
		return nil
	}
	if p.ResetsAt != nil && !now.Before(*p.ResetsAt) {
		// The previous window has ended. Do not present its reset as a future event.
		if used != 0 {
			return nil
		}
		p.ResetsAt = nil
	}
	return &CodexKeyWindow{Used: used, Remaining: 100 - used, ResetsAt: p.ResetsAt}
}
