package main

import (
	"context"
	"encoding/json"
	sdk "github.com/thingspanel/device-connector-sdk-go"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestReadbackRetryDoesNotRepeatMutation(t *testing.T) {
	for _, method := range []string{"reserve", "cancel_reservation"} {
		for _, scenario := range []struct {
			name      string
			status    int
			failures  int
			wantReads int
			success   bool
			network   bool
			mismatch  bool
		}{
			{name: "transient", status: 503, failures: 1, wantReads: 2, success: true},
			{name: "permanent", status: 503, failures: 100, wantReads: 3},
			{name: "permission", status: 403, failures: 100, wantReads: 1},
			{name: "notfound", status: 404, failures: 100, wantReads: 1},
			{name: "network", failures: 1, wantReads: 2, success: true, network: true},
			{name: "mismatch", wantReads: 1, mismatch: true},
		} {
			t.Run(method+"/"+scenario.name, func(t *testing.T) {
				writes, reads, snapshotReads := 0, 0, 0
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.Method == http.MethodPut || r.Method == http.MethodDelete {
						writes++
						w.WriteHeader(200)
						return
					}
					if r.URL.Path == "/v1/parking/snapshots" {
						snapshotReads++
						if snapshotReads == 1 {
							w.WriteHeader(502)
							return
						}
						json.NewEncoder(w).Encode(map[string]any{"facilities": []map[string]any{{"id": "north", "capacity": 10, "occupied": 3, "reserved": 1, "observed_at": time.Now().UTC()}}})
						return
					}
					reads++
					if reads <= scenario.failures {
						if scenario.network {
							conn, _, _ := w.(http.Hijacker).Hijack()
							conn.Close()
							return
						}
						w.WriteHeader(scenario.status)
						return
					}
					status := "active"
					if method == "cancel_reservation" {
						status = "cancelled"
					}
					if scenario.mismatch {
						status = "unknown"
					}
					json.NewEncoder(w).Encode(map[string]any{"status": status, "spaces": 1})
				}))
				defer server.Close()
				h := newHandler(sdk.ConnectorInfo{})
				cfg := map[string]any{"base_url": server.URL, "facility_id": "north", "enable_control": true, "management_contract": "parking-management-v1"}
				h.bound["device"] = cfg
				params := map[string]any{"reservation_id": "r1"}
				if method == "reserve" {
					params["spaces"] = 1
				}
				body, _ := json.Marshal(map[string]any{"method": method, "params": params})
				_, err := h.control(context.Background(), "device", cfg, body)
				if (err == nil) != scenario.success || writes != 1 || reads != scenario.wantReads {
					t.Fatalf("success=%v err=%v writes=%d reads=%d", scenario.success, err, writes, reads)
				}
				if scenario.success && snapshotReads != 2 {
					t.Fatalf("snapshot retry missing: reads=%d", snapshotReads)
				}
				if !scenario.success && snapshotReads != 0 {
					t.Fatal("failed reservation read must stop before snapshot")
				}
			})
		}
	}
}
func TestReadbackBudget(t *testing.T) {
	started := time.Now()
	attempts := 0
	err := retryReadback(context.Background(), "reservation", func(ctx context.Context) error { attempts++; <-ctx.Done(); return &readFailure{Category: "network"} })
	if err == nil || attempts > 3 || time.Since(started) > 2500*time.Millisecond {
		t.Fatalf("unbounded retries: attempts=%d time=%s err=%v", attempts, time.Since(started), err)
	}
}
