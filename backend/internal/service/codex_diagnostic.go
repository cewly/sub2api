package service

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
)

type codexDiagnosticTargetKey struct{}

// WithCodexDiagnosticTarget marks only server-created diagnostics; no request header can pin an account.
func WithCodexDiagnosticTarget(ctx context.Context, accountID int64) context.Context {
	return context.WithValue(ctx, codexDiagnosticTargetKey{}, accountID)
}

func codexDiagnosticTarget(ctx context.Context) int64 {
	id, _ := ctx.Value(codexDiagnosticTargetKey{}).(int64)
	return id
}

func IsCodexDiagnostic(ctx context.Context) bool {
	return codexDiagnosticTarget(ctx) > 0
}

func filterCodexDiagnosticAccounts(ctx context.Context, accounts []Account) []Account {
	target := codexDiagnosticTarget(ctx)
	if target <= 0 {
		return accounts
	}
	for _, account := range accounts {
		if account.ID == target && account.IsOpenAIOAuthLike() {
			return []Account{account}
		}
	}
	return nil
}

func NewCodexDiagnosticRequest(ctx context.Context, model string, challenge ModelTraceChallenge) (*http.Request, error) {
	body, err := json.Marshal(map[string]any{
		"model":        model,
		"stream":       true,
		"store":        false,
		"instructions": "Answer the user's request directly without using tools.",
		"reasoning": map[string]any{
			"effort": "low",
		},
		"input": []map[string]any{{
			"role": "user",
			"content": []map[string]string{{
				"type": "input_text",
				"text": challenge.Prompt,
			}},
		}},
	})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "/v1/responses", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	applyOpenAICodexProbeHeaders(req.Header)
	return req, nil
}
