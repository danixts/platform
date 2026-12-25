package middleware

import (
	"bytes"
	"errors"
	"fmt"
	"time"

	"github.com/gofiber/fiber/v3"

	"github.com/rs/zerolog"

	"github.com/danixts/platform/logger"
)

var silentPaths = map[string]struct{}{
	"/":               {},
	"/health":         {},
	"/healthz":        {},
	"/ready":          {},
	"/readyz":         {},
	"/metrics":        {},
	"/api/v1/health":  {},
	"/api/v1/healthz": {},
	"/api/v1/ready":   {},
	"/api/v1/readyz":  {},
}

type AccessLogOption func(*accessLogConfig)

type accessLogConfig struct {
	fields func(c fiber.Ctx) map[string]string
}

func WithAccessLogFields(fields func(c fiber.Ctx) map[string]string) AccessLogOption {
	return func(cfg *accessLogConfig) { cfg.fields = fields }
}

func AccessLog(opts ...AccessLogOption) fiber.Handler {
	var cfg accessLogConfig
	for _, opt := range opts {
		opt(&cfg)
	}
	return func(c fiber.Ctx) error {
		if _, skip := silentPaths[c.Path()]; skip {
			return c.Next()
		}

		requestStart := time.Now()
		err := c.Next()
		latency := time.Since(requestStart)

		status := c.Response().StatusCode()
		if err != nil && status < 400 {
			status = statusFromError(err)
		}

		size := 0
		if !bytes.Contains(c.Response().Header.ContentType(), []byte("text/event-stream")) {
			size = len(c.Response().Body())
		}

		logEvent := logger.Info().
			Str("method", c.Method()).
			Str("path", c.Path()).
			Int("status", status).
			Int("size", size).
			Str("ip", c.IP()).
			Dur("latency", latency).
			Str("request_id", RequestIDFromContext(c))

		if id, ok := c.Locals(identityKey{}).(*Identity); ok && id != nil {
			logEvent = logEvent.Str("account_uid", id.AccountUID).Str("user_uid", id.UserUID)
		}
		if route := c.Route(); route != nil && route.Path != "" {
			logEvent = logEvent.Str("route", route.Path)
		}
		if cfg.fields != nil {
			for key, value := range cfg.fields(c) {
				if value != "" {
					logEvent = logEvent.Str(key, value)
				}
			}
		}
		if err != nil {
			logEvent = withError(logEvent, err, status)
		}
		logEvent.Msg("http")
		return err
	}
}

// withError logs only the type of client errors: binding and validation
// messages quote the request body, which can carry personal data.
func withError(event *zerolog.Event, err error, status int) *zerolog.Event {
	if status < fiber.StatusInternalServerError {
		return event.Str("error_type", fmt.Sprintf("%T", err))
	}
	return event.Err(err)
}

type httpStatuser interface{ HTTPStatus() int }

func statusFromError(err error) int {
	var fe *fiber.Error
	if errors.As(err, &fe) {
		return fe.Code
	}
	var hs httpStatuser
	if errors.As(err, &hs) {
		if code := hs.HTTPStatus(); code >= 100 {
			return code
		}
	}
	return fiber.StatusInternalServerError
}
