package coordinator

import (
	"github.com/labstack/echo/v4"
	"github.com/labstack/echo/v4/middleware"
)

// maxRequestBodySize caps every request body the coordinator reads, in the
// notation of echo's BodyLimit middleware (8 MiB). API bodies are JSON
// documents far below it. Without a cap the JSON binder buffers whatever a
// client sends, and the login routes accept bodies from anyone.
const maxRequestBodySize = "8M"

// pcapImportRoute takes larger uploads and enforces its own limit.
const pcapImportRoute = "/api/v4/imports/pcap"

// requestBodyLimit rejects a body over maxRequestBodySize with 413 when the
// client declares the length, and stops reading at the limit when it does not.
func requestBodyLimit() echo.MiddlewareFunc {
	return middleware.BodyLimitWithConfig(middleware.BodyLimitConfig{
		Skipper: func(c echo.Context) bool { return c.Path() == pcapImportRoute },
		Limit:   maxRequestBodySize,
	})
}
