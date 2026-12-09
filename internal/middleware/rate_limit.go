package middleware

import (
	"math"
	"net/http"
	"strconv"
	"strings"

	"github.com/labstack/echo/v5"
	"github.com/postman17/gophprofile/internal/models"
	"github.com/postman17/gophprofile/internal/observability"
	"golang.org/x/time/rate"
)

// RateLimit bounds total business traffic per process with constant memory.
// It does not trust forwarded addresses or user-supplied identity headers.
// Health, probes and OpenAPI are exempt. Replicas have independent budgets.
func RateLimit(rps float64, burst int) echo.MiddlewareFunc {
	limiter := rate.NewLimiter(rate.Limit(rps), burst)
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c *echo.Context) error {
			path := c.Request().URL.Path
			business := path == "/api/v1" || strings.HasPrefix(path, "/api/v1/") || path == "/web" || strings.HasPrefix(path, "/web/")
			if rps <= 0 || !business || limiter.Allow() {
				return next(c)
			}
			observability.RateLimited.Inc()
			c.Response().Header().Set("Retry-After", strconv.FormatFloat(math.Max(1, math.Ceil(1/rps)), 'f', 0, 64))
			return c.JSON(http.StatusTooManyRequests, models.ErrorResponse{Error: "Too many requests"})
		}
	}
}
