package main

import (
	"fmt"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/labstack/echo/v4"
)

// createWorkOrderRequest is the JSON body for the work order creation endpoint.
type createWorkOrderRequest struct {
	Description string  `json:"description"`
	Priority    string  `json:"priority"`
	TargetDate  *string `json:"target_date,omitempty"`
}

// POST /api/inspections/:id/work-order
// Creates a work order through FYXT's app API. The open API is not used:
// POST /v1/job there overwrites an existing job and reports success.
func (a *App) CreateFyxtWorkOrderHandler(c echo.Context) error {
	ctx := c.Request().Context()

	if a.fyxtApp == nil || !a.fyxtApp.enabled() {
		return c.JSON(http.StatusServiceUnavailable, map[string]string{
			"error": "FYXT work orders are not configured",
		})
	}

	id, err := strconv.Atoi(c.Param("id"))
	if err != nil {
		return c.JSON(http.StatusBadRequest, map[string]string{"error": "invalid inspection id"})
	}

	var req createWorkOrderRequest
	if err := c.Bind(&req); err != nil {
		return c.JSON(http.StatusBadRequest, map[string]string{"error": "invalid request body"})
	}
	req.Description = strings.TrimSpace(req.Description)
	if req.Description == "" {
		return c.JSON(http.StatusBadRequest, map[string]string{"error": "description is required"})
	}
	if req.Priority == "" {
		req.Priority = "Medium"
	}
	if _, ok := fyxtPriorityID[req.Priority]; !ok {
		return c.JSON(http.StatusBadRequest, map[string]string{"error": "invalid priority"})
	}

	if !a.propertyOS.IsConfigured() {
		return c.JSON(http.StatusServiceUnavailable, map[string]string{"error": "PropertyOS not configured"})
	}

	insp, err := a.db.GetInspectionByID(ctx, id)
	if err != nil {
		return c.JSON(http.StatusNotFound, map[string]string{"error": "inspection not found"})
	}

	buildingOSID := insp.PropertyID
	if insp.BuildingID != nil && *insp.BuildingID > 0 {
		buildingOSID = *insp.BuildingID
	}
	buildings, err := a.propertyOS.ListBuildings(ctx)
	if err != nil {
		log.Printf("CreateFyxtWorkOrder: PropertyOS list error: %v", err)
		return c.JSON(http.StatusServiceUnavailable, map[string]string{"error": "Could not reach PropertyOS to resolve property"})
	}
	var building *Building
	for i := range buildings {
		if buildings[i].ID == buildingOSID {
			building = &buildings[i]
			break
		}
	}
	if building == nil {
		return c.JSON(http.StatusNotFound, map[string]string{
			"error": fmt.Sprintf("Building ID %d not found in PropertyOS", buildingOSID),
		})
	}
	if building.FyxtPropertyID == nil || *building.FyxtPropertyID == "" {
		return c.JSON(http.StatusUnprocessableEntity, map[string]string{
			"error": fmt.Sprintf("Property %q is not linked to Fyxt", building.Name),
		})
	}

	title := req.Description
	if i := strings.IndexAny(title, "\n\r"); i >= 0 {
		title = title[:i]
	}
	title = strings.TrimSpace(title)
	if len(title) > 80 {
		title = title[:80]
	}
	if title == "" {
		title = "DukeCam inspection"
	}
	due := ""
	if req.TargetDate != nil && len(*req.TargetDate) >= 10 {
		if _, err := time.Parse("2006-01-02", (*req.TargetDate)[:10]); err == nil {
			due = (*req.TargetDate)[:10]
		}
	}

	jobID, err := a.fyxtApp.CreateJob(ctx, fyxtAppJob{
		PropertyID:  *building.FyxtPropertyID,
		Title:       title,
		Description: req.Description,
		Priority:    req.Priority,
		TargetDate:  due,
		Address:     building.Address,
		Location:    building.Name,
		InUnit:      insp.UnitID != nil && *insp.UnitID > 0,
	})
	if err != nil {
		log.Printf("CreateFyxtWorkOrder: app API error for inspection %d: %v", id, err)
		return c.JSON(http.StatusBadGateway, map[string]string{
			"error": "Failed to create work order: " + err.Error(),
		})
	}
	log.Printf("Fyxt work order #%d created from inspection %d via app API (%s)", jobID, id, building.Name)
	return c.JSON(http.StatusCreated, map[string]any{
		"job_id":   jobID,
		"fyxt_url": a.fyxtApp.jobURL(jobID),
		"message":  fmt.Sprintf("Work order #%d created in Fyxt", jobID),
	})
}
