package service

import (
	"encoding/json"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestModelTraceGPTReferenceParity(t *testing.T) {
	raw, err := os.ReadFile("testdata/modeltrace_gpt_reference.json")
	require.NoError(t, err)
	var samples []struct {
		Model         string `json:"model"`
		ExpectedCount int    `json:"expected_count"`
		ParsedCount   int    `json:"parsed_count"`
		Text          string `json:"text"`
	}
	require.NoError(t, json.Unmarshal(raw, &samples))
	require.Len(t, samples, 8)
	for _, sample := range samples {
		t.Run(sample.Model, func(t *testing.T) {
			prediction, commit, err := ModelTracePredictCommitted(sample.Text, sample.ExpectedCount)
			require.NoError(t, err)
			require.Equal(t, sample.Model, prediction.Model)
			require.True(t, ModelTraceMatchesTarget(sample.Model, prediction.Model))
			require.Equal(t, sample.ParsedCount, prediction.ParsedCount)
			require.Greater(t, prediction.Probability, 0.4)
			require.Equal(t, modelTraceFallbackCommit, commit)
		})
	}
}

func TestLMDetectorGPTReferenceParity(t *testing.T) {
	raw, err := os.ReadFile("testdata/lmfpd_gpt_reference.json")
	require.NoError(t, err)
	var samples []struct {
		Model               string `json:"model"`
		ExpectedModel       string `json:"expected_model"`
		ExpectedDisplayName string `json:"expected_display_name"`
		ExpectedCount       int    `json:"expected_count"`
		ParsedCount         int    `json:"parsed_count"`
		Text                string `json:"text"`
	}
	require.NoError(t, json.Unmarshal(raw, &samples))
	require.GreaterOrEqual(t, len(samples), 12)
	for _, sample := range samples {
		t.Run(sample.Model, func(t *testing.T) {
			prediction, commit, err := ModelTracePredictCommitted(sample.Text, sample.ExpectedCount)
			require.NoError(t, err)
			require.Equal(t, sample.ExpectedModel, prediction.Model)
			require.Equal(t, sample.ExpectedDisplayName, prediction.DisplayName)
			require.True(t, ModelTraceMatchesTarget(sample.Model, prediction.Model))
			require.Equal(t, sample.ParsedCount, prediction.ParsedCount)
			require.Greater(t, prediction.Probability, 0.5)
			require.Equal(t, modelTraceFallbackCommit, commit)
		})
	}
}

func TestModelTraceCodexGPTModelCatalogAndAliases(t *testing.T) {
	models, err := ModelTraceGPTModels()
	require.NoError(t, err)
	require.Equal(t, []string{
		"gpt-6.2-sol",
		"gpt-6.2-astra",
		"gpt-6.1-sol",
		"gpt-6.1-terra",
		"gpt-6-sol",
		"gpt-6-astra",
		"gpt-6-luna",
		"gpt-5.6-sol",
		"gpt-5.6-terra",
		"gpt-5.6-luna",
		"gpt-5.5",
		"gpt-5.4",
	}, models)
	require.NotContains(t, models, "gpt-4o")

	require.True(t, ModelTraceMatchesTarget("gpt-6-astra", "gpt-6-astra"))
	require.True(t, ModelTraceMatchesTarget("gpt-6.1-sol", "gpt-6-astra"))
	require.False(t, ModelTraceMatchesTarget("gpt-6.2-sol", "gpt-6-astra"))
	require.False(t, ModelTraceMatchesTarget("gpt-6.2-astra", "gpt-6.2-sol"))
}

func TestModelTraceRejectsTruncatedChallenge(t *testing.T) {
	prediction, _, err := ModelTracePredictCommitted("1 2 3 4 5", 332)
	require.ErrorIs(t, err, ErrModelTraceInsufficientNumbers)
	require.Equal(t, 5, prediction.ParsedCount)
}

func TestModelTraceRejectsNonModelSequence(t *testing.T) {
	parts := make([]string, 300)
	for i := range parts {
		parts[i] = strconv.Itoa(i + 1)
	}
	prediction, _, err := ModelTracePredictCommitted(strings.Join(parts, ", "), 300)
	require.ErrorIs(t, err, ErrModelTraceNotModelSequence)
	require.Equal(t, 300, prediction.ParsedCount)
}

func TestModelTraceBankRejectsInvalidData(t *testing.T) {
	_, err := parseModelTraceBank([]byte(`{"built_at":"2026-11-25T04:42:35.713Z","models":[{"id":"gpt-1"}]}`), []byte(`bad`))
	require.Error(t, err)
}
