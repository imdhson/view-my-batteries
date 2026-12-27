package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"
)

func setupTestServer(t *testing.T) (*httptest.Server, *Store, *ipLimiter) {
	t.Helper()
	sub, err := fs.Sub(staticFiles, "static")
	if err != nil {
		t.Fatalf("failed to open embedded static fs: %v", err)
	}
	store := newStore()
	limiter := newIPLimiter()
	ts := httptest.NewServer(newHandler(store, limiter, sub))
	t.Cleanup(ts.Close)
	return ts, store, limiter
}

func postJSON(t *testing.T, url, origin string, body any) *http.Response {
	t.Helper()
	b, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("marshal error: %v", err)
	}
	req, err := http.NewRequest(http.MethodPost, url, bytes.NewReader(b))
	if err != nil {
		t.Fatalf("new request error: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if origin != "" {
		req.Header.Set("Origin", origin)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("post error: %v", err)
	}
	return resp
}

func readNextSSEData(t *testing.T, reader *bufio.Reader) roomSnapshot {
	t.Helper()
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			t.Fatalf("failed reading SSE line: %v", err)
		}
		if strings.HasPrefix(line, "data: ") {
			var snap roomSnapshot
			raw := strings.TrimPrefix(line, "data: ")
			if err := json.Unmarshal([]byte(raw), &snap); err != nil {
				t.Fatalf("failed unmarshaling SSE payload %q: %v", raw, err)
			}
			return snap
		}
	}
}

func TestBroadcastNoDeadlock(t *testing.T) {
	ts, _, _ := setupTestServer(t)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/api/stream?roomId=deadlock-test&deviceId=dev-sub", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("failed opening SSE stream: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on stream, got %d", resp.StatusCode)
	}

	reader := bufio.NewReader(resp.Body)
	initial := readNextSSEData(t, reader)
	if len(initial.Devices) != 0 {
		t.Fatalf("expected empty room initially, got %d devices", len(initial.Devices))
	}

	// Send concurrent updates while subscriber is active.
	var wg sync.WaitGroup
	level := 0.75
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			r := postJSON(t, ts.URL+"/api/battery", ts.URL, map[string]any{
				"roomId":      "deadlock-test",
				"deviceId":    "dev-" + string(rune('a'+idx)),
				"deviceToken": "token_0123456789abcdef_" + string(rune('a'+idx)),
				"name":        "Device",
				"supported":   true,
				"level":       level,
				"info":        map[string]string{"os": "Windows", "browser": "Chrome 130"},
			})
			defer r.Body.Close()
			if r.StatusCode != http.StatusOK {
				t.Errorf("concurrent update %d failed with status %d", idx, r.StatusCode)
			}
		}(i)
	}
	wg.Wait()

	// Confirm we receive updated snapshot containing devices without hanging.
	deadline := time.After(3 * time.Second)
	for {
		done := make(chan roomSnapshot, 1)
		go func() {
			done <- readNextSSEData(t, reader)
		}()
		select {
		case snap := <-done:
			if len(snap.Devices) > 0 {
				return
			}
		case <-deadline:
			t.Fatal("timed out waiting for SSE broadcast")
		}
	}
}

func TestDeviceOwnershipTokenAndPublicID(t *testing.T) {
	ts, _, _ := setupTestServer(t)

	rawDeviceID := "secret-raw-device-id-123"
	validTok := "valid_secret_token_1234567890"
	wrongTok := "wrong_secret_token_0987654321"
	level := 0.64

	// Register device.
	resp := postJSON(t, ts.URL+"/api/battery", ts.URL, map[string]any{
		"roomId":      "auth-room",
		"deviceId":    rawDeviceID,
		"deviceToken": validTok,
		"name":        "My Laptop",
		"supported":   true,
		"level":       level,
		"info":        map[string]string{"os": "macOS", "browser": "Chrome 130", "deviceType": "desktop"},
	})
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on register, got %d", resp.StatusCode)
	}
	var regResp struct {
		OK       bool   `json:"ok"`
		PublicID string `json:"publicId"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&regResp); err != nil {
		t.Fatalf("decode error: %v", err)
	}
	if !regResp.OK || regResp.PublicID == "" {
		t.Fatalf("unexpected register response: %+v", regResp)
	}
	if regResp.PublicID == rawDeviceID {
		t.Fatalf("publicId must not equal raw deviceId")
	}

	// Open SSE stream and verify raw deviceId / token are not leaked.
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	sreq, _ := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/api/stream?roomId=auth-room", nil)
	sresp, err := http.DefaultClient.Do(sreq)
	if err != nil {
		t.Fatal(err)
	}
	defer sresp.Body.Close()

	line, err := bufio.NewReader(sresp.Body).ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(line, rawDeviceID) {
		t.Fatalf("SSE payload leaked raw deviceId: %s", line)
	}
	if strings.Contains(line, validTok) {
		t.Fatalf("SSE payload leaked deviceToken: %s", line)
	}
	if !strings.Contains(line, regResp.PublicID) {
		t.Fatalf("SSE payload missing publicId %s: %s", regResp.PublicID, line)
	}

	// Spoofed update with wrong token must be forbidden.
	badUpdate := postJSON(t, ts.URL+"/api/battery", ts.URL, map[string]any{
		"roomId":      "auth-room",
		"deviceId":    rawDeviceID,
		"deviceToken": wrongTok,
		"name":        "Hacked",
		"supported":   true,
		"level":       0.01,
	})
	badUpdate.Body.Close()
	if badUpdate.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 on wrong token update, got %d", badUpdate.StatusCode)
	}

	// Spoofed leave with wrong token must be forbidden.
	badLeave := postJSON(t, ts.URL+"/api/leave", ts.URL, map[string]any{
		"roomId":      "auth-room",
		"deviceId":    rawDeviceID,
		"deviceToken": wrongTok,
	})
	badLeave.Body.Close()
	if badLeave.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 on wrong token leave, got %d", badLeave.StatusCode)
	}

	// Valid token update & leave must succeed.
	goodUpdate := postJSON(t, ts.URL+"/api/battery", ts.URL, map[string]any{
		"roomId":      "auth-room",
		"deviceId":    rawDeviceID,
		"deviceToken": validTok,
		"name":        "Renamed Laptop",
		"supported":   true,
		"level":       0.80,
	})
	goodUpdate.Body.Close()
	if goodUpdate.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on valid token update, got %d", goodUpdate.StatusCode)
	}

	goodLeave := postJSON(t, ts.URL+"/api/leave", ts.URL, map[string]any{
		"roomId":      "auth-room",
		"deviceId":    rawDeviceID,
		"deviceToken": validTok,
	})
	goodLeave.Body.Close()
	if goodLeave.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on valid token leave, got %d", goodLeave.StatusCode)
	}
}

func TestInputValidationAndUTF8Clip(t *testing.T) {
	ts, store, _ := setupTestServer(t)
	tok := "valid_token_abcdef0123456789"

	// Invalid battery level > 1
	r := postJSON(t, ts.URL+"/api/battery", ts.URL, map[string]any{
		"roomId": "val-room", "deviceId": "dev1", "deviceToken": tok, "level": 1.5,
	})
	r.Body.Close()
	if r.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for level 1.5, got %d", r.StatusCode)
	}

	// Invalid battery level < 0
	r = postJSON(t, ts.URL+"/api/battery", ts.URL, map[string]any{
		"roomId": "val-room", "deviceId": "dev1", "deviceToken": tok, "level": -0.1,
	})
	r.Body.Close()
	if r.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for level -0.1, got %d", r.StatusCode)
	}

	// Invalid roomId
	r = postJSON(t, ts.URL+"/api/battery", ts.URL, map[string]any{
		"roomId": "한글!", "deviceId": "dev1", "deviceToken": tok,
	})
	r.Body.Close()
	if r.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid roomId, got %d", r.StatusCode)
	}

	// Short token
	r = postJSON(t, ts.URL+"/api/battery", ts.URL, map[string]any{
		"roomId": "val-room", "deviceId": "dev1", "deviceToken": "short",
	})
	r.Body.Close()
	if r.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for short token, got %d", r.StatusCode)
	}

	// Wrong Content-Type
	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/battery", strings.NewReader(`{}`))
	req.Header.Set("Content-Type", "text/plain")
	r, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	r.Body.Close()
	if r.StatusCode != http.StatusUnsupportedMediaType {
		t.Fatalf("expected 415 for text/plain, got %d", r.StatusCode)
	}

	// Cross-origin Origin header
	r = postJSON(t, ts.URL+"/api/battery", "https://evil.example", map[string]any{
		"roomId": "val-room", "deviceId": "dev1", "deviceToken": tok,
	})
	r.Body.Close()
	if r.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for cross-origin request, got %d", r.StatusCode)
	}

	// Long Korean name with control characters is clipped safely as valid UTF-8.
	longKorean := "가나다라마바사아자차카타파하\x00\x07" + strings.Repeat("배", 100)
	r = postJSON(t, ts.URL+"/api/battery", ts.URL, map[string]any{
		"roomId": "utf8-room", "deviceId": "dev-kr", "deviceToken": tok,
		"name": longKorean,
		"info": map[string]string{"deviceType": "spaceship", "os": "Linux\n"},
	})
	r.Body.Close()
	if r.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 for valid Korean name, got %d", r.StatusCode)
	}

	snap := store.snapshot("utf8-room")
	if len(snap.Devices) != 1 {
		t.Fatalf("expected 1 device, got %d", len(snap.Devices))
	}
	got := snap.Devices[0]
	if !utf8.ValidString(got.Name) {
		t.Fatalf("truncated name is invalid UTF-8")
	}
	if utf8.RuneCountInString(got.Name) > maxNameRunes {
		t.Fatalf("name exceeded maxNameRunes: %d", utf8.RuneCountInString(got.Name))
	}
	if strings.ContainsAny(got.Name, "\x00\x07") {
		t.Fatalf("control chars were not stripped from name")
	}
	if got.Info.DeviceType != "" {
		t.Fatalf("expected invalid deviceType to be cleared, got %q", got.Info.DeviceType)
	}
	if got.Info.OS != "Linux" {
		t.Fatalf("expected sanitized OS 'Linux', got %q", got.Info.OS)
	}
}

func TestRateLimitingAndClientIP(t *testing.T) {
	limiter := newIPLimiter()
	now := time.Now()
	for i := 0; i < int(postBurst); i++ {
		if !limiter.allowPost("203.0.113.10", now) {
			t.Fatalf("expected burst request %d to be allowed", i)
		}
	}
	if limiter.allowPost("203.0.113.10", now) {
		t.Fatalf("expected request past burst to be rate limited")
	}

	// Verify X-Forwarded-For rightmost IP is trusted only from loopback.
	reqLoopback := httptest.NewRequest(http.MethodPost, "/api/battery", nil)
	reqLoopback.RemoteAddr = "127.0.0.1:54321"
	reqLoopback.Header.Set("X-Forwarded-For", "1.1.1.1, 198.51.100.7")
	if got := clientIP(reqLoopback); got != "198.51.100.7" {
		t.Fatalf("expected rightmost XFF IP 198.51.100.7, got %q", got)
	}

	reqExternal := httptest.NewRequest(http.MethodPost, "/api/battery", nil)
	reqExternal.RemoteAddr = "203.0.113.55:12345"
	reqExternal.Header.Set("X-Forwarded-For", "198.51.100.7")
	if got := clientIP(reqExternal); got != "203.0.113.55" {
		t.Fatalf("expected untrusted peer IP 203.0.113.55, got %q", got)
	}
}

func TestSecurityHeadersAndStaticAssets(t *testing.T) {
	ts, _, _ := setupTestServer(t)

	for _, path := range []string{"/", "/app.css", "/app.js", "/favicon.svg"} {
		resp, err := http.Get(ts.URL + path)
		if err != nil {
			t.Fatalf("GET %s failed: %v", path, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s expected 200, got %d", path, resp.StatusCode)
		}
		csp := resp.Header.Get("Content-Security-Policy")
		if strings.Contains(csp, "unsafe-inline") {
			t.Fatalf("CSP on %s must not contain unsafe-inline: %q", path, csp)
		}
		if !strings.Contains(csp, "img-src 'self'") {
			t.Fatalf("CSP on %s missing img-src 'self': %q", path, csp)
		}
		if resp.Header.Get("X-Frame-Options") != "DENY" {
			t.Fatalf("missing X-Frame-Options DENY on %s", path)
		}
		if resp.Header.Get("X-Content-Type-Options") != "nosniff" {
			t.Fatalf("missing X-Content-Type-Options nosniff on %s", path)
		}
		if resp.Header.Get("Strict-Transport-Security") == "" {
			t.Fatalf("missing Strict-Transport-Security on %s", path)
		}
		if resp.Header.Get("Referrer-Policy") == "" {
			t.Fatalf("missing Referrer-Policy on %s", path)
		}
		if resp.Header.Get("Permissions-Policy") == "" {
			t.Fatalf("missing Permissions-Policy on %s", path)
		}
	}
}
