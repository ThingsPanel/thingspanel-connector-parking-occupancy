// SPDX-License-Identifier: MIT
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	mqtt "github.com/eclipse/paho.mqtt.golang"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"
)

var atom = regexp.MustCompile(`^[A-Za-z0-9_.:-]{1,100}$`)
var commandLock sync.Mutex
var commandIDs = map[string]bool{}

func (h *handler) subscribeControl(c mqtt.Client, id string, cfg map[string]any) {
	number := value(cfg, "device_number")
	if cfg["enable_control"] != true || value(cfg, "management_contract") != "parking-management-v1" || !atom.MatchString(number) || h.info.ServiceIdentifier != "parking-occupancy" {
		return
	}
	prefix := "plugin/parking-occupancy/devices/command/" + number + "/"
	t := c.Subscribe(prefix+"+", 1, func(client mqtt.Client, m mqtt.Message) {
		mid := strings.TrimPrefix(m.Topic(), prefix)
		if !atom.MatchString(mid) {
			return
		}
		body := append([]byte(nil), m.Payload()...)
		retained := m.Retained()
		go func() {
			commandLock.Lock()
			defer commandLock.Unlock()
			var data map[string]any
			err := fmt.Errorf("retained or duplicate command rejected")
			key := id + "/" + mid
			if !retained && !commandIDs[key] && len(commandIDs) < 10000 && len(body) <= 4096 {
				commandIDs[key] = true
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				data, err = h.control(ctx, id, cfg, body)
				cancel()
			}
			result := 0
			message := "readback confirmed"
			if err != nil {
				result = 1
				message = err.Error()
			}
			ack, _ := json.Marshal(map[string]any{"result": result, "message": message, "ts": time.Now().Unix()})
			client.Publish("devices/command/response/"+mid, 1, false, ack).WaitTimeout(3 * time.Second)
			if err == nil {
				raw, _ := json.Marshal(data)
				client.Publish("devices/telemetry", 1, false, raw).WaitTimeout(3 * time.Second)
			}
		}()
	})
	t.WaitTimeout(5 * time.Second)
}

func (h *handler) control(ctx context.Context, id string, cfg map[string]any, body []byte) (map[string]any, error) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	if !sameConfig(h.bound[id], cfg) || cfg["enable_control"] != true || value(cfg, "management_contract") != "parking-management-v1" {
		return nil, fmt.Errorf("control disabled or stale binding")
	}
	var cmd struct {
		Method string `json:"method"`
		Params struct {
			ReservationID string `json:"reservation_id"`
			Spaces        int    `json:"spaces,omitempty"`
		} `json:"params"`
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if dec.Decode(&cmd) != nil || dec.Decode(new(any)) != io.EOF || !atom.MatchString(cmd.Params.ReservationID) {
		return nil, fmt.Errorf("invalid command parameters")
	}
	if cmd.Method != "reserve" && cmd.Method != "cancel_reservation" {
		return nil, fmt.Errorf("unsupported method")
	}
	if cmd.Method == "reserve" && (cmd.Params.Spaces < 1 || cmd.Params.Spaces > 1000) {
		return nil, fmt.Errorf("spaces must be 1..1000")
	}
	if cmd.Method == "cancel_reservation" && cmd.Params.Spaces != 0 {
		return nil, fmt.Errorf("cancel does not accept spaces")
	}
	facility := value(cfg, "facility_id")
	if !atom.MatchString(facility) {
		return nil, fmt.Errorf("invalid bound facility")
	}
	c, err := newServiceClient(cfg)
	if err != nil {
		return nil, fmt.Errorf("invalid configured source")
	}
	// Redirects are rejected so credentials and writes stay on the configured source.
	u, _ := url.Parse(c.baseURL)
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, fmt.Errorf("invalid configured control source")
	}
	c.http.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	path := "/v1/parking/management/facilities/" + url.PathEscape(facility) + "/reservations/" + cmd.Params.ReservationID
	payload, _ := json.Marshal(map[string]any{"spaces": cmd.Params.Spaces})
	method := http.MethodPut
	if cmd.Method == "cancel_reservation" {
		method = http.MethodDelete
		payload = nil
	}
	if err = c.management(ctx, method, path, payload, nil); err != nil {
		return nil, err
	}
	var state struct {
		Status string `json:"status"`
		Spaces int    `json:"spaces"`
	}
	if err = retryReadback(ctx, "reservation", func(attempt context.Context) error { return c.management(attempt, http.MethodGet, path, nil, &state) }); err != nil {
		return nil, fmt.Errorf("reservation readback unconfirmed: %w", err)
	}
	want := "active"
	if cmd.Method == "cancel_reservation" {
		want = "cancelled"
	}
	if state.Status != want || (want == "active" && state.Spaces != cmd.Params.Spaces) {
		return nil, fmt.Errorf("reservation readback mismatch")
	}
	var items []FacilitySnapshot
	err = retryReadback(ctx, "snapshot", func(attempt context.Context) error { var e error; items, e = c.snapshots(attempt); return e })
	if err != nil {
		return nil, fmt.Errorf("snapshot readback unconfirmed: %w", err)
	}
	for _, s := range items {
		if s.ID == facility {
			n, e := normalizeSnapshot(s, time.Now(), durationSeconds(cfg["stale_after_seconds"], 300))
			return n.Values, e
		}
	}
	return nil, fmt.Errorf("facility missing from independent readback")
}
func (c *serviceClient) management(ctx context.Context, method, path string, body []byte, out any) error {
	req, e := http.NewRequestWithContext(ctx, method, c.baseURL+path, bytes.NewReader(body))
	if e != nil {
		return e
	}
	req.Header.Set("Content-Type", "application/json")
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	resp, e := c.http.Do(req)
	if e != nil {
		return &readFailure{Category: "network"}
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return &readFailure{Category: "http", Status: resp.StatusCode}
	}
	if out != nil {
		if e := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(out); e != nil {
			return decodeFailure(e)
		}
	}
	return nil
}

// Only independent reads use this retry loop. Mutation requests never enter it.
type readFailure struct {
	Category string
	Status   int
}

func (e *readFailure) Error() string {
	return fmt.Sprintf("category=%s status=%d", e.Category, e.Status)
}
func decodeFailure(e error) error {
	if errors.Is(e, io.EOF) || errors.Is(e, io.ErrUnexpectedEOF) || errors.Is(e, context.DeadlineExceeded) {
		return &readFailure{Category: "network"}
	}
	return &readFailure{Category: "decode"}
}
func retryReadback(ctx context.Context, stage string, read func(context.Context) error) error {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	var last error
	for i := 0; i < 3; i++ {
		attempt, done := context.WithTimeout(ctx, 600*time.Millisecond)
		last = read(attempt)
		done()
		if last == nil {
			return nil
		}
		var failure *readFailure
		if !errors.As(last, &failure) {
			failure = &readFailure{Category: "read"}
		}
		slog.Warn("parking independent read failed", "stage", stage, "attempt", i+1, "category", failure.Category, "status", failure.Status)
		transient := failure.Category == "network" || (failure.Category == "http" && (failure.Status == 500 || failure.Status == 502 || failure.Status == 503 || failure.Status == 504))
		if !transient || i == 2 {
			return last
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("category=deadline status=0")
		case <-time.After(time.Duration(i+1) * 100 * time.Millisecond):
		}
	}
	return last
}
