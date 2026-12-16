package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/labstack/echo/v4"
)

// workOrderLocks serialises identical work-order requests (same inspection and
// content), so a double-click can't create two FYXT jobs.
var workOrderLocks sync.Map // key → *sync.Mutex

const workOrderDedupeWindow = 15 * time.Minute

// createWorkOrderRequest is the JSON body for the work order creation endpoint.
type createWorkOrderRequest struct {
	Description string  `json:"description"`
	Priority    string  `json:"priority"`
	TargetDate  *string `json:"target_date,omitempty"`
}

// POST /api/inspections/:id/work-order — staff only.
// Creates a work order through FYXT's app API. The open API is not used:
// POST /v1/job there overwrites an existing job and reports success.
// The same request repeated within 15 minutes (a double-submit, or a retry after
// a slow response) returns the job the first one created.
func (a *App) CreateFyxtWorkOrderHandler(c echo.Context) error {
	// One deadline for the whole chain (PropertyOS lookup + up to four FYXT
	// calls), well inside Cloudflare's 100 s origin timeout.
	ctx, cancel := context.WithTimeout(c.Request().Context(), 60*time.Second)
	defer cancel()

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
	if len(req.Description) > 4000 {
		return c.JSON(http.StatusBadRequest, map[string]string{"error": "description is too long (max 4000 characters)"})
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

	target := ""
	if req.TargetDate != nil {
		target = *req.TargetDate
	}
	sum := sha256.Sum256([]byte(fmt.Sprintf("%d\x00%s\x00%s\x00%s", id, req.Description, req.Priority, target)))
	reqHash := hex.EncodeToString(sum[:])
	muAny, _ := workOrderLocks.LoadOrStore(reqHash, &sync.Mutex{})
	mu := muAny.(*sync.Mutex)
	mu.Lock()
	defer mu.Unlock()
	if prev, err := a.db.FindRecentWorkOrder(ctx, id, reqHash, workOrderDedupeWindow); err == nil {
		return c.JSON(http.StatusOK, map[string]any{
			"job_id":   prev.FyxtJobID,
			"fyxt_url": prev.FyxtURL,
			"existing": true,
			"message":  fmt.Sprintf("Work order #%d was already created for this request", prev.FyxtJobID),
		})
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
		if jobID > 0 {
			// FYXT made the job but something after it failed (the head-id
			// tripwire, for instance). Record it so a retry doesn't make another.
			_ = a.db.InsertWorkOrder(context.Background(), id, reqHash, int64(jobID), a.fyxtApp.jobURL(jobID), staffEmail(c))
		}
		return c.JSON(http.StatusBadGateway, map[string]string{
			"error": "Failed to create the work order in Fyxt. Check Fyxt before retrying.",
		})
	}
	url := a.fyxtApp.jobURL(jobID)
	// Record with a fresh context: the job exists even if the client gave up.
	if err := a.db.InsertWorkOrder(context.Background(), id, reqHash, int64(jobID), url, staffEmail(c)); err != nil {
		log.Printf("CreateFyxtWorkOrder: recording job #%d: %v", jobID, err)
	}
	auditLog(c, "work_order.create", map[string]interface{}{"job": jobID, "inspection": id, "building": building.Name, "priority": req.Priority})
	return c.JSON(http.StatusCreated, map[string]any{
		"job_id":   jobID,
		"fyxt_url": url,
		"message":  fmt.Sprintf("Work order #%d created in Fyxt", jobID),
	})
}
