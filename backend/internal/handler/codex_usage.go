package handler

import (
	"errors"
	"net/http"

	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
)

func (h *GatewayHandler) CodexUsage(c *gin.Context) {
	c.Header("Cache-Control", "private, no-store")
	key, ok := middleware.GetAPIKeyFromContext(c)
	if !ok || key == nil {
		middleware.AbortWithError(c, http.StatusUnauthorized, "INVALID_API_KEY", "API key required")
		return
	}
	usage, err := h.gatewayService.CodexUsageForKey(c.Request.Context(), key)
	switch {
	case errors.Is(err, service.ErrCodexUsageDenied):
		middleware.AbortWithError(c, http.StatusForbidden, "CODEX_USAGE_DISABLED", err.Error())
	case errors.Is(err, service.ErrCodexUsageGroup):
		middleware.AbortWithError(c, http.StatusConflict, "CODEX_USAGE_GROUP", err.Error())
	case err != nil:
		middleware.AbortWithError(c, http.StatusServiceUnavailable, "CODEX_USAGE_UNAVAILABLE", "Codex usage unavailable")
	default:
		c.JSON(http.StatusOK, usage)
	}
}
