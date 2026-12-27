package main

import (
	"cmp"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"embed"
	"encoding/hex"
	"encoding/json"
	"io/fs"
	"log"
	"math"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

//go:embed static/*
var staticFiles embed.FS

const (
	// heartbeatGrace: a device that never opened a stream still counts as
	// online if it sent an update within this window.
	heartbeatGrace = 25 * time.Second
	// offlineRetention: how long an offline device stays listed (as offline)
	// before it is dropped from the room.
	offlineRetention = 10 * time.Minute
	cleanupEvery     = 5 * time.Second

	maxNameRunes     = 80
	maxInfoRunes     = 48
	maxBatteryTime   = 365 * 24 * 3600 // 1 year in seconds
	maxBatteryBody   = 4 << 10           // 4 KB
	maxLeaveBody     = 1 << 10           // 1 KB

	// Capacity limits to prevent Resource Exhaustion (DoS)
	maxRooms        = 10000
	maxDevices      = 100
	maxConnsPerRoom = 1000

	// Per-IP rate limiting & SSE concurrency caps
	maxTrackedIPs = 10000
	postRate      = 2.0  // tokens per second
	postBurst     = 20.0 // burst capacity
	maxSSEPerIP   = 50
)

var (
	validID    = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
	validToken = regexp.MustCompile(`^[A-Za-z0-9_-]{16,128}$`)
)

// DeviceInfo holds minimal, best-effort details for identifying the device.
type DeviceInfo struct {
	OS         string `json:"os,omitempty"`
	OSVersion  string `json:"osVersion,omitempty"`
	Browser    string `json:"browser,omitempty"`
	DeviceType string `json:"deviceType,omitempty"`
}

// sanitizeText removes ASCII control characters, trims surrounding whitespace,
// and truncates safely at a UTF-8 rune boundary.
func sanitizeText(s string, maxRunes int) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			continue
		}
		b.WriteRune(r)
	}
	cleaned := strings.TrimSpace(b.String())
	if utf8.RuneCountInString(cleaned) > maxRunes {
		runes := []rune(cleaned)
		cleaned = strings.TrimSpace(string(runes[:maxRunes]))
	}
	return cleaned
}

func (i *DeviceInfo) sanitize() {
	i.OS = sanitizeText(i.OS, maxInfoRunes)
	i.OSVersion = sanitizeText(i.OSVersion, maxInfoRunes)
	i.Browser = sanitizeText(i.Browser, maxInfoRunes)
	switch i.DeviceType {
	case "", "desktop", "mobile", "tablet":
	default:
		i.DeviceType = ""
	}
}

// Device represents the latest known state of a single device.
// ID exposed in JSON is an opaque per-room HMAC-derived public ID so raw client
// device IDs are never leaked to other viewers.
type Device struct {
	ID              string     `json:"id"`
	Name            string     `json:"name"`
	Level           *float64         `json:"level"`
	Charging        *bool            `json:"charging"`
	ChargingTime    *float64         `json:"chargingTime"`
	DischargingTime *float64         `json:"dischargingTime"`
	Supported       bool             `json:"supported"`
	Info            DeviceInfo       `json:"info"`
	Online          bool             `json:"online"`
	ConnectedAt     *time.Time       `json:"connectedAt,omitempty"`
	LastSeen        time.Time        `json:"lastSeen"`
	UpdatedAt       time.Time        `json:"updatedAt"`
	Estimate        *BatteryEstimate `json:"estimate,omitempty"`

	estimator  batteryEstimator
	lastOnline bool     // online state as of the last snapshot
	tokenHash  [32]byte // SHA-256 hash of deviceToken for ownership checks
	hasToken   bool
}

// presence tracks the open SSE connections of a device, which is the
// real-time signal for "is this device connected right now".
type presence struct {
	conns    int
	since    time.Time // start of the current connected session
	lastSeen time.Time // last time a connection was open
}

type deviceUpdate struct {
	RoomID          string     `json:"roomId"`
	DeviceID        string     `json:"deviceId"`
	DeviceToken     string     `json:"deviceToken"`
	Name            string     `json:"name"`
	Level           *float64   `json:"level"`
	Charging        *bool      `json:"charging"`
	ChargingTime    *float64   `json:"chargingTime"`
	DischargingTime *float64   `json:"dischargingTime"`
	Supported       bool       `json:"supported"`
	Info            DeviceInfo `json:"info"`
}

type leaveRequest struct {
	RoomID      string `json:"roomId"`
	DeviceID    string `json:"deviceId"`
	DeviceToken string `json:"deviceToken"`
}

type roomSnapshot struct {
	ServerTime time.Time `json:"serverTime"`
	Devices    []Device  `json:"devices"`
}

// Store holds all in-memory room/device state. Nothing here is persisted to disk.
type Store struct {
	mu          sync.Mutex
	idSecret    [32]byte
	rooms       map[string]map[string]*Device       // roomID -> deviceID -> device
	presence    map[string]map[string]*presence     // roomID -> deviceID -> presence
	subs        map[string]map[chan []byte]struct{} // roomID -> set of subscriber channels
	broadcastCh map[string]chan struct{}            // roomID -> channel to trigger a room broadcast
}

func newStore() *Store {
	var secret [32]byte
	if _, err := rand.Read(secret[:]); err != nil {
		log.Fatalf("failed to initialize secret key: %v", err)
	}
	return &Store{
		idSecret:    secret,
		rooms:       make(map[string]map[string]*Device),
		presence:    make(map[string]map[string]*presence),
		subs:        make(map[string]map[chan []byte]struct{}),
		broadcastCh: make(map[string]chan struct{}),
	}
}

func (s *Store) publicID(roomID, deviceID string) string {
	mac := hmac.New(sha256.New, s.idSecret[:])
	mac.Write([]byte(roomID))
	mac.Write([]byte{0})
	mac.Write([]byte(deviceID))
	sum := mac.Sum(nil)
	return hex.EncodeToString(sum[:16])
}

// isOnline must be called with s.mu held. A device that has ever opened a
// stream is online exactly while a stream is open; otherwise (e.g. a proxy
// that breaks SSE) fall back to how recent its last heartbeat was.
func (s *Store) isOnline(roomID string, d *Device, now time.Time) bool {
	if p := s.presence[roomID][d.ID]; p != nil {
		return p.conns > 0
	}
	return now.Sub(d.UpdatedAt) < heartbeatGrace
}

// lastSeen must be called with s.mu held.
func (s *Store) lastSeen(roomID string, d *Device) time.Time {
	t := d.UpdatedAt
	if p := s.presence[roomID][d.ID]; p != nil && p.lastSeen.After(t) {
		t = p.lastSeen
	}
	return t
}

func (s *Store) upsert(u deviceUpdate) (string, int) {
	tokHash := sha256.Sum256([]byte(u.DeviceToken))

	s.mu.Lock()
	room, ok := s.rooms[u.RoomID]
	if !ok {
		if len(s.rooms) >= maxRooms {
			s.mu.Unlock()
			return "", http.StatusServiceUnavailable
		}
		room = make(map[string]*Device)
		s.rooms[u.RoomID] = room
	}

	now := time.Now()
	if dev, exists := room[u.DeviceID]; exists {
		if dev.hasToken && subtle.ConstantTimeCompare(dev.tokenHash[:], tokHash[:]) != 1 {
			s.mu.Unlock()
			return "", http.StatusForbidden
		}
		dev.Name = u.Name
		dev.Level = u.Level
		dev.Charging = u.Charging
		dev.ChargingTime = nil
		dev.DischargingTime = nil
		dev.Supported = u.Supported
		dev.Info = u.Info
		dev.UpdatedAt = now
		if u.Supported && u.Level != nil && u.Charging != nil {
			dev.estimator.observe(*u.Level, *u.Charging, now)
		} else {
			dev.estimator = batteryEstimator{}
		}
	} else {
		if len(room) >= maxDevices {
			s.mu.Unlock()
			return "", http.StatusServiceUnavailable
		}
		dev := &Device{
			ID:        u.DeviceID,
			Name:      u.Name,
			Level:     u.Level,
			Charging:  u.Charging,
			Supported: u.Supported,
			Info:      u.Info,
			UpdatedAt: now,
			tokenHash: tokHash,
			hasToken:  true,
		}
		if u.Supported && u.Level != nil && u.Charging != nil {
			dev.estimator.observe(*u.Level, *u.Charging, now)
		}
		room[u.DeviceID] = dev
	}

	pubID := s.publicID(u.RoomID, u.DeviceID)
	s.mu.Unlock()
	s.broadcast(u.RoomID)
	return pubID, http.StatusOK
}

func (s *Store) remove(roomID, deviceID, deviceToken string) int {
	tokHash := sha256.Sum256([]byte(deviceToken))

	s.mu.Lock()
	if room, ok := s.rooms[roomID]; ok {
		if dev, exists := room[deviceID]; exists {
			if dev.hasToken && subtle.ConstantTimeCompare(dev.tokenHash[:], tokHash[:]) != 1 {
				s.mu.Unlock()
				return http.StatusForbidden
			}
			delete(room, deviceID)
		}
	}
	if p := s.presence[roomID][deviceID]; p != nil && p.conns == 0 {
		delete(s.presence[roomID], deviceID)
		if len(s.presence[roomID]) == 0 {
			delete(s.presence, roomID)
		}
	}
	s.mu.Unlock()
	s.broadcast(roomID)
	return http.StatusOK
}

// attach records a newly opened stream for a device.
func (s *Store) attach(roomID, deviceID string) bool {
	now := time.Now()
	s.mu.Lock()
	if s.presence[roomID] == nil {
		if len(s.presence) >= maxRooms {
			s.mu.Unlock()
			return false
		}
		s.presence[roomID] = make(map[string]*presence)
	}
	p := s.presence[roomID][deviceID]
	if p == nil {
		if len(s.presence[roomID]) >= maxDevices {
			s.mu.Unlock()
			return false
		}
		p = &presence{}
		s.presence[roomID][deviceID] = p
	}
	if p.conns == 0 {
		p.since = now
	}
	p.conns++
	p.lastSeen = now
	s.mu.Unlock()
	s.broadcast(roomID)
	return true
}

// detach records a closed stream for a device.
func (s *Store) detach(roomID, deviceID string) {
	s.mu.Lock()
	if p := s.presence[roomID][deviceID]; p != nil {
		p.conns--
		p.lastSeen = time.Now()
		if p.conns <= 0 {
			p.conns = 0
			if _, known := s.rooms[roomID][deviceID]; !known {
				delete(s.presence[roomID], deviceID)
			}
		}
		if len(s.presence[roomID]) == 0 {
			delete(s.presence, roomID)
		}
	}
	s.mu.Unlock()
	s.broadcast(roomID)
}

func (s *Store) snapshot(roomID string) roomSnapshot {
	now := time.Now()
	s.mu.Lock()
	room := s.rooms[roomID]
	list := make([]Device, 0, len(room))
	for _, d := range room {
		online := s.isOnline(roomID, d, now)
		d.lastOnline = online

		c := *d
		c.ID = s.publicID(roomID, d.ID)
		c.Online = online
		c.LastSeen = s.lastSeen(roomID, d)
		c.Estimate = d.estimator.snapshot()
		if p := s.presence[roomID][d.ID]; p != nil && p.conns > 0 {
			since := p.since
			c.ConnectedAt = &since
			c.LastSeen = now
		}
		list = append(list, c)
	}
	s.mu.Unlock()

	slices.SortFunc(list, func(a, b Device) int {
		if a.Name != b.Name {
			return cmp.Compare(a.Name, b.Name)
		}
		return cmp.Compare(a.ID, b.ID)
	})
	return roomSnapshot{ServerTime: now, Devices: list}
}

func (s *Store) subscribe(roomID string) chan []byte {
	s.mu.Lock()
	if s.subs[roomID] == nil {
		if len(s.subs) >= maxRooms {
			s.mu.Unlock()
			return nil
		}
		s.subs[roomID] = make(map[chan []byte]struct{})
	}
	if len(s.subs[roomID]) >= maxConnsPerRoom {
		s.mu.Unlock()
		return nil
	}
	ch := make(chan []byte, 1)
	s.subs[roomID][ch] = struct{}{}
	s.mu.Unlock()
	return ch
}

func (s *Store) unsubscribe(roomID string, ch chan []byte) {
	s.mu.Lock()
	if set, ok := s.subs[roomID]; ok {
		delete(set, ch)
		if len(set) == 0 {
			delete(s.subs, roomID)
		}
	}
	s.mu.Unlock()
	s.broadcast(roomID)
}

func (s *Store) broadcaster(roomID string, ch chan struct{}) {
	for range ch {
		payload, err := json.Marshal(s.snapshot(roomID))
		if err != nil {
			log.Printf("failed to marshal snapshot during broadcast: %v", err)
			continue
		}

		s.mu.Lock()
		set := s.subs[roomID]
		chans := make([]chan []byte, 0, len(set))
		for sub := range set {
			chans = append(chans, sub)
		}
		s.mu.Unlock()

		for _, sub := range chans {
			select {
			case sub <- payload:
			default:
				// Channel full: drain the old state and replace with the newest state
				select {
				case <-sub:
				default:
				}
				select {
				case sub <- payload:
				default:
				}
			}
		}
	}
}

func (s *Store) broadcast(roomID string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if len(s.rooms[roomID]) == 0 && len(s.subs[roomID]) == 0 {
		if ch, ok := s.broadcastCh[roomID]; ok {
			close(ch)
			delete(s.broadcastCh, roomID)
		}
		delete(s.rooms, roomID)
		delete(s.presence, roomID)
		return
	}

	if len(s.subs[roomID]) == 0 {
		now := time.Now()
		for _, d := range s.rooms[roomID] {
			d.lastOnline = s.isOnline(roomID, d, now)
		}
		return
	}

	ch, ok := s.broadcastCh[roomID]
	if !ok {
		ch = make(chan struct{}, 1)
		s.broadcastCh[roomID] = ch
		go s.broadcaster(roomID, ch)
	}

	select {
	case ch <- struct{}{}:
	default:
	}
}

// cleanupStale periodically notices devices whose online state changed
// because their heartbeat stopped, and drops devices offline for too long.
func (s *Store) cleanupStale(limiter *ipLimiter) {
	ticker := time.NewTicker(cleanupEvery)
	defer ticker.Stop()
	for range ticker.C {
		now := time.Now()
		affected := make(map[string]struct{})
		s.mu.Lock()
		for roomID, room := range s.rooms {
			for deviceID, d := range room {
				online := s.isOnline(roomID, d, now)
				if !online && now.Sub(s.lastSeen(roomID, d)) > offlineRetention {
					delete(room, deviceID)
					if p := s.presence[roomID][deviceID]; p != nil && p.conns == 0 {
						delete(s.presence[roomID], deviceID)
						if len(s.presence[roomID]) == 0 {
							delete(s.presence, roomID)
						}
					}
					affected[roomID] = struct{}{}
				} else if online != d.lastOnline {
					affected[roomID] = struct{}{}
				}
			}
			if len(room) == 0 {
				delete(s.rooms, roomID)
			}
		}
		s.mu.Unlock()
		for roomID := range affected {
			s.broadcast(roomID)
		}
		if limiter != nil {
			limiter.cleanup(now)
		}
	}
}

type bucket struct {
	tokens float64
	last   time.Time
}

type ipLimiter struct {
	mu       sync.Mutex
	buckets  map[string]*bucket
	sseCount map[string]int
}

func newIPLimiter() *ipLimiter {
	return &ipLimiter{
		buckets:  make(map[string]*bucket),
		sseCount: make(map[string]int),
	}
}

func (l *ipLimiter) allowPost(ip string, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()

	b, ok := l.buckets[ip]
	if !ok {
		if len(l.buckets) >= maxTrackedIPs {
			for k, v := range l.buckets {
				if now.Sub(v.last) > 5*time.Minute {
					delete(l.buckets, k)
				}
			}
			if len(l.buckets) >= maxTrackedIPs {
				return false
			}
		}
		b = &bucket{tokens: postBurst, last: now}
		l.buckets[ip] = b
	} else {
		elapsed := now.Sub(b.last).Seconds()
		if elapsed > 0 {
			b.tokens = math.Min(postBurst, b.tokens+elapsed*postRate)
		}
		b.last = now
	}

	if b.tokens < 1.0 {
		return false
	}
	b.tokens -= 1.0
	return true
}

func (l *ipLimiter) acquireSSE(ip string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()

	if l.sseCount[ip] >= maxSSEPerIP {
		return false
	}
	if _, exists := l.sseCount[ip]; !exists && len(l.sseCount) >= maxTrackedIPs {
		return false
	}
	l.sseCount[ip]++
	return true
}

func (l *ipLimiter) releaseSSE(ip string) {
	l.mu.Lock()
	defer l.mu.Unlock()

	if c := l.sseCount[ip]; c <= 1 {
		delete(l.sseCount, ip)
	} else {
		l.sseCount[ip] = c - 1
	}
}

func (l *ipLimiter) cleanup(now time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()

	for ip, b := range l.buckets {
		if now.Sub(b.last) > 10*time.Minute {
			delete(l.buckets, ip)
		}
	}
}

// clientIP extracts the client IP safely. Forwarded headers are only trusted
// when the immediate peer is loopback (e.g. local Caddy reverse proxy), and the
// rightmost valid X-Forwarded-For entry is chosen to resist client spoofing.
func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
		if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
			parts := strings.Split(xff, ",")
			for i := len(parts) - 1; i >= 0; i-- {
				candidate := strings.TrimSpace(parts[i])
				if net.ParseIP(candidate) != nil {
					return candidate
				}
			}
		}
		if xri := strings.TrimSpace(r.Header.Get("X-Real-IP")); net.ParseIP(xri) != nil {
			return xri
		}
	}
	return host
}

func sameOrigin(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true
	}
	u, err := url.Parse(origin)
	if err != nil {
		return false
	}
	return (u.Scheme == "http" || u.Scheme == "https") && strings.EqualFold(u.Host, r.Host)
}

func isJSONContentType(r *http.Request) bool {
	ct := strings.ToLower(strings.TrimSpace(r.Header.Get("Content-Type")))
	return strings.HasPrefix(ct, "application/json")
}

func validBatteryTime(v *float64) bool {
	if v == nil {
		return true
	}
	return !math.IsNaN(*v) && !math.IsInf(*v, 0) && *v >= -1 && *v <= maxBatteryTime
}

var okResponse = []byte("{\"ok\":true}\n")

func writeOK(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(okResponse)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeTooManyRequests(w http.ResponseWriter) {
	w.Header().Set("Retry-After", "5")
	http.Error(w, "too many requests", http.StatusTooManyRequests)
}

func secureHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("X-XSS-Protection", "0")
		w.Header().Set("Strict-Transport-Security", "max-age=63072000; includeSubDomains; preload")
		w.Header().Set("Referrer-Policy", "strict-origin-when-cross-origin")
		w.Header().Set("Permissions-Policy", "camera=(), microphone=(), geolocation=(), payment=()")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; style-src 'self'; script-src 'self' https://static.cloudflareinsights.com; worker-src 'self'; manifest-src 'self'; img-src 'self'; font-src 'self'; connect-src 'self' https://cloudflareinsights.com; frame-ancestors 'none'; base-uri 'self'; form-action 'self'")
		next.ServeHTTP(w, r)
	})
}

func (s *Store) handleBattery(limiter *ipLimiter) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if !sameOrigin(r) {
			http.Error(w, "forbidden origin", http.StatusForbidden)
			return
		}
		if !isJSONContentType(r) {
			http.Error(w, "unsupported media type", http.StatusUnsupportedMediaType)
			return
		}
		if limiter != nil && !limiter.allowPost(clientIP(r), time.Now()) {
			writeTooManyRequests(w)
			return
		}
		var u deviceUpdate
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBatteryBody)).Decode(&u); err != nil {
			http.Error(w, "invalid json", http.StatusBadRequest)
			return
		}
		if !validID.MatchString(u.RoomID) || !validID.MatchString(u.DeviceID) || !validToken.MatchString(u.DeviceToken) {
			http.Error(w, "invalid roomId, deviceId, or deviceToken", http.StatusBadRequest)
			return
		}
		if u.Level != nil {
			if math.IsNaN(*u.Level) || math.IsInf(*u.Level, 0) || *u.Level < 0 || *u.Level > 1 {
				http.Error(w, "invalid battery level", http.StatusBadRequest)
				return
			}
		}
		// OS-reported chargingTime/dischargingTime are intentionally ignored in
		// favor of server-side estimation; normalize rather than failing on
		// buggy OS driver values.
		if !validBatteryTime(u.ChargingTime) {
			u.ChargingTime = nil
		}
		if !validBatteryTime(u.DischargingTime) {
			u.DischargingTime = nil
		}
		u.Name = sanitizeText(u.Name, maxNameRunes)
		if u.Name == "" {
			u.Name = "Unknown device"
		}
		u.Info.sanitize()

		pubID, status := s.upsert(u)
		if status == http.StatusForbidden {
			http.Error(w, "invalid device token", http.StatusForbidden)
			return
		}
		if status != http.StatusOK {
			http.Error(w, "server at capacity", status)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "publicId": pubID})
	}
}

func (s *Store) handleLeave(limiter *ipLimiter) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if !sameOrigin(r) {
			http.Error(w, "forbidden origin", http.StatusForbidden)
			return
		}
		if !isJSONContentType(r) {
			http.Error(w, "unsupported media type", http.StatusUnsupportedMediaType)
			return
		}
		if limiter != nil && !limiter.allowPost(clientIP(r), time.Now()) {
			writeTooManyRequests(w)
			return
		}
		var req leaveRequest
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxLeaveBody)).Decode(&req); err != nil {
			http.Error(w, "invalid json", http.StatusBadRequest)
			return
		}
		if !validID.MatchString(req.RoomID) || !validID.MatchString(req.DeviceID) || !validToken.MatchString(req.DeviceToken) {
			http.Error(w, "invalid roomId, deviceId, or deviceToken", http.StatusBadRequest)
			return
		}
		if status := s.remove(req.RoomID, req.DeviceID, req.DeviceToken); status == http.StatusForbidden {
			http.Error(w, "invalid device token", http.StatusForbidden)
			return
		}
		writeOK(w)
	}
}

func (s *Store) handleStream(limiter *ipLimiter) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		roomID := r.URL.Query().Get("roomId")
		if !validID.MatchString(roomID) {
			http.Error(w, "invalid roomId", http.StatusBadRequest)
			return
		}
		deviceID := r.URL.Query().Get("deviceId")
		if deviceID != "" && !validID.MatchString(deviceID) {
			http.Error(w, "invalid deviceId", http.StatusBadRequest)
			return
		}
		ip := clientIP(r)
		if limiter != nil {
			if !limiter.acquireSSE(ip) {
				writeTooManyRequests(w)
				return
			}
			defer limiter.releaseSSE(ip)
		}

		flusher, ok := w.(http.Flusher)
		if !ok {
			http.Error(w, "streaming unsupported", http.StatusInternalServerError)
			return
		}

		ch := s.subscribe(roomID)
		if ch == nil {
			http.Error(w, "server at capacity", http.StatusServiceUnavailable)
			return
		}
		defer s.unsubscribe(roomID, ch)

		if deviceID != "" {
			if !s.attach(roomID, deviceID) {
				http.Error(w, "server at capacity", http.StatusServiceUnavailable)
				return
			}
			defer s.detach(roomID, deviceID)
		}

		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache, no-store")
		w.Header().Set("Connection", "keep-alive")
		w.Header().Set("X-Accel-Buffering", "no")
		w.WriteHeader(http.StatusOK)

		initial, _ := json.Marshal(s.snapshot(roomID))
		_, _ = w.Write([]byte("data: "))
		_, _ = w.Write(initial)
		_, _ = w.Write([]byte("\n\n"))
		flusher.Flush()

		keepalive := time.NewTicker(15 * time.Second)
		defer keepalive.Stop()

		ctx := r.Context()
		for {
			select {
			case <-ctx.Done():
				return
			case payload := <-ch:
				_, _ = w.Write([]byte("data: "))
				_, _ = w.Write(payload)
				_, _ = w.Write([]byte("\n\n"))
				flusher.Flush()
			case <-keepalive.C:
				_, _ = w.Write([]byte(": ping\n\n"))
				flusher.Flush()
			}
		}
	}
}

func newHandler(store *Store, limiter *ipLimiter, staticFS fs.FS) http.Handler {
	_ = mime.AddExtensionType(".webmanifest", "application/manifest+json")
	fileServer := http.FileServer(http.FS(staticFS))

	staticHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/sw.js":
			w.Header().Set("Cache-Control", "no-cache")
		case "/manifest.webmanifest":
			w.Header().Set("Content-Type", "application/manifest+json; charset=utf-8")
			w.Header().Set("Cache-Control", "no-cache")
		}
		fileServer.ServeHTTP(w, r)
	})

	mux := http.NewServeMux()
	mux.Handle("/", staticHandler)
	mux.HandleFunc("/api/battery", store.handleBattery(limiter))
	mux.HandleFunc("/api/leave", store.handleLeave(limiter))
	mux.HandleFunc("/api/stream", store.handleStream(limiter))

	return secureHeaders(mux)
}

func main() {
	store := newStore()
	limiter := newIPLimiter()
	go store.cleanupStale(limiter)

	sub, err := fs.Sub(staticFiles, "static")
	if err != nil {
		log.Fatal(err)
	}

	addr := os.Getenv("ADDR")
	if addr == "" {
		addr = ":8080"
	}

	srv := &http.Server{
		Addr:              addr,
		Handler:           newHandler(store, limiter, sub),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	log.Printf("view-my-batteries listening on %s", addr)
	log.Fatal(srv.ListenAndServe())
}
