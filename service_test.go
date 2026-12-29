package main

import (
	"context"
	sdk "github.com/thingspanel/device-connector-sdk-go"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func ptr(v int) *int { return &v }
func TestNormalizeSnapshotDerivesAndChecksAvailability(t *testing.T) {
	now := time.Date(2026, 12, 29, 8, 0, 0, 0, time.UTC)
	s, err := normalizeSnapshot(FacilitySnapshot{ID: "lot_a", Name: "A lot", Capacity: ptr(100), Occupied: ptr(72), Available: ptr(29), ObservedAt: now.Add(-time.Minute)}, now, 5*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if s.DeviceNumber != "park-lot-a" || s.Values["available"] != 28 || s.Values["anomaly"] != true || s.Values["snapshot_stale"] != false {
		t.Fatalf("unexpected normalized snapshot: %#v", s)
	}
	codes, ok := s.Values["anomaly_codes"].([]string)
	if !ok || len(codes) != 1 || codes[0] != "available_mismatch" {
		t.Fatalf("unexpected anomalies: %#v", s.Values["anomaly_codes"])
	}
}
func TestNormalizeSnapshotMarksStaleAndOutOfRange(t *testing.T) {
	now := time.Now().UTC()
	s, err := normalizeSnapshot(FacilitySnapshot{ID: "lot", Capacity: ptr(10), Occupied: ptr(12), ObservedAt: now.Add(-10 * time.Minute)}, now, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if s.Values["snapshot_stale"] != true || s.Values["anomaly"] != true {
		t.Fatalf("expected stale and anomaly flags: %#v", s.Values)
	}
	if _, ok := s.Values["available"]; ok {
		t.Fatal("must not emit negative derived availability")
	}
}
func TestNormalizeSnapshotsRejectsDuplicateAndNegativeCounts(t *testing.T) {
	now := time.Now()
	base := FacilitySnapshot{ID: "same", Capacity: ptr(1), Occupied: ptr(0), ObservedAt: now}
	if _, err := normalizeSnapshots([]FacilitySnapshot{base, base}, now, time.Minute); err == nil {
		t.Fatal("expected duplicate ID error")
	}
	base.Occupied = ptr(-1)
	if _, err := normalizeSnapshot(base, now, time.Minute); err == nil {
		t.Fatal("expected negative count error")
	}
}
func TestServiceClientReadsDocumentedNormalizedEndpoint(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || r.URL.Path != "/v1/parking/snapshots" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		if r.Header.Get("Authorization") != "Bearer test-key" {
			t.Errorf("missing auth header")
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"facilities":[{"id":"north","name":"North","capacity":20,"occupied":7,"available":13,"observed_at":"2026-12-29T08:00:00Z"}]}`))
	}))
	defer server.Close()
	c, err := newServiceClient(map[string]any{"base_url": server.URL, "api_key": "test-key"})
	if err != nil {
		t.Fatal(err)
	}
	items, err := c.snapshots(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 || items[0].ID != "north" || *items[0].Occupied != 7 {
		t.Fatalf("unexpected snapshot data: %#v", items)
	}
}

func TestNormalizeSnapshotMarksFutureTimestamp(t *testing.T) {
	now := time.Now().UTC()
	s, err := normalizeSnapshot(FacilitySnapshot{ID: "lot", ObservedAt: now.Add(2 * time.Minute)}, now, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	codes, ok := s.Values["anomaly_codes"].([]string)
	if !ok || len(codes) != 1 || codes[0] != "observed_at_in_future" {
		t.Fatalf("unexpected future timestamp result: %#v", s.Values)
	}
}

func TestBoundSnapshotUsesFacilityIDWhenPlatformAssignsInternalNumber(t *testing.T) {
	want := normalizedSnapshot{DeviceNumber: "park-north-lot", Values: map[string]any{"occupied": 31}}
	got, ok := boundSnapshot(map[string]normalizedSnapshot{"park-north-lot": want}, "north-lot", "tp-device-82941")
	if !ok || got.Values["occupied"] != 31 {
		t.Fatalf("facility mapping failed for platform-internal number: %#v, %v", got, ok)
	}
}

func TestControlDeniedWithoutExplicitAuthorization(t *testing.T) {
	h := newHandler(sdk.ConnectorInfo{})
	cfg := map[string]any{"facility_id": "north", "management_contract": "parking-management-v1"}
	h.bound["device"] = cfg
	if _, err := h.control(context.Background(), "device", cfg, []byte(`{"method":"reserve","params":{"reservation_id":"r1","spaces":1}}`)); err == nil {
		t.Fatal("control must default off")
	}
	cfg["enable_control"] = true
	if _, err := h.control(context.Background(), "missing", cfg, []byte(`{"method":"reserve","params":{"reservation_id":"r1","spaces":1}}`)); err == nil {
		t.Fatal("unbound device must be denied")
	}
}
func TestReservedSnapshotAvailability(t *testing.T) {
	now := time.Now()
	s, err := normalizeSnapshot(FacilitySnapshot{ID: "north", Capacity: ptr(80), Occupied: ptr(31), Reserved: ptr(3), Available: ptr(46), ObservedAt: now}, now, time.Minute)
	if err != nil || s.Values["available"] != 46 || s.Values["reserved"] != 3 || s.Values["anomaly"] != false {
		t.Fatalf("unexpected reserved snapshot: %#v %v", s, err)
	}
}

func TestManagementRequiresIndependentReadback(t *testing.T) {
	writes := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut {
			writes++
			w.WriteHeader(200)
			return
		}
		// A write accepted upstream with no queryable state must never report success.
		w.WriteHeader(503)
	}))
	defer server.Close()
	h := newHandler(sdk.ConnectorInfo{})
	cfg := map[string]any{"facility_id": "north", "base_url": server.URL, "enable_control": true, "management_contract": "parking-management-v1"}
	h.bound["device"] = cfg
	_, err := h.control(context.Background(), "device", cfg, []byte(`{"method":"reserve","params":{"reservation_id":"r1","spaces":1}}`))
	if err == nil || writes != 1 {
		t.Fatalf("unconfirmed write must fail: writes=%d err=%v", writes, err)
	}
}
