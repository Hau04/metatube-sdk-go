package javdb

import (
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"time"
)

// deviceCredentials are the server-issued keys for one registered device.
// They are not secrets in the account sense - any client may register a
// device - but they are kept private to this process so requests stay
// attributable to a single registration.
type deviceCredentials struct {
	DeviceID     string `json:"device_id"`
	DeviceSecret string `json:"device_secret"`
}

var (
	deviceMu    sync.Mutex
	deviceCreds *deviceCredentials
)

// getDeviceCredentials returns the process-wide device credentials,
// registering a new device on first use (or after invalidation). The lock
// is held across registration so concurrent first requests share one
// registration instead of racing to create several devices.
func getDeviceCredentials() (*deviceCredentials, error) {
	deviceMu.Lock()
	defer deviceMu.Unlock()
	if deviceCreds != nil {
		return deviceCreds, nil
	}
	creds, err := registerDevice()
	if err != nil {
		return nil, err
	}
	deviceCreds = creds
	return deviceCreds, nil
}

// invalidateDevice drops the stored credentials so the next request
// registers a fresh device. The API signals this with the DeviceExpired
// action when a registration is judged stale.
func invalidateDevice() {
	deviceMu.Lock()
	deviceCreds = nil
	deviceMu.Unlock()
}

// registerDevice performs the anonymous one-shot registration:
// POST /api/v2/devices, signed with the public app key. The response
// envelope carries data.device_id / data.device_secret.
func registerDevice() (*deviceCredentials, error) {
	const path = "/api/v2/devices"
	ts := time.Now().Unix()
	nonce, err := randomNonce()
	if err != nil {
		return nil, fmt.Errorf("javdb: generate registration nonce: %w", err)
	}
	req, err := http.NewRequest(http.MethodPost, apiHost+path, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set(headerTS, fmt.Sprintf("%d", ts))
	req.Header.Set(headerNonce, nonce)
	req.Header.Set(headerSign, signRequest(appKeyID, appKey, http.MethodPost, path, "", nil, ts, nonce))
	req.Header.Set(headerKey, appKeyID)
	req.Header.Set("accept", "application/json")
	req.Header.Set("accept-language", appAcceptLanguage)
	req.Header.Set("user-agent", appUserAgent)

	client := &http.Client{Timeout: 30 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("javdb: device registration request: %w", err)
	}
	defer resp.Body.Close()

	var env struct {
		Success apiSuccess `json:"success"`
		Action  string     `json:"action"`
		Message string     `json:"message"`
		Data    *struct {
			DeviceID     string `json:"device_id"`
			DeviceSecret string `json:"device_secret"`
		} `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&env); err != nil {
		return nil, fmt.Errorf("javdb: decode device registration: %w", err)
	}
	if !bool(env.Success) || env.Data == nil {
		if env.Action != "" {
			return nil, fmt.Errorf("javdb: device registration failed: %s (%s)", env.Message, env.Action)
		}
		return nil, fmt.Errorf("javdb: device registration failed (HTTP %d)", resp.StatusCode)
	}
	if env.Data.DeviceID == "" || env.Data.DeviceSecret == "" {
		return nil, fmt.Errorf("javdb: device registration returned incomplete credentials")
	}
	return &deviceCredentials{DeviceID: env.Data.DeviceID, DeviceSecret: env.Data.DeviceSecret}, nil
}
