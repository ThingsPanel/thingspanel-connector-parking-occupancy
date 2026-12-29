package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"
	sdk "github.com/thingspanel/device-connector-sdk-go"
)

// FacilitySnapshot is this connector's documented normalized interchange contract.
// It is not a claim about any vendor's API or APDS Observation fields.
type FacilitySnapshot struct {
	ID         string    `json:"id"`
	Name       string    `json:"name"`
	Reserved   *int      `json:"reserved,omitempty"`
	Capacity   *int      `json:"capacity,omitempty"`
	Occupied   *int      `json:"occupied,omitempty"`
	Available  *int      `json:"available,omitempty"`
	ObservedAt time.Time `json:"observed_at"`
	Status     string    `json:"status,omitempty"`
}

type normalizedSnapshot struct {
	DeviceNumber string
	FacilityID   string
	Name         string
	Values       map[string]any
}

type serviceClient struct {
	baseURL, token string
	http           *http.Client
}

func newServiceClient(cfg map[string]any) (*serviceClient, error) {
	base := strings.TrimRight(value(cfg, "base_url"), "/")
	u, err := url.Parse(base)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return nil, fmt.Errorf("base_url must be an absolute HTTP(S) URL")
	}
	return &serviceClient{baseURL: base, token: value(cfg, "api_key"), http: &http.Client{Timeout: 10 * time.Second}}, nil
}

func (c *serviceClient) snapshots(ctx context.Context) ([]FacilitySnapshot, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/v1/parking/snapshots", nil)
	if err != nil {
		return nil, err
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("snapshot source returned %s", resp.Status)
	}
	var out struct {
		Facilities []FacilitySnapshot `json:"facilities"`
	}
	dec := json.NewDecoder(resp.Body)
	if err := dec.Decode(&out); err != nil {
		return nil, fmt.Errorf("decode normalized parking snapshots: %w", err)
	}
	return out.Facilities, nil
}

func normalizeSnapshot(s FacilitySnapshot, now time.Time, staleAfter time.Duration) (normalizedSnapshot, error) {
	id := strings.TrimSpace(s.ID)
	if id == "" {
		return normalizedSnapshot{}, fmt.Errorf("facility id is required")
	}
	if s.ObservedAt.IsZero() {
		return normalizedSnapshot{}, fmt.Errorf("facility %q observed_at is required", id)
	}
	if s.Capacity != nil && *s.Capacity < 0 {
		return normalizedSnapshot{}, fmt.Errorf("facility %q capacity cannot be negative", id)
	}
	if s.Occupied != nil && *s.Occupied < 0 {
		return normalizedSnapshot{}, fmt.Errorf("facility %q occupied cannot be negative", id)
	}
	if s.Available != nil && *s.Available < 0 {
		return normalizedSnapshot{}, fmt.Errorf("facility %q available cannot be negative", id)
	}
	v := map[string]any{"observed_at": s.ObservedAt.UTC().Format(time.RFC3339Nano), "snapshot_stale": now.Sub(s.ObservedAt) > staleAfter, "snapshot_age_seconds": int64(now.Sub(s.ObservedAt).Seconds())}
	anomalies := []string{}
	reserved := 0
	if s.Reserved != nil {
		reserved = *s.Reserved
		if reserved < 0 {
			return normalizedSnapshot{}, fmt.Errorf("reserved cannot be negative")
		}
		v["reserved"] = reserved
	}
	if s.ObservedAt.After(now.Add(time.Minute)) {
		anomalies = append(anomalies, "observed_at_in_future")
	}
	if s.Capacity != nil {
		v["capacity"] = *s.Capacity
	}
	if s.Occupied != nil {
		v["occupied"] = *s.Occupied
	}
	if s.Capacity != nil && s.Occupied != nil {
		if *s.Occupied+reserved > *s.Capacity {
			anomalies = append(anomalies, "occupied_exceeds_capacity")
		} else {
			v["available"] = *s.Capacity - *s.Occupied - reserved
		}
	}
	if s.Available != nil {
		if s.Capacity != nil && s.Occupied != nil && *s.Available != *s.Capacity-*s.Occupied-reserved {
			anomalies = append(anomalies, "available_mismatch")
		}
		if s.Capacity == nil || s.Occupied == nil {
			v["available"] = *s.Available
		}
	}
	status := strings.TrimSpace(s.Status)
	if status != "" {
		v["source_status"] = status
	}
	if len(anomalies) > 0 {
		v["anomaly"] = true
		v["anomaly_codes"] = anomalies
	} else {
		v["anomaly"] = false
		v["anomaly_codes"] = []string{}
	}
	name := strings.TrimSpace(s.Name)
	if name == "" {
		name = id
	}
	return normalizedSnapshot{FacilityID: id, DeviceNumber: deviceNumber(id), Name: name, Values: v}, nil
}

func normalizeSnapshots(items []FacilitySnapshot, now time.Time, staleAfter time.Duration) ([]normalizedSnapshot, error) {
	out := make([]normalizedSnapshot, 0, len(items))
	seen := map[string]bool{}
	for _, item := range items {
		n, err := normalizeSnapshot(item, now, staleAfter)
		if err != nil {
			return nil, err
		}
		if seen[n.DeviceNumber] {
			return nil, fmt.Errorf("duplicate facility id %q", item.ID)
		}
		seen[n.DeviceNumber] = true
		out = append(out, n)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].DeviceNumber < out[j].DeviceNumber })
	return out, nil
}

type handler struct {
	info      sdk.ConnectorInfo
	mu        sync.RWMutex
	bound     map[string]map[string]any
	tokens    map[string]string
	clients   map[string]mqtt.Client
	reconcile chan struct{}
}

func newHandler(info sdk.ConnectorInfo) *handler {
	return &handler{info: info, bound: map[string]map[string]any{}, tokens: map[string]string{}, clients: map[string]mqtt.Client{}, reconcile: make(chan struct{}, 1)}
}
func (h *handler) FormConfig(context.Context) (sdk.FormConfig, error) {
	return sdk.FormConfig{Schema: map[string]any{"type": "object", "title": "停车快照数据源", "properties": map[string]any{
		"enable_control":      map[string]any{"type": "boolean", "title": "允许预留和取消", "default": false},
		"management_contract": map[string]any{"type": "string", "title": "管理契约", "enum": []string{"parking-management-v1"}},
		"base_url":            map[string]any{"type": "string", "title": "标准化快照服务地址", "description": "提供 GET /v1/parking/snapshots 的数据源地址"},
		"api_key":             map[string]any{"type": "string", "title": "API 密钥（可选）", "inputType": "password"},
		"stale_after_seconds": map[string]any{"type": "integer", "title": "快照过期阈值（秒）", "default": 300, "minimum": 1},
	}, "required": []string{"base_url"}, "x-order": []string{"base_url", "api_key", "stale_after_seconds", "management_contract", "enable_control"}}}, nil
}
func (h *handler) FormConfigFor(ctx context.Context, req sdk.FormConfigRequest) (sdk.FormConfig, error) {
	if req.FormType == "CFG" {
		return sdk.FormConfig{Schema: map[string]any{"type": "object", "title": "停车场绑定", "properties": map[string]any{"facility_id": map[string]any{"type": "string", "title": "停车场标识"}}, "required": []string{"facility_id"}}}, nil
	}
	return h.FormConfig(ctx)
}
func (h *handler) RawFormDataFor(_ context.Context, req sdk.FormConfigRequest) (any, bool, error) {
	if req.FormType == "VCRT" {
		return map[string]any{}, true, nil
	}
	return nil, false, nil
}
func (h *handler) ListDevices(ctx context.Context, req sdk.DeviceListRequest) (sdk.DeviceListResponse, error) {
	var cfg map[string]any
	if err := json.Unmarshal([]byte(req.Voucher), &cfg); err != nil {
		return sdk.DeviceListResponse{}, fmt.Errorf("invalid access-point config: %w", err)
	}
	client, err := newServiceClient(cfg)
	if err != nil {
		return sdk.DeviceListResponse{}, err
	}
	items, err := client.snapshots(ctx)
	if err != nil {
		return sdk.DeviceListResponse{}, err
	}
	threshold := durationSeconds(cfg["stale_after_seconds"], 300)
	normalized, err := normalizeSnapshots(items, time.Now(), threshold)
	if err != nil {
		return sdk.DeviceListResponse{}, err
	}
	list := make([]sdk.DiscoveredDevice, 0, len(normalized))
	for _, s := range normalized {
		list = append(list, sdk.DiscoveredDevice{DeviceName: s.Name, DeviceNumber: s.DeviceNumber, Description: "停车场占用与余位快照（只读）", ProtocolConfig: marshal(map[string]any{"facility_id": s.FacilityID}), AdditionalInfo: marshal(s.Values)})
	}
	page, size := req.Page, req.PageSize
	if page < 1 {
		page = 1
	}
	if size < 1 {
		size = 20
	}
	start := (page - 1) * size
	if start > len(list) {
		start = len(list)
	}
	end := start + size
	if end > len(list) {
		end = len(list)
	}
	return sdk.DeviceListResponse{Total: len(list), List: list[start:end]}, nil
}
func (h *handler) OnDeviceAdd(_ context.Context, r sdk.DeviceAddRequest) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.tokens[r.DeviceID] != r.AccessToken {
		if c := h.clients[r.DeviceID]; c != nil {
			c.Disconnect(250)
		}
		delete(h.clients, r.DeviceID)
	}
	h.bound[r.DeviceID] = clone(r.DeviceConfig)
	h.tokens[r.DeviceID] = r.AccessToken
	return nil
}
func (h *handler) OnConfigUpdate(_ context.Context, r sdk.ConfigUpdateRequest) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if c := h.clients[r.DeviceID]; c != nil {
		c.Disconnect(100)
		delete(h.clients, r.DeviceID)
	}
	h.bound[r.DeviceID] = clone(r.DeviceConfig)
	return nil
}
func (h *handler) OnDeviceDelete(_ context.Context, r sdk.DeviceDeleteRequest) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.bound, r.DeviceID)
	delete(h.tokens, r.DeviceID)
	if c := h.clients[r.DeviceID]; c != nil {
		c.Disconnect(250)
	}
	delete(h.clients, r.DeviceID)
	return nil
}
func (h *handler) OnEvent(context.Context, sdk.EventNotification) error {
	select {
	case h.reconcile <- struct{}{}:
	default:
	}
	return nil
}
func (h *handler) snapshot() (map[string]map[string]any, map[string]string) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	c := map[string]map[string]any{}
	t := map[string]string{}
	for id, v := range h.bound {
		c[id] = clone(v)
		t[id] = h.tokens[id]
	}
	return c, t
}
func (h *handler) runTelemetry(ctx context.Context) {
	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			h.mu.Lock()
			for _, c := range h.clients {
				c.Disconnect(250)
			}
			h.mu.Unlock()
			return
		case <-ticker.C:
			h.publishTelemetry(ctx)
		}
	}
}
func (h *handler) publishTelemetry(ctx context.Context) {
	if h.info.MQTTBroker == "" {
		return
	}
	configs, tokens := h.snapshot()
	groups := map[string][]string{}
	for id, cfg := range configs {
		key := value(cfg, "base_url") + "\x00" + value(cfg, "api_key")
		groups[key] = append(groups[key], id)
	}
	for _, ids := range groups {
		if len(ids) == 0 {
			continue
		}
		cfg := configs[ids[0]]
		client, err := newServiceClient(cfg)
		if err != nil {
			continue
		}
		items, err := client.snapshots(ctx)
		if err != nil {
			slog.Warn("parking snapshot read failed", "error", err)
			continue
		}
		threshold := durationSeconds(cfg["stale_after_seconds"], 300)
		snaps, err := normalizeSnapshots(items, time.Now(), threshold)
		if err != nil {
			slog.Warn("parking snapshot validation failed", "error", err)
			continue
		}
		byNum := map[string]normalizedSnapshot{}
		for _, s := range snaps {
			byNum[s.DeviceNumber] = s
		}
		for _, id := range ids {
			deviceCfg := configs[id]
			facilityID := value(deviceCfg, "facility_id")
			s, ok := boundSnapshot(byNum, facilityID, value(deviceCfg, "device_number"))
			if !ok {
				slog.Warn("bound parking facility missing from snapshot", "device_id", id, "facility_id", facilityID)
				continue
			}
			m := h.mqttClient(id, tokens[id])
			if m == nil {
				slog.Warn("parking telemetry MQTT connection unavailable", "device_id", id)
				continue
			}
			{
				p, e := json.Marshal(s.Values)
				if e != nil {
					continue
				}
				t := m.Publish("devices/telemetry", 0, false, p)
				if !t.WaitTimeout(5 * time.Second) {
					slog.Warn("parking telemetry publish timed out", "device_id", id)
					continue
				}
				if t.Error() != nil {
					slog.Warn("parking telemetry publish failed", "device_id", id, "error", t.Error())
					continue
				}
				st := m.Publish("devices/status/"+id, 0, false, []byte("1"))
				if !st.WaitTimeout(5*time.Second) || st.Error() != nil {
					slog.Warn("parking status publish failed", "device_id", id, "error", st.Error())
				}
			}
		}
	}
}
func (h *handler) mqttClient(deviceID, token string) mqtt.Client {
	h.mu.Lock()
	defer h.mu.Unlock()
	if token == "" || h.tokens[deviceID] != token {
		return nil
	}
	if c := h.clients[deviceID]; c != nil && c.IsConnected() {
		return c
	}
	if c := h.clients[deviceID]; c != nil {
		c.Disconnect(250)
		delete(h.clients, deviceID)
	}
	opts := mqtt.NewClientOptions().AddBroker(h.info.MQTTBroker).SetClientID("park-" + deviceID).SetUsername(token).SetConnectTimeout(5 * time.Second).SetAutoReconnect(false)
	c := mqtt.NewClient(opts)
	t := c.Connect()
	if !t.WaitTimeout(6*time.Second) || t.Error() != nil {
		return nil
	}
	h.clients[deviceID] = c
	cfg := clone(h.bound[deviceID])
	go h.subscribeControl(c, deviceID, cfg)
	return c
}
func value(m map[string]any, k string) string {
	if m == nil {
		return ""
	}
	s, _ := m[k].(string)
	return strings.TrimSpace(s)
}
func marshal(v any) string { b, _ := json.Marshal(v); return string(b) }
func clone(m map[string]any) map[string]any {
	o := map[string]any{}
	for k, v := range m {
		o[k] = v
	}
	return o
}
func deviceNumber(id string) string {
	s := strings.ToLower(strings.TrimSpace(id))
	s = strings.NewReplacer("_", "-", " ", "-").Replace(s)
	if len(s) > 40 {
		s = s[:40]
	}
	return "park-" + strings.Trim(s, "-")
}
func durationSeconds(v any, fallback int) time.Duration {
	if n, ok := v.(float64); ok && n > 0 {
		return time.Duration(n) * time.Second
	}
	if n, ok := v.(int); ok && n > 0 {
		return time.Duration(n) * time.Second
	}
	return time.Duration(fallback) * time.Second
}

// boundSnapshot resolves the source facility independently of the platform-assigned device number.
func boundSnapshot(byNumber map[string]normalizedSnapshot, facilityID, platformDeviceNumber string) (normalizedSnapshot, bool) {
	if strings.TrimSpace(facilityID) != "" {
		snapshot, ok := byNumber[deviceNumber(facilityID)]
		return snapshot, ok
	}
	if strings.TrimSpace(platformDeviceNumber) != "" {
		snapshot, ok := byNumber[platformDeviceNumber]
		return snapshot, ok
	}
	return normalizedSnapshot{}, false
}
