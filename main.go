package main

import (
	crand "crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"math/big"
	"math/rand"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

const earthRadiusMeters = 6371000.0

// ─── Domain types ────────────────────────────────────────────────────────────

type GeoPoint struct {
	Latitude  float64 `json:"latitude"`
	Longitude float64 `json:"longitude"`
}

type Position struct {
	Latitude  float64   `json:"latitude"`
	Longitude float64   `json:"longitude"`
	Timestamp time.Time `json:"timestamp"`
	Step      int       `json:"step"`
}

type Race struct {
	ID         string     `json:"id"`
	Name       string     `json:"name"`
	Color      string     `json:"color"`
	Path       []GeoPoint `json:"path"`
	Status     string     `json:"status"` // waiting | started | finished
	StartedAt  *time.Time `json:"started_at,omitempty"`
	CreatedAt  time.Time  `json:"created_at"`
	DistanceKm float64    `json:"distance_km"`
}

type Athlete struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Number int    `json:"number"`
	Color  string `json:"color"`
	RaceID string `json:"race_id"`
	Role   string `json:"role"` // participant | bot
}

// Telemetry holds the live performance readout derived from GPS movement.
type Telemetry struct {
	SpeedKmh     float64 `json:"speed_kmh"`       // smoothed ground speed
	PaceSecPerKm float64 `json:"pace_sec_per_km"` // 0 when not moving
	EtaSec       float64 `json:"eta_sec"`         // estimate to the finish, 0 when stopped/finished
}

type AthleteView struct {
	Athlete
	Position     Position `json:"position"`
	Finished     bool     `json:"finished"`
	TotalTimeSec float64  `json:"total_time_sec"`
	Waypoint     int      `json:"waypoint"`
	Telemetry    `json:"telemetry"`
}

// ─── SSE envelope ────────────────────────────────────────────────────────────

type AthleteSSE struct {
	Type         string   `json:"type"` // "athlete"
	AthleteID    string   `json:"athlete_id"`
	RaceID       string   `json:"race_id"`
	Position     Position `json:"position"`
	Finished     bool     `json:"finished"`
	TotalTimeSec float64  `json:"total_time_sec"`
	Waypoint     int      `json:"waypoint"`
	Telemetry    `json:"telemetry"`
}

type RaceSSE struct {
	Type string `json:"type"` // "race"
	Race *Race  `json:"race"`
}

// ─── Tracker ─────────────────────────────────────────────────────────────────

type Tracker struct {
	mu        sync.RWMutex
	athlete   Athlete
	pos       Position
	finished  bool
	totalTime time.Duration
	currentWp int
	joinedAt  time.Time

	speedMps float64   // exponentially smoothed ground speed
	tele     Telemetry // last computed readout (so snapshots stay cheap)
}

func newTracker(a Athlete, initial Position) *Tracker {
	return &Tracker{
		athlete:   a,
		pos:       initial,
		currentWp: 1,
		joinedAt:  time.Now(),
	}
}

func (t *Tracker) snapshot() (Athlete, Position, bool, float64, int, Telemetry) {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.athlete, t.pos, t.finished, t.totalTime.Seconds(), t.currentWp, t.tele
}

func (t *Tracker) updatePosition(p Position, path []GeoPoint, raceStartedAt *time.Time, raceStarted bool) (bool, float64, int, Telemetry) {
	t.mu.Lock()
	defer t.mu.Unlock()

	if t.finished {
		return true, t.totalTime.Seconds(), t.currentWp, t.tele
	}

	// Smooth ground speed from the step between the previous fix and this one.
	prev := t.pos
	if dt := p.Timestamp.Sub(prev.Timestamp).Seconds(); dt > 0 && dt < 30 {
		inst := distMeters(prev.Latitude, prev.Longitude, p.Latitude, p.Longitude) / dt
		if inst > 12 { // clamp GPS jumps (>43 km/h isn't a runner)
			inst = 12
		}
		if t.speedMps == 0 {
			t.speedMps = inst
		} else {
			t.speedMps = 0.35*inst + 0.65*t.speedMps // EWMA
		}
	}

	t.pos = p

	if len(path) == 0 {
		return false, 0, t.currentWp, t.tele
	}

	// Advance through waypoints within 12 m (tighter finish detection).
	for t.currentWp < len(path) {
		wp := path[t.currentWp]
		dist := distMeters(p.Latitude, p.Longitude, wp.Latitude, wp.Longitude)
		if dist <= 12.0 {
			t.currentWp++
		} else {
			break
		}
	}

	// Only mark finished if the race has actually started.
	if raceStarted && t.currentWp >= len(path) && !t.finished {
		t.finished = true
		if raceStartedAt != nil {
			t.totalTime = time.Since(*raceStartedAt)
		} else {
			t.totalTime = time.Since(t.joinedAt)
		}
	}

	t.tele = computeTelemetry(t.speedMps, path, t.currentWp, p, t.finished)
	return t.finished, t.totalTime.Seconds(), t.currentWp, t.tele
}

// computeTelemetry turns a smoothed speed into the speed/pace/ETA readout.
func computeTelemetry(speedMps float64, path []GeoPoint, currentWp int, p Position, finished bool) Telemetry {
	tele := Telemetry{SpeedKmh: speedMps * 3.6}
	if speedMps > 0.4 { // moving faster than a slow walk (~1.4 km/h)
		tele.PaceSecPerKm = 1000.0 / speedMps
		if !finished {
			tele.EtaSec = remainingDist(path, currentWp, p) / speedMps
		}
	}
	return tele
}

// remainingDist estimates metres left to the finish: from the current fix to the
// next waypoint, then along every remaining segment of the route.
func remainingDist(path []GeoPoint, currentWp int, p Position) float64 {
	if currentWp >= len(path) {
		return 0
	}
	d := distMeters(p.Latitude, p.Longitude, path[currentWp].Latitude, path[currentWp].Longitude)
	for i := currentWp; i+1 < len(path); i++ {
		d += distMeters(path[i].Latitude, path[i].Longitude, path[i+1].Latitude, path[i+1].Longitude)
	}
	return d
}

// ─── Registry ────────────────────────────────────────────────────────────────

type Registry struct {
	mu       sync.RWMutex
	races    map[string]*Race
	trackers map[string]*Tracker
	subsMu   sync.Mutex
	clients  map[chan []byte]struct{}
	nextNo   int
}

func NewRegistry() *Registry {
	return &Registry{
		races:    make(map[string]*Race),
		trackers: make(map[string]*Tracker),
		clients:  make(map[chan []byte]struct{}),
		nextNo:   1,
	}
}

func randomID(prefix string) string {
	b := make([]byte, 8)
	if _, err := crand.Read(b); err != nil {
		return fmt.Sprintf("%s_%d", prefix, time.Now().UnixNano())
	}
	return fmt.Sprintf("%s_%s", prefix, hex.EncodeToString(b))
}

var colorPalette = []string{
	"#ef4444", "#3b82f6", "#10b981", "#f59e0b",
	"#8b5cf6", "#ec4899", "#14b8a6", "#f97316",
	"#06b6d4", "#84cc16", "#a855f7", "#fb923c",
}

func pickColor(n int) string { return colorPalette[n%len(colorPalette)] }

// ─── Race methods ─────────────────────────────────────────────────────────────

func (r *Registry) CreateRace(name, color string, path []GeoPoint) (*Race, error) {
	if strings.TrimSpace(name) == "" {
		return nil, errors.New("nome da prova vazio")
	}
	if len(path) < 2 {
		return nil, errors.New("a prova precisa de pelo menos 2 pontos")
	}
	if strings.TrimSpace(color) == "" {
		color = "#ec4899"
	}
	totalDist := 0.0
	for i := 1; i < len(path); i++ {
		totalDist += distMeters(path[i-1].Latitude, path[i-1].Longitude, path[i].Latitude, path[i].Longitude)
	}
	distKm := math.Round(totalDist/100) / 10 // one decimal place

	race := &Race{
		ID:         randomID("race"),
		Name:       name,
		Color:      color,
		Path:       path,
		Status:     "waiting",
		CreatedAt:  time.Now(),
		DistanceKm: distKm,
	}
	r.mu.Lock()
	r.races[race.ID] = race
	r.mu.Unlock()
	return race, nil
}

func (r *Registry) StartRace(raceID string) (*Race, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	race, ok := r.races[raceID]
	if !ok {
		return nil, errors.New("prova não encontrada")
	}
	if race.Status != "waiting" {
		return nil, errors.New("prova já iniciada")
	}
	now := time.Now()
	race.Status = "started"
	race.StartedAt = &now
	return race, nil
}

func (r *Registry) AllRaces() []*Race {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]*Race, 0, len(r.races))
	for _, race := range r.races {
		out = append(out, race)
	}
	return out
}

func (r *Registry) RaceByID(id string) (*Race, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	race, ok := r.races[id]
	return race, ok
}

// ─── Athlete methods ──────────────────────────────────────────────────────────

func (r *Registry) JoinRace(raceID, name, role string) (*AthleteView, error) {
	if strings.TrimSpace(name) == "" {
		name = "Participante"
	}
	if role != "bot" {
		role = "participant"
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	race, ok := r.races[raceID]
	if !ok {
		return nil, errors.New("prova não encontrada")
	}
	if len(race.Path) == 0 {
		return nil, errors.New("prova sem trajeto definido")
	}

	num := r.nextNo
	r.nextNo++

	athlete := Athlete{
		ID:     randomID("ath"),
		Name:   name,
		Number: num,
		Color:  pickColor(num),
		RaceID: raceID,
		Role:   role,
	}

	initial := Position{
		Latitude:  race.Path[0].Latitude,
		Longitude: race.Path[0].Longitude,
		Timestamp: time.Now(),
		Step:      0,
	}

	r.trackers[athlete.ID] = newTracker(athlete, initial)

	return &AthleteView{
		Athlete:      athlete,
		Position:     initial,
		Finished:     false,
		TotalTimeSec: 0,
		Waypoint:     1,
	}, nil
}

func (r *Registry) AthletesByRace(raceID string) []AthleteView {
	r.mu.RLock()
	defer r.mu.RUnlock()

	out := make([]AthleteView, 0)
	for _, t := range r.trackers {
		ath, pos, finished, total, wp, tele := t.snapshot()
		if ath.RaceID != raceID {
			continue
		}
		out = append(out, AthleteView{
			Athlete:      ath,
			Position:     pos,
			Finished:     finished,
			TotalTimeSec: total,
			Waypoint:     wp,
			Telemetry:    tele,
		})
	}
	return out
}

func (r *Registry) UpdatePosition(id string, p Position) bool {
	r.mu.RLock()
	t, ok := r.trackers[id]
	r.mu.RUnlock()
	if !ok {
		return false
	}

	t.mu.RLock()
	raceID := t.athlete.RaceID
	t.mu.RUnlock()

	r.mu.RLock()
	race, raceOK := r.races[raceID]
	r.mu.RUnlock()
	if !raceOK {
		return false
	}

	finished, total, wp, tele := t.updatePosition(p, race.Path, race.StartedAt, race.Status == "started")

	r.broadcastAthleteSSE(AthleteSSE{
		Type:         "athlete",
		AthleteID:    id,
		RaceID:       raceID,
		Position:     p,
		Finished:     finished,
		TotalTimeSec: total,
		Waypoint:     wp,
		Telemetry:    tele,
	})
	return true
}

// ─── Bot ─────────────────────────────────────────────────────────────────────

func (r *Registry) countBots(raceID string) int {
	r.mu.RLock()
	defer r.mu.RUnlock()
	n := 0
	for _, t := range r.trackers {
		t.mu.RLock()
		if t.athlete.RaceID == raceID && t.athlete.Role == "bot" {
			n++
		}
		t.mu.RUnlock()
	}
	return n
}

func (r *Registry) SpawnBot(raceID string) (*AthleteView, error) {
	n := r.countBots(raceID)
	name := fmt.Sprintf("🤖 Bot #%d", n+1)

	view, err := r.JoinRace(raceID, name, "bot")
	if err != nil {
		return nil, err
	}

	athleteID := view.ID
	speed := 3.8 + float64(n)*0.4 + rand.Float64()*0.4

	go func() {
		deadline := time.Now().Add(15 * time.Minute)
		for time.Now().Before(deadline) {
			r.mu.RLock()
			rc, exists := r.races[raceID]
			started := exists && rc.Status == "started"
			r.mu.RUnlock()
			if started {
				break
			}
			time.Sleep(300 * time.Millisecond)
		}

		r.mu.RLock()
		rc, ok := r.races[raceID]
		if !ok {
			r.mu.RUnlock()
			return
		}
		path := make([]GeoPoint, len(rc.Path))
		copy(path, rc.Path)
		r.mu.RUnlock()

		interval := 350 * time.Millisecond
		distPerStep := speed * interval.Seconds()
		totalDist := 0.0
		step := 0

		ticker := time.NewTicker(interval)
		defer ticker.Stop()

		for range ticker.C {
			totalDist += distPerStep
			lat, lon, done := posAtDist(path, totalDist)
			step++

			r.UpdatePosition(athleteID, Position{
				Latitude:  lat,
				Longitude: lon,
				Timestamp: time.Now(),
				Step:      step,
			})

			if done {
				return
			}
		}
	}()

	return view, nil
}

func posAtDist(path []GeoPoint, targetDist float64) (lat, lon float64, done bool) {
	cum := 0.0
	for i := 1; i < len(path); i++ {
		seg := distMeters(path[i-1].Latitude, path[i-1].Longitude, path[i].Latitude, path[i].Longitude)
		if seg == 0 {
			continue
		}
		if cum+seg >= targetDist {
			frac := (targetDist - cum) / seg
			return path[i-1].Latitude + frac*(path[i].Latitude-path[i-1].Latitude),
				path[i-1].Longitude + frac*(path[i].Longitude-path[i-1].Longitude),
				false
		}
		cum += seg
	}
	last := path[len(path)-1]
	return last.Latitude, last.Longitude, true
}

// ─── SSE pub/sub ─────────────────────────────────────────────────────────────

func (r *Registry) Subscribe() chan []byte {
	ch := make(chan []byte, 128)
	r.subsMu.Lock()
	r.clients[ch] = struct{}{}
	r.subsMu.Unlock()
	return ch
}

func (r *Registry) Unsubscribe(ch chan []byte) {
	r.subsMu.Lock()
	delete(r.clients, ch)
	r.subsMu.Unlock()
	close(ch)
}

func (r *Registry) broadcast(data []byte) {
	r.subsMu.Lock()
	defer r.subsMu.Unlock()
	for ch := range r.clients {
		select {
		case ch <- data:
		default:
		}
	}
}

func (r *Registry) broadcastAthleteSSE(u AthleteSSE) {
	b, _ := json.Marshal(u)
	r.broadcast(b)
}

func (r *Registry) broadcastRaceSSE(race *Race) {
	b, _ := json.Marshal(RaceSSE{Type: "race", Race: race})
	r.broadcast(b)
}

// ─── HTTP helpers ─────────────────────────────────────────────────────────────

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func cors(w http.ResponseWriter) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Header().Set("Access-Control-Allow-Headers", "Content-Type")
	w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
}

// ─── HTTP handlers ────────────────────────────────────────────────────────────

func (r *Registry) handleRacesRoot(w http.ResponseWriter, req *http.Request) {
	cors(w)
	if req.Method == http.MethodOptions {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	switch req.Method {
	case http.MethodGet:
		writeJSON(w, http.StatusOK, r.AllRaces())
	case http.MethodPost:
		var in struct {
			Name  string     `json:"name"`
			Color string     `json:"color"`
			Path  []GeoPoint `json:"path"`
		}
		if err := json.NewDecoder(req.Body).Decode(&in); err != nil {
			http.Error(w, "json inválido", http.StatusBadRequest)
			return
		}
		race, err := r.CreateRace(in.Name, in.Color, in.Path)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		writeJSON(w, http.StatusCreated, race)
	default:
		http.Error(w, "método não permitido", http.StatusMethodNotAllowed)
	}
}

func (r *Registry) handleRacesSub(w http.ResponseWriter, req *http.Request) {
	cors(w)
	if req.Method == http.MethodOptions {
		w.WriteHeader(http.StatusNoContent)
		return
	}

	rest := strings.TrimPrefix(req.URL.Path, "/api/races/")
	parts := strings.Split(strings.Trim(rest, "/"), "/")
	if len(parts) < 2 {
		http.NotFound(w, req)
		return
	}
	raceID, action := parts[0], parts[1]

	switch action {
	case "athletes":
		if req.Method != http.MethodGet {
			http.Error(w, "método não permitido", http.StatusMethodNotAllowed)
			return
		}
		if _, ok := r.RaceByID(raceID); !ok {
			http.NotFound(w, req)
			return
		}
		writeJSON(w, http.StatusOK, r.AthletesByRace(raceID))

	case "start":
		if req.Method != http.MethodPost {
			http.Error(w, "método não permitido", http.StatusMethodNotAllowed)
			return
		}
		race, err := r.StartRace(raceID)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		r.broadcastRaceSSE(race)
		writeJSON(w, http.StatusOK, race)

	case "bot":
		if req.Method != http.MethodPost {
			http.Error(w, "método não permitido", http.StatusMethodNotAllowed)
			return
		}
		view, err := r.SpawnBot(raceID)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		writeJSON(w, http.StatusCreated, view)

	case "join":
		if req.Method != http.MethodPost {
			http.Error(w, "método não permitido", http.StatusMethodNotAllowed)
			return
		}
		var in struct {
			Name string `json:"name"`
			Role string `json:"role"`
		}
		if err := json.NewDecoder(req.Body).Decode(&in); err != nil {
			http.Error(w, "json inválido", http.StatusBadRequest)
			return
		}
		view, err := r.JoinRace(raceID, in.Name, in.Role)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		writeJSON(w, http.StatusCreated, view)

	default:
		http.NotFound(w, req)
	}
}

func (r *Registry) handleAthletePosition(w http.ResponseWriter, req *http.Request) {
	cors(w)
	if req.Method == http.MethodOptions {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if req.Method != http.MethodPost {
		http.Error(w, "método não permitido", http.StatusMethodNotAllowed)
		return
	}

	rest := strings.TrimPrefix(req.URL.Path, "/api/athletes/")
	parts := strings.Split(strings.Trim(rest, "/"), "/")
	if len(parts) != 2 || parts[1] != "position" {
		http.NotFound(w, req)
		return
	}
	athleteID := parts[0]

	var in struct {
		Latitude  float64 `json:"latitude"`
		Longitude float64 `json:"longitude"`
	}
	if err := json.NewDecoder(req.Body).Decode(&in); err != nil {
		http.Error(w, "json inválido", http.StatusBadRequest)
		return
	}

	r.mu.RLock()
	t, ok := r.trackers[athleteID]
	r.mu.RUnlock()
	if !ok {
		http.NotFound(w, req)
		return
	}

	t.mu.RLock()
	step := t.pos.Step + 1
	t.mu.RUnlock()

	if !r.UpdatePosition(athleteID, Position{
		Latitude:  in.Latitude,
		Longitude: in.Longitude,
		Timestamp: time.Now(),
		Step:      step,
	}) {
		http.Error(w, "não foi possível atualizar posição", http.StatusBadRequest)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (r *Registry) handleStream(w http.ResponseWriter, req *http.Request) {
	cors(w)
	if req.Method == http.MethodOptions {
		w.WriteHeader(http.StatusNoContent)
		return
	}

	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming não suportado", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")

	ch := r.Subscribe()
	defer r.Unsubscribe(ch)

	ping := time.NewTicker(20 * time.Second)
	defer ping.Stop()

	for {
		select {
		case <-req.Context().Done():
			return
		case <-ping.C:
			fmt.Fprint(w, ": ping\n\n")
			flusher.Flush()
		case data := <-ch:
			fmt.Fprintf(w, "data: %s\n\n", data)
			flusher.Flush()
		}
	}
}

// ─── Haversine ───────────────────────────────────────────────────────────────

func distMeters(lat1, lon1, lat2, lon2 float64) float64 {
	dLat := (lat2 - lat1) * math.Pi / 180
	dLon := (lon2 - lon1) * math.Pi / 180
	a := math.Sin(dLat/2)*math.Sin(dLat/2) +
		math.Cos(lat1*math.Pi/180)*math.Cos(lat2*math.Pi/180)*
			math.Sin(dLon/2)*math.Sin(dLon/2)
	return earthRadiusMeters * 2 * math.Atan2(math.Sqrt(a), math.Sqrt(1-a))
}

// ─── Self-signed TLS certificate ─────────────────────────────────────────────

// localIPs collects all non-loopback IPv4 addresses on this machine.
func localIPs() []net.IP {
	var ips []net.IP
	ifaces, err := net.Interfaces()
	if err != nil {
		return ips
	}
	for _, iface := range ifaces {
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, addr := range addrs {
			var ip net.IP
			switch v := addr.(type) {
			case *net.IPNet:
				ip = v.IP
			case *net.IPAddr:
				ip = v.IP
			}
			if ip == nil || ip.IsLoopback() {
				continue
			}
			if ip4 := ip.To4(); ip4 != nil {
				ips = append(ips, ip4)
			}
		}
	}
	return ips
}

// generateSelfSignedCert creates an in-memory TLS certificate valid for
// localhost and all local IPv4 addresses. No files are written to disk.
func generateSelfSignedCert() (tls.Certificate, error) {
	key, err := rsa.GenerateKey(crand.Reader, 2048)
	if err != nil {
		return tls.Certificate{}, fmt.Errorf("gerar chave RSA: %w", err)
	}

	serial, err := crand.Int(crand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return tls.Certificate{}, fmt.Errorf("número serial: %w", err)
	}

	// Include all local IPs so the cert is valid from any device on the LAN.
	ips := []net.IP{net.ParseIP("127.0.0.1"), net.ParseIP("::1")}
	ips = append(ips, localIPs()...)

	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject: pkix.Name{
			Organization: []string{"AtletaTrack Dev"},
			CommonName:   "localhost",
		},
		DNSNames:              []string{"localhost"},
		IPAddresses:           ips,
		NotBefore:             time.Now().Add(-time.Minute),
		NotAfter:              time.Now().Add(10 * 365 * 24 * time.Hour), // 10 years
		KeyUsage:              x509.KeyUsageKeyEncipherment | x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
	}

	certDER, err := x509.CreateCertificate(crand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return tls.Certificate{}, fmt.Errorf("criar certificado: %w", err)
	}

	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certDER})
	keyPEM := pem.EncodeToMemory(&pem.Block{
		Type:  "RSA PRIVATE KEY",
		Bytes: x509.MarshalPKCS1PrivateKey(key),
	})

	return tls.X509KeyPair(certPEM, keyPEM)
}

// ─── Request logging ──────────────────────────────────────────────────────────

// statusRecorder captures the response status code so the access log can report it.
type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (r *statusRecorder) WriteHeader(code int) {
	r.status = code
	r.ResponseWriter.WriteHeader(code)
}

// requestLogger emits one structured line per HTTP request. The SSE stream and the
// high-frequency position endpoint are skipped so the log stays readable.
func requestLogger(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path == "/stream" || strings.HasSuffix(req.URL.Path, "/position") {
			next.ServeHTTP(w, req)
			return
		}
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(rec, req)
		slog.Info("http",
			"method", req.Method,
			"path", req.URL.Path,
			"status", rec.status,
			"dur", time.Since(start).Round(time.Millisecond).String(),
		)
	})
}

// ─── Startup banner ───────────────────────────────────────────────────────────

func printBanner(localAddrs []net.IP) {
	fmt.Println()
	fmt.Println("  AtletaTrack — cronometragem ao vivo")
	fmt.Println("  ─────────────────────────────────────────────────────")
	fmt.Println("  HTTPS pronto · certificado TLS self-signed gerado em memória")
	fmt.Println()
	fmt.Printf("  %-10s https://localhost:8443\n", "Local")
	for _, ip := range localAddrs {
		fmt.Printf("  %-10s https://%s:8443\n", "Rede", ip)
	}
	fmt.Printf("  %-10s http://:8080 → https://:8443\n", "Redirect")
	fmt.Println()
	fmt.Println(`  Abra o endereço de "Rede" no celular para usar o GPS.`)
	fmt.Println("  Pressione Ctrl+C para encerrar.")
	fmt.Println()
}

// ─── Main ─────────────────────────────────────────────────────────────────────

func main() {
	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{
		Level: slog.LevelInfo,
	})))

	reg := NewRegistry()

	mux := http.NewServeMux()
	mux.HandleFunc("/api/races", reg.handleRacesRoot)
	mux.HandleFunc("/api/races/", reg.handleRacesSub)
	mux.HandleFunc("/api/athletes/", reg.handleAthletePosition)
	mux.HandleFunc("/stream", reg.handleStream)
	mux.Handle("/", http.FileServer(http.Dir(".")))

	// Generate the self-signed TLS certificate in memory (no files on disk).
	cert, err := generateSelfSignedCert()
	if err != nil {
		slog.Error("falha ao gerar certificado TLS", "err", err)
		os.Exit(1)
	}

	tlsCfg := &tls.Config{
		Certificates: []tls.Certificate{cert},
		MinVersion:   tls.VersionTLS12,
	}

	// Redirect plain HTTP on :8080 to HTTPS on :8443.
	go func() {
		redirectMux := http.NewServeMux()
		redirectMux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
			host := r.Host
			if h, _, err := net.SplitHostPort(host); err == nil {
				host = net.JoinHostPort(h, "8443")
			} else {
				host = net.JoinHostPort(host, "8443")
			}
			http.Redirect(w, r, "https://"+host+r.RequestURI, http.StatusMovedPermanently)
		})
		if err := http.ListenAndServe(":8080", redirectMux); err != nil {
			slog.Error("servidor de redirecionamento HTTP encerrado", "err", err)
		}
	}()

	httpsServer := &http.Server{
		Addr:      ":8443",
		Handler:   requestLogger(mux),
		TLSConfig: tlsCfg,
	}

	printBanner(localIPs())

	if err := httpsServer.ListenAndServeTLS("", ""); err != nil {
		slog.Error("servidor HTTPS encerrado", "err", err)
		os.Exit(1)
	}
}
