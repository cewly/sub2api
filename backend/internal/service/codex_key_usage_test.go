package service

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/pagination"
	"github.com/stretchr/testify/require"
)

type usageGroupRepo struct {
	AccountRepository
	group    int64
	accounts []Account
}

func (r *usageGroupRepo) ListWithFilters(_ context.Context, params pagination.PaginationParams, _, _, _, _ string, groupID int64, _ string) ([]Account, *pagination.PaginationResult, error) {
	r.group = groupID
	return r.accounts, nil, nil
}

func TestCodexUsageForKey(t *testing.T) {
	group := &Group{ID: 17, Platform: PlatformOpenAI, Status: StatusActive}
	key := &APIKey{GroupID: &group.ID, Group: group, Status: StatusActive}
	repo := &usageGroupRepo{}
	s := &GatewayService{accountRepo: repo}
	query := func() (*CodexKeyUsage, error) { return s.CodexUsageForKey(context.Background(), key) }
	t.Setenv("CODEX_USAGE_GROUP_IDS", "117")
	_, err := query()
	require.ErrorIs(t, err, ErrCodexUsageDenied)
	t.Setenv("CODEX_USAGE_GROUP_IDS", "5, 17")
	group.Platform = PlatformAnthropic
	_, err = query()
	require.ErrorIs(t, err, ErrCodexUsageDenied)
	group.Platform = PlatformOpenAI
	key.Status = StatusAPIKeyExpired
	_, err = query()
	require.ErrorIs(t, err, ErrCodexUsageDenied)
	require.Zero(t, repo.group)
	key.Status = StatusActive
	now := time.Now().UTC().Truncate(time.Second)
	a := Account{Status: StatusActive, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Extra: map[string]any{
		"codex_usage_updated_at": now.Format(time.RFC3339),
		"codex_5h_used_percent":  0.0, "codex_5h_reset_after_seconds": 3600,
		"codex_7d_used_percent": 100.0, "private": "hidden",
	}}
	for _, accounts := range [][]Account{nil, {a, a}, {a, {}}, {{}}, {{Status: StatusActive, Platform: PlatformOpenAI, Type: AccountTypeAPIKey}}} {
		repo.accounts = accounts
		_, err = query()
		require.ErrorIs(t, err, ErrCodexUsageGroup)
	}
	repo.accounts = []Account{a}
	out, err := query()
	require.NoError(t, err)
	require.Equal(t, group.ID, repo.group)
	require.Equal(t, now, *out.UpdatedAt)
	require.Equal(t, 100.0, out.FiveHour.Remaining)
	require.Equal(t, now.Add(time.Hour), *out.FiveHour.ResetsAt)
	require.Zero(t, out.SevenDay.Remaining)
	data, err := json.Marshal(out)
	require.NoError(t, err)
	require.NotContains(t, string(data), "hidden")
	delete(a.Extra, "codex_7d_used_percent")
	a.Extra["codex_5h_reset_at"] = now.Add(-time.Hour).Format(time.RFC3339)
	for _, invalid := range []any{"NaN", "invalid", nil, 101, -1, 23.5} {
		a.Extra["codex_5h_used_percent"] = invalid
		out, err = query()
		require.NoError(t, err)
		require.Nil(t, out.FiveHour)
		require.Nil(t, out.SevenDay)
	}
}
