package main

import (
	"net/http"

	"github.com/labstack/echo/v4"
)

// POST /api/inspections/:id/work-order
// Turned off 2026-11-29. This used to POST /v1/job on FYXT's open API, which
// overwrites an existing work order and reports success. Create the job in FYXT.
func (a *App) CreateFyxtWorkOrderHandler(c echo.Context) error {
	return c.JSON(http.StatusGone, map[string]string{
		"error": "Creating a work order from DukeCam is turned off. The old button used FYXT's open API, which overwrites existing jobs. Create the work order in FYXT.",
	})
}
