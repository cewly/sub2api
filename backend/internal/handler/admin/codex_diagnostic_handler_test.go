package admin

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

type diagnosticAdminStub struct{ service.AdminService }

func (diagnosticAdminStub) GetAccount(_ context.Context, id int64) (*service.Account, error) {
	return &service.Account{ID: id, Platform: service.PlatformOpenAI, Type: service.AccountTypeOAuth}, nil
}

type diagnosticKeyRepoStub struct {
	service.APIKeyRepository
	key *service.APIKey
}

func (r diagnosticKeyRepoStub) GetByID(context.Context, int64) (*service.APIKey, error) {
	return r.key, nil
}

func TestCodexDiagnosticUsesOwnKeyAndNormalResponsesRoute(t *testing.T) {
	groupID := int64(10)
	key := &service.APIKey{UserID: 7, Key: "test-key", Status: service.StatusActive, GroupID: &groupID, Group: &service.Group{Platform: service.PlatformOpenAI}}
	h := &AccountHandler{adminService: diagnosticAdminStub{}}
	keys := service.NewAPIKeyService(diagnosticKeyRepoStub{key: key}, nil, nil, nil, nil, nil, nil)
	var models []string
	h.SetCodexDiagnosticRouter(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "/v1/responses", r.URL.Path)
		require.Equal(t, http.MethodPost, r.Method)
		require.Equal(t, "Bearer test-key", r.Header.Get("Authorization"))
		require.True(t, service.IsCodexDiagnostic(r.Context()))
		body, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		require.True(t, gjson.GetBytes(body, "stream").Bool())
		require.Equal(t, "low", gjson.GetBytes(body, "reasoning.effort").String())
		require.Contains(t, gjson.GetBytes(body, "input.0.content.0.text").String(), "355")
		models = append(models, gjson.GetBytes(body, "model").String())
		w.WriteHeader(http.StatusTooManyRequests)
		_, err = fmt.Fprint(w, `{"error":{"code":"rate_limited","message":"sensitive upstream detail"}}`)
		require.NoError(t, err)
	}), keys)
	admin := gin.New()
	userID := int64(8)
	admin.POST("/accounts/:id/codex-diagnostic", func(c *gin.Context) {
		c.Set(string(middleware.ContextKeyUser), middleware.AuthSubject{UserID: userID})
		h.DiagnoseCodexModels(c)
	})
	request := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/accounts/17/codex-diagnostic", strings.NewReader(`{"api_key_id":11,"models":["gpt-5.5","gpt-5.4"]}`))
		req.Header.Set("Content-Type", "application/json")
		writer := httptest.NewRecorder()
		admin.ServeHTTP(writer, req)
		return writer
	}

	require.Equal(t, http.StatusForbidden, request().Code)
	require.Empty(t, models)
	userID = key.UserID
	result := request()
	require.Equal(t, http.StatusOK, result.Code, result.Body.String())
	require.Equal(t, []string{"gpt-5.5", "gpt-5.4"}, models)
	require.Equal(t, "failed", gjson.Get(result.Body.String(), "data.items.0.status").String())
	require.Equal(t, "rate_limited", gjson.Get(result.Body.String(), "data.items.0.gateway_error_code").String())
	require.NotContains(t, result.Body.String(), "sensitive upstream detail")
	require.NotContains(t, result.Body.String(), "test-key")
}

func TestCodexDiagnosticRequiresCompleteStreamAndBoundsCapture(t *testing.T) {
	partial := "data: {\"type\":\"response.output_text.delta\",\"delta\":\"1, 2\"}\n\n"
	_, complete := codexDiagnosticOutput([]byte(partial))
	require.False(t, complete)
	text, complete := codexDiagnosticOutput([]byte(partial + "data: {\"type\":\"response.completed\"}\n\n"))
	require.True(t, complete)
	require.Equal(t, "1, 2", text)

	w := &codexDiagnosticRecorder{ResponseRecorder: httptest.NewRecorder()}
	n, err := w.WriteString(strings.Repeat("1", codexDiagnosticMaxResponseBytes+1))
	require.NoError(t, err)
	require.Equal(t, codexDiagnosticMaxResponseBytes+1, n)
	_, err = w.Write([]byte(partial))
	require.NoError(t, err)
	require.True(t, w.truncated)
	require.Empty(t, w.Body.Bytes())
}

func TestCodexDiagnosticSupportsNewGPTModelsAndSharedIdentity(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "service", "testdata", "lmfpd_gpt_reference.json"))
	require.NoError(t, err)
	var fixtures []struct {
		Model         string `json:"model"`
		ExpectedCount int    `json:"expected_count"`
		Text          string `json:"text"`
	}
	require.NoError(t, json.Unmarshal(raw, &fixtures))
	byModel := make(map[string]struct {
		ExpectedCount int
		Text          string
	}, len(fixtures))
	for _, f := range fixtures {
		byModel[f.Model] = struct {
			ExpectedCount int
			Text          string
		}{ExpectedCount: f.ExpectedCount, Text: f.Text}
	}
	require.Contains(t, byModel, "gpt-6.2-sol")
	require.Contains(t, byModel, "gpt-6.1-sol")

	groupID := int64(10)
	key := &service.APIKey{UserID: 7, Key: "test-key", Status: service.StatusActive, GroupID: &groupID, Group: &service.Group{Platform: service.PlatformOpenAI}}
	h := &AccountHandler{adminService: diagnosticAdminStub{}}
	keys := service.NewAPIKeyService(diagnosticKeyRepoStub{key: key}, nil, nil, nil, nil, nil, nil)
	h.SetCodexDiagnosticRouter(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, readErr := io.ReadAll(r.Body)
		require.NoError(t, readErr)
		model := gjson.GetBytes(body, "model").String()
		var text string
		switch model {
		case "gpt-6.2-sol", "gpt-6.1-sol":
			text = byModel[model].Text
		case "gpt-6.2-astra":
			parts := make([]string, 300)
			for i := range parts {
				parts[i] = strconv.Itoa(i + 1)
			}
			text = strings.Join(parts, ", ")
		default:
			t.Fatalf("unexpected model: %s", model)
		}
		payload, marshalErr := json.Marshal(map[string]any{"type": "response.output_text.delta", "delta": text})
		require.NoError(t, marshalErr)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprintf(w, "data: %s\n\ndata: {\"type\":\"response.completed\"}\n\n", payload)
	}), keys)

	admin := gin.New()
	admin.POST("/accounts/:id/codex-diagnostic", func(c *gin.Context) {
		c.Set(string(middleware.ContextKeyUser), middleware.AuthSubject{UserID: key.UserID})
		h.diagnoseCodexModels(c, func() (service.ModelTraceChallenge, error) {
			return service.ModelTraceChallenge{Prompt: "1..355", ExpectedCount: 300}, nil
		})
	})

	req := httptest.NewRequest(http.MethodPost, "/accounts/17/codex-diagnostic", strings.NewReader(`{"api_key_id":11,"models":["gpt-6.2-sol","gpt-6.1-sol","gpt-6.2-astra"]}`))
	req.Header.Set("Content-Type", "application/json")
	writer := httptest.NewRecorder()
	admin.ServeHTTP(writer, req)
	require.Equal(t, http.StatusOK, writer.Code, writer.Body.String())

	bodyStr := writer.Body.String()
	require.Equal(t, "normal", gjson.Get(bodyStr, "data.items.0.status").String())
	require.Equal(t, "gpt-6.2-sol", gjson.Get(bodyStr, "data.items.0.predicted_model").String())

	require.Equal(t, "normal", gjson.Get(bodyStr, "data.items.1.status").String())
	require.Equal(t, "gpt-6-astra/6.1-sol", gjson.Get(bodyStr, "data.items.1.predicted_model").String())

	require.Equal(t, "uncertain", gjson.Get(bodyStr, "data.items.2.status").String())
	require.Equal(t, "not_model_sequence", gjson.Get(bodyStr, "data.items.2.reason").String())
}
