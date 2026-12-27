package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io/fs"
	"math"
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

	for _, path := range []string{
		"/", "/app.css", "/app.js", "/favicon.svg",
		"/manifest.webmanifest", "/sw.js",
		"/icon-192.png", "/icon-512.png", "/icon-maskable-512.png", "/apple-touch-icon.png",
	} {
		resp, err := http.Get(ts.URL + path)
		if err != nil {
			t.Fatalf("GET %s failed: %v", path, err)
		}
		if path == "/manifest.webmanifest" {
			if ct := resp.Header.Get("Content-Type"); !strings.Contains(ct, "application/manifest+json") {
				resp.Body.Close()
				t.Fatalf("expected manifest content-type on %s, got %q", path, ct)
			}
			var manifest map[string]any
			if err := json.NewDecoder(resp.Body).Decode(&manifest); err != nil {
				resp.Body.Close()
				t.Fatalf("invalid manifest json: %v", err)
			}
			if manifest["display"] != "standalone" || manifest["start_url"] != "/" {
				resp.Body.Close()
				t.Fatalf("unexpected manifest fields: %+v", manifest)
			}
		} else {
			resp.Body.Close()
		}
		if path == "/sw.js" {
			if cc := resp.Header.Get("Cache-Control"); !strings.Contains(cc, "no-cache") {
				t.Fatalf("expected Cache-Control no-cache on /sw.js, got %q", cc)
			}
		}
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
		if !strings.Contains(csp, "worker-src 'self'") || !strings.Contains(csp, "manifest-src 'self'") {
			t.Fatalf("CSP on %s missing PWA directives: %q", path, csp)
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

func feedHeartbeats(e *batteryEstimator, level float64, charging bool, start, end time.Time) {
	for t := start.Add(10 * time.Second); t.Before(end); t = t.Add(10 * time.Second) {
		e.observe(level, charging, t)
	}
}

func TestEstimatorColdStartAndDischarging(t *testing.T) {
	var e batteryEstimator
	t0 := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)

	// Initial sample at 80%: measuring (0/2).
	e.observe(0.80, false, t0)
	s := e.snapshot()
	if s == nil || s.Ready || s.Stage != "measuring" || s.Transitions != 0 {
		t.Fatalf("expected measuring (0/2), got %+v", s)
	}

	// First transition after 15s (truncated phase): must NOT produce a rate yet!
	t1 := t0.Add(15 * time.Second)
	feedHeartbeats(&e, 0.80, false, t0, t1)
	e.observe(0.79, false, t1)
	s = e.snapshot()
	if s.Ready || s.Stage != "measuring" || s.Transitions != 1 || s.SampleCount != 0 {
		t.Fatalf("expected measuring (1/2) after truncated interval, got %+v", s)
	}

	// Second transition after 120s: first complete 1% interval!
	t2 := t1.Add(120 * time.Second)
	feedHeartbeats(&e, 0.79, false, t1, t2)
	e.observe(0.78, false, t2)
	s = e.snapshot()
	if !s.Ready || s.Stage != "ready" || s.Transitions != 2 || s.SampleCount != 1 {
		t.Fatalf("expected ready with 1 sample, got %+v", s)
	}
	if math.Abs(s.BasePaceSec-120.0) > 1e-6 || math.Abs(s.LocalPaceSec-120.0) > 1e-6 {
		t.Fatalf("expected 120s/%% pace, got base=%v local=%v", s.BasePaceSec, s.LocalPaceSec)
	}
	if s.Confidence != "low" || s.Direction != -1 || !s.HasAnchor {
		t.Fatalf("unexpected estimate metadata: %+v", s)
	}

	// Two more steady 120s intervals -> high confidence.
	t3 := t2.Add(120 * time.Second)
	feedHeartbeats(&e, 0.78, false, t2, t3)
	e.observe(0.77, false, t3)
	t4 := t3.Add(120 * time.Second)
	feedHeartbeats(&e, 0.77, false, t3, t4)
	e.observe(0.76, false, t4)
	s = e.snapshot()
	if s.SampleCount != 3 || s.Confidence != "high" || math.Abs(s.BasePaceSec-120.0) > 1e-6 {
		t.Fatalf("expected high confidence 120s/%%, got %+v", s)
	}
}

func TestEstimatorCCCVChargingCurve(t *testing.T) {
	// Verify exact integral over [80, 100] equals 40 CC-percent units (2.0x avg slowdown).
	units80to100 := ccCvAntiderivative(100) - ccCvAntiderivative(80)
	if math.Abs(units80to100-40.0) > 1e-9 {
		t.Fatalf("expected 40.0 CC-CV units for 80->100, got %v", units80to100)
	}

	var e batteryEstimator
	t0 := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	e.observe(0.89, true, t0)

	// 89 -> 90 (truncated anchor)
	t1 := t0.Add(30 * time.Second)
	feedHeartbeats(&e, 0.89, true, t0, t1)
	e.observe(0.90, true, t1)

	// 90 -> 91 takes exact CC-CV scaled duration for a 60s/% CC charger.
	expectedDT := 60.0 * ccCvBucketUnits(90)
	t2 := t1.Add(time.Duration(expectedDT * float64(time.Second)))
	feedHeartbeats(&e, 0.90, true, t1, t2)
	e.observe(0.91, true, t2)

	s := e.snapshot()
	if !s.Ready || s.Direction != 1 {
		t.Fatalf("expected ready charging estimate, got %+v", s)
	}
	if math.Abs(s.BasePaceSec-60.0) > 0.05 {
		t.Fatalf("expected normalized CC basePace ~60s/%%, got %v", s.BasePaceSec)
	}
	expectedLocal91 := 60.0 * ccCvBucketUnits(91)
	if math.Abs(s.LocalPaceSec-expectedLocal91) > 0.1 {
		t.Fatalf("expected localPace at 91%% ~%v, got %v", expectedLocal91, s.LocalPaceSec)
	}

	// Reaching 100% while charging -> stage "full".
	t3 := t2.Add(10 * time.Second)
	e.observe(1.0, true, t3)
	s = e.snapshot()
	if s.Stage != "full" || s.Ready {
		t.Fatalf("expected stage=full at 100%%, got %+v", s)
	}
}

func TestEstimatorSleepGapAndOutlierDamping(t *testing.T) {
	var e batteryEstimator
	t0 := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)

	e.observe(0.90, false, t0)
	cur := t0
	for i, lvl := range []float64{0.89, 0.88, 0.87, 0.86} {
		dur := 120 * time.Second
		if i == 0 {
			dur = 20 * time.Second // truncated initial
		}
		next := cur.Add(dur)
		feedHeartbeats(&e, lvl+0.01, false, cur, next)
		e.observe(lvl, false, next)
		cur = next
	}

	// Inject a single huge outlier (900s) followed by another normal 120s tick.
	tOut := cur.Add(900 * time.Second)
	feedHeartbeats(&e, 0.86, false, cur, tOut)
	e.observe(0.85, false, tOut)
	tBack := tOut.Add(120 * time.Second)
	feedHeartbeats(&e, 0.85, false, tOut, tBack)
	e.observe(0.84, false, tBack)

	s := e.snapshot()
	if !s.Ready {
		t.Fatalf("expected ready estimate, got %+v", s)
	}
	// Raw unweighted average would be (120+120+120+900+120)/5 = 276s, and
	// pure time-weighted without damping would be even higher (>350s).
	// Huber damping should keep it well below 300s.
	if s.BasePaceSec >= 300 {
		t.Fatalf("expected outlier damping to keep pace < 300s, got %v", s.BasePaceSec)
	}

	// Sleep/network gap of 90s with a level change must NOT record a sample and clears anchor.
	prevSamples := s.SampleCount
	tGap := tBack.Add(90 * time.Second)
	e.observe(0.82, false, tGap)
	s = e.snapshot()
	if s.SampleCount != prevSamples {
		t.Fatalf("expected gap interval to be excluded, samples changed %d -> %d", prevSamples, s.SampleCount)
	}
	if s.HasAnchor {
		t.Fatalf("expected HasAnchor=false after gap level jump")
	}

	// Long offline gap (>10m) resets session completely.
	tLong := tGap.Add(12 * time.Minute)
	e.observe(0.80, false, tLong)
	s = e.snapshot()
	if s.Ready || s.SampleCount != 0 || s.Stage != "measuring" {
		t.Fatalf("expected full reset after >10m gap, got %+v", s)
	}
}

func TestEstimatorNetDrainWhileChargingAndBounceFilter(t *testing.T) {
	var e batteryEstimator
	t0 := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)

	e.observe(0.60, true, t0)

	// Single -1% bounce while plugged in: must NOT flip yet.
	t1 := t0.Add(30 * time.Second)
	feedHeartbeats(&e, 0.60, true, t0, t1)
	e.observe(0.59, true, t1)
	s := e.snapshot()
	if s.NetDrainWhileCharging || s.Direction != 1 {
		t.Fatalf("single -1%% bounce should not flip direction: %+v", s)
	}

	// Recover back to 60%: bounce cleared.
	t2 := t1.Add(20 * time.Second)
	feedHeartbeats(&e, 0.59, true, t1, t2)
	e.observe(0.60, true, t2)
	s = e.snapshot()
	if s.NetDrainWhileCharging || s.Direction != 1 || s.SampleCount != 0 {
		t.Fatalf("bounce recovery should not pollute samples: %+v", s)
	}

	// Sustained drain while plugged in: 60 -> 59 -> 58 (180s interval).
	t3 := t2.Add(40 * time.Second)
	feedHeartbeats(&e, 0.60, true, t2, t3)
	e.observe(0.59, true, t3)
	t4 := t3.Add(180 * time.Second)
	feedHeartbeats(&e, 0.59, true, t3, t4)
	e.observe(0.58, true, t4)

	s = e.snapshot()
	if !s.Ready || s.Direction != -1 || !s.NetDrainWhileCharging {
		t.Fatalf("expected net drain while charging to activate, got %+v", s)
	}
	if math.Abs(s.BasePaceSec-180.0) > 1e-6 {
		t.Fatalf("expected 180s/%% net drain pace, got %v", s.BasePaceSec)
	}

	// Unplugged upward gauge bounce must be ignored.
	var e2 batteryEstimator
	e2.observe(0.50, false, t0)
	e2.observe(0.51, false, t0.Add(20*time.Second))
	s2 := e2.snapshot()
	if s2.Ready || s2.Direction != -1 || s2.SampleCount != 0 {
		t.Fatalf("unplugged upward bounce should be ignored: %+v", s2)
	}
}

func TestIgnoresOSTimesAndAcceptsOutOfRangeDriverValues(t *testing.T) {
	ts, store, _ := setupTestServer(t)
	tok := "valid_token_abcdef0123456789"

	r := postJSON(t, ts.URL+"/api/battery", ts.URL, map[string]any{
		"roomId":          "os-ignore-room",
		"deviceId":        "dev-os",
		"deviceToken":     tok,
		"name":            "Driver Bug Laptop",
		"supported":       true,
		"level":           0.75,
		"charging":        false,
		"chargingTime":    4294967295,
		"dischargingTime": -999,
	})
	r.Body.Close()
	if r.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 even with bogus OS times, got %d", r.StatusCode)
	}

	snap := store.snapshot("os-ignore-room")
	if len(snap.Devices) != 1 {
		t.Fatalf("expected 1 device, got %d", len(snap.Devices))
	}
	d := snap.Devices[0]
	if d.ChargingTime != nil || d.DischargingTime != nil {
		t.Fatalf("expected OS times to be ignored (nil), got c=%v d=%v", d.ChargingTime, d.DischargingTime)
	}
	if d.Estimate == nil || d.Estimate.Stage != "measuring" {
		t.Fatalf("expected server estimate stage=measuring, got %+v", d.Estimate)
	}
}
