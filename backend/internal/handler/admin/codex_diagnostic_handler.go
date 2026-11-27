package admin

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/response"
	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

func (h *AccountHandler) SetCodexDiagnosticRouter(router http.Handler, keys *service.APIKeyService) {
	h.codexDiagnosticRouter = router
	h.codexDiagnosticKeys = keys
}

func (h *AccountHandler) CodexDiagnosticModels(c *gin.Context) {
	models, err := service.ModelTraceGPTModels()
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}
	response.Success(c, gin.H{"models": models, "commit": service.ModelTraceBankCommit()})
}

type codexDiagnosticItem struct {
	Model            string  `json:"model"`
	Status           string  `json:"status"`
	Reason           string  `json:"reason,omitempty"`
	PredictedModel   string  `json:"predicted_model,omitempty"`
	Probability      float64 `json:"probability,omitempty"`
	ParsedCount      int     `json:"parsed_number_count,omitempty"`
	HTTPStatus       int     `json:"http_status,omitempty"`
	GatewayErrorCode string  `json:"gateway_error_code,omitempty"`
}

const codexDiagnosticMaxResponseBytes = 2 << 20

type codexDiagnosticRecorder struct {
	*httptest.ResponseRecorder
	truncated bool
}

func (w *codexDiagnosticRecorder) Write(data []byte) (int, error) {
	if w.truncated || len(data) > codexDiagnosticMaxResponseBytes-w.Body.Len() {
		w.truncated = true
		return len(data), nil
	}
	return w.ResponseRecorder.Write(data)
}

func (w *codexDiagnosticRecorder) WriteString(data string) (int, error) {
	if w.truncated || len(data) > codexDiagnosticMaxResponseBytes-w.Body.Len() {
		w.truncated = true
		return len(data), nil
	}
	return w.ResponseRecorder.WriteString(data)
}

func codexDiagnosticGatewayError(raw []byte) string {
	if len(raw) > 16<<10 {
		raw = raw[:16<<10]
	}
	for _, path := range []string{"reason", "error.code"} {
		code := gjson.GetBytes(raw, path).String()
		if code == "" || len(code) > 64 {
			continue
		}
		for _, character := range code {
			if character >= 'a' && character <= 'z' || character >= 'A' && character <= 'Z' || character >= '0' && character <= '9' || character == '_' || character == '-' || character == '.' {
				continue
			}
			code = ""
			break
		}
		if code != "" {
			return code
		}
	}
	return ""
}

func codexDiagnosticOutput(raw []byte) (string, bool) {
	completed := false
	streamed := false
	var output strings.Builder
	scanner := bufio.NewScanner(bytes.NewReader(raw))
	scanner.Buffer(make([]byte, 4096), 2<<20)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if payload == "[DONE]" {
			continue
		}
		streamed = true
		switch gjson.Get(payload, "type").String() {
		case "response.output_text.delta":
			output.WriteString(gjson.Get(payload, "delta").String())
		case "response.completed":
			completed = true
			if output.Len() == 0 {
				gjson.Get(payload, "response.output").ForEach(func(_, message gjson.Result) bool {
					message.Get("content").ForEach(func(_, part gjson.Result) bool {
						if part.Get("type").String() == "output_text" {
							output.WriteString(part.Get("text").String())
						}
						return true
					})
					return true
				})
			}
		}
	}
	if streamed {
		return output.String(), completed && scanner.Err() == nil
	}
	var body map[string]any
	if json.Unmarshal(raw, &body) != nil {
		return "", false
	}
	if gjson.GetBytes(raw, "status").String() != "completed" {
		return "", false
	}
	if text := gjson.GetBytes(raw, "output_text").String(); text != "" {
		return text, true
	}
	return gjson.GetBytes(raw, "output.0.content.0.text").String(), true
}

func (h *AccountHandler) DiagnoseCodexModels(c *gin.Context) {
	h.diagnoseCodexModels(c, service.NewModelTraceChallenge)
}

func (h *AccountHandler) diagnoseCodexModels(c *gin.Context, generateChallenge func() (service.ModelTraceChallenge, error)) {
	accountID, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil || accountID <= 0 {
		response.BadRequest(c, "Invalid account ID")
		return
	}
	if h.codexDiagnosticRouter == nil || h.codexDiagnosticKeys == nil {
		response.Error(c, http.StatusServiceUnavailable, "Codex diagnostic unavailable")
		return
	}
	var input struct {
		APIKeyID int64    `json:"api_key_id"`
		Models   []string `json:"models"`
	}
	if err := c.ShouldBindJSON(&input); err != nil || input.APIKeyID <= 0 || len(input.Models) == 0 || len(input.Models) > 32 {
		response.BadRequest(c, "Select an API key and up to 32 models")
		return
	}
	subject, authorized := middleware.GetAuthSubjectFromContext(c)
	if !authorized || subject.UserID <= 0 {
		response.ErrorWithDetails(c, http.StatusForbidden, "Admin user required", "FORBIDDEN", nil)
		return
	}
	key, err := h.codexDiagnosticKeys.GetByID(c.Request.Context(), input.APIKeyID)
	if err != nil || key == nil || key.UserID != subject.UserID || !key.IsActive() || key.IsExpired() || key.IsQuotaExhausted() || key.Key == "" {
		response.ErrorWithDetails(c, http.StatusForbidden, "API key unavailable or not owned by this admin", "API_KEY_UNAVAILABLE", nil)
		return
	}
	if key.GroupID == nil || key.Group == nil || key.Group.Platform != service.PlatformOpenAI {
		response.BadRequest(c, "Select an API key from an OpenAI group")
		return
	}
	account, err := h.adminService.GetAccount(c.Request.Context(), accountID)
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}
	if !account.IsOpenAIOAuthLike() {
		response.BadRequest(c, "Select an OpenAI OAuth or setup-token account")
		return
	}
	allowed, err := service.ModelTraceGPTModels()
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}
	modelSet := make(map[string]bool, len(allowed))
	for _, model := range allowed {
		modelSet[model] = true
	}
	seen := make(map[string]bool, len(input.Models))
	for _, model := range input.Models {
		if !modelSet[model] || seen[model] {
			response.BadRequest(c, "Invalid or duplicate GPT model")
			return
		}
		seen[model] = true
	}
	results := make([]codexDiagnosticItem, 0, len(input.Models))
	for _, model := range input.Models {
		if c.Request.Context().Err() != nil {
			break
		}
		item := codexDiagnosticItem{Model: model, Status: "failed"}
		challenge, challengeErr := generateChallenge()
		if challengeErr != nil {
			item.Reason = "challenge_generation_failed"
			results = append(results, item)
			continue
		}
		// Keep authentication, scheduling and billing in the normal gateway.
		modelCtx, cancel := context.WithTimeout(service.WithCodexDiagnosticTarget(c.Request.Context(), accountID), 120*time.Second)
		request, requestErr := service.NewCodexDiagnosticRequest(modelCtx, model, challenge)
		if requestErr != nil {
			cancel()
			item.Reason = "request_build_failed"
			results = append(results, item)
			continue
		}
		for _, name := range []string{"X-Forwarded-For", "X-Real-IP", "CF-Connecting-IP", "True-Client-IP"} {
			if values := c.Request.Header.Values(name); len(values) > 0 {
				request.Header[name] = append([]string(nil), values...)
			}
		}
		request.Header.Set("Authorization", "Bearer "+key.Key)
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("Accept", "text/event-stream")
		request.RemoteAddr = c.Request.RemoteAddr
		request.Host = c.Request.Host
		writer := &codexDiagnosticRecorder{ResponseRecorder: httptest.NewRecorder()}
		h.codexDiagnosticRouter.ServeHTTP(writer, request)
		cancel()
		item.HTTPStatus = writer.Code
		if writer.Code < 200 || writer.Code >= 300 {
			item.Reason = "gateway_request_failed"
			item.GatewayErrorCode = codexDiagnosticGatewayError(writer.Body.Bytes())
			results = append(results, item)
			continue
		}
		if writer.truncated {
			item.Reason = "response_too_large"
			results = append(results, item)
			continue
		}
		diagnosticText, complete := codexDiagnosticOutput(writer.Body.Bytes())
		if !complete {
			item.Reason = "response_incomplete"
			results = append(results, item)
			continue
		}
		prediction, _, predictErr := service.ModelTracePredictCommitted(diagnosticText, challenge.ExpectedCount)
		item.ParsedCount = prediction.ParsedCount
		if predictErr != nil {
			item.Status = "uncertain"
			if errors.Is(predictErr, service.ErrModelTraceNotModelSequence) {
				item.Reason = "not_model_sequence"
			} else {
				item.Reason = "insufficient_numbers"
			}
			results = append(results, item)
			continue
		}
		item.PredictedModel = prediction.DisplayName
		if item.PredictedModel == "" {
			item.PredictedModel = prediction.Model
		}
		item.Probability = prediction.Probability
		if service.ModelTraceMatchesTarget(model, prediction.Model) {
			item.Status = "normal"
		} else {
			item.Status = "degraded"
			item.Reason = "fingerprint_mismatch"
		}
		results = append(results, item)
	}
	response.Success(c, gin.H{"items": results, "canceled": c.Request.Context().Err() != nil})
}
