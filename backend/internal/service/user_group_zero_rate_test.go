//go:build unit

package service

import (
	"context"
	"math"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestValidUserGroupRateMultiplier(t *testing.T) {
	for _, rate := range []float64{0, 0.001, 0.5, 1, 2} {
		require.True(t, validUserGroupRateMultiplier(rate))
	}
	for _, rate := range []float64{-0.001, -1, math.NaN(), math.Inf(1), math.Inf(-1)} {
		require.False(t, validUserGroupRateMultiplier(rate))
	}
}

func TestUserGroupRateResolver_ZeroOverridesDefaultAndSurvivesCache(t *testing.T) {
	rate := 0.0
	repo := &userGroupRateResolverRepoStub{rate: &rate}
	resolver := newUserGroupRateResolver(repo, nil, time.Minute, nil, "service.test")
	require.Zero(t, resolver.Resolve(context.Background(), 101, 202, 1.5))
	require.Zero(t, resolver.Resolve(context.Background(), 101, 202, 1.5))
	require.Equal(t, 1, repo.calls)
}
