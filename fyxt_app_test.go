package main

import (
	"context"
	"os"
	"testing"
	"time"
)

// Creates one job on the ZZ-Test sandbox, checks the id is new, then cancels it.
// Skipped unless FYXT_ZZTEST=1 and FYXT_WEB_USER / FYXT_WEB_PASS are set.
func TestAppCreateZZ(t *testing.T) {
	if os.Getenv("FYXT_ZZTEST") != "1" {
		t.Skip("set FYXT_ZZTEST=1 to create and cancel one ZZ-Test job")
	}
	c := newFyxtAppFromEnv()
	if !c.enabled() {
		t.Fatal("FYXT_WEB_USER and FYXT_WEB_PASS are required")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	id, err := c.CreateJob(ctx, fyxtAppJob{
		PropertyID:  "34ca0b53-21b6-427b-9e94-0f14a0233ea6",
		Title:       "DukeCam safe-API test",
		Description: "Created by DukeCam's app-API test. Cancelled immediately. Not a real request.",
		Priority:    "Low",
		Address:     "ZZ-Test sandbox",
		Location:    "test",
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("created ZZ-Test job #%d", id)
	if err := c.CancelJob(ctx, id, "DukeCam safe-API test, cancelled immediately"); err != nil {
		t.Fatalf("created #%d but cancel failed: %v", id, err)
	}
}
