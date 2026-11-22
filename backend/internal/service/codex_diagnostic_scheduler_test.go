package service

import (
	"context"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/stretchr/testify/require"
)

func TestCodexDiagnosticSchedulerDoesNotSwitchAccounts(t *testing.T) {
	for _, tc := range []struct{ name, enabled string }{{"legacy", "false"}, {"advanced", "true"}} {
		t.Run(tc.name, func(t *testing.T) {
			testCodexDiagnosticScheduler(t, tc.enabled)
		})
	}
}

func testCodexDiagnosticScheduler(t *testing.T, enabled string) {
	t.Helper()
	resetOpenAIAdvancedSchedulerSettingCacheForTest()
	t.Cleanup(resetOpenAIAdvancedSchedulerSettingCacheForTest)
	ctx := context.Background()
	groupID := int64(42)
	other := Account{ID: 1, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Status: StatusActive, Schedulable: true, Concurrency: 1}
	target := other
	target.ID, target.Priority = 2, 10
	cfg := &config.Config{}
	settings := &openAIAdvancedSchedulerSettingRepoStub{values: map[string]string{openAIAdvancedSchedulerSettingKey: enabled}}
	svc := &OpenAIGatewayService{
		accountRepo:        schedulerTestOpenAIAccountRepo{accounts: []Account{other, target}},
		cache:              &schedulerTestGatewayCache{},
		cfg:                cfg,
		rateLimitService:   &RateLimitService{settingService: NewSettingService(settings, cfg)},
		concurrencyService: NewConcurrencyService(schedulerTestConcurrencyCache{}),
	}
	require.Equal(t, enabled == "true", svc.isOpenAIAdvancedSchedulerEnabled(ctx))
	require.NoError(t, svc.getOpenAIWSStateStore().BindResponseAccount(ctx, groupID, "resp_other", other.ID, time.Hour))

	selectAccount := func(ctx context.Context, excluded map[int64]struct{}) (*AccountSelectionResult, error) {
		result, _, err := svc.SelectAccountWithScheduler(ctx, &groupID, "resp_other", "session", "gpt-5.4", excluded, OpenAIUpstreamTransportAny, false)
		return result, err
	}
	ctx = WithCodexDiagnosticTarget(ctx, target.ID)
	result, err := selectAccount(ctx, nil)
	require.NoError(t, err)
	require.NotNil(t, result)
	require.Equal(t, target.ID, result.Account.ID)
	if result.ReleaseFunc != nil {
		result.ReleaseFunc()
	}

	result, err = selectAccount(ctx, map[int64]struct{}{target.ID: {}})
	require.ErrorIs(t, err, ErrNoAvailableAccounts)
	require.Nil(t, result)

	result, err = selectAccount(WithCodexDiagnosticTarget(ctx, 99), nil)
	require.ErrorIs(t, err, ErrNoAvailableAccounts)
	require.Nil(t, result)
}
