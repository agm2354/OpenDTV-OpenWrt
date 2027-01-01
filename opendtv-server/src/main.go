package main

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	port        = "9981"
	dataDir     = "/etc/opendtv"
	maxChannels = 512
)

type channel struct {
	Physical  int    `json:"physical"`
	Frequency int    `json:"frequency_khz"`
	ServiceID int    `json:"service_id"`
	Number    string `json:"number"`
	Name      string `json:"name"`
	Provider  string `json:"provider"`
}

type event struct {
	Frequency int       `json:"frequency_khz"`
	ServiceID int       `json:"service_id"`
	EventID   int       `json:"event_id"`
	Name      string    `json:"name"`
	Text      string    `json:"text"`
	Start     time.Time `json:"start"`
	Duration  int       `json:"duration_seconds"`
}

type scanSchedule struct {
	Enabled   bool   `json:"enabled"`
	Frequency string `json:"frequency"`
	Time      string `json:"time"`
	Weekday   int    `json:"weekday"`
	Monthday  int    `json:"monthday"`
	LastRun   string `json:"last_run"`
}

type tuner struct {
	index     int
	mu        sync.Mutex
	present   bool
	frequency int
	scanning  bool
	worker    *muxWorker
	signal    string
	lastError string
}

type server struct {
	mu          sync.RWMutex
	saveMu      sync.Mutex
	channels    []channel
	events      map[string]event
	tuners      []*tuner
	scanRunning bool
	scanStatus  string
	lastStatus  string
	schedule    scanSchedule
}

func newServer() *server {
	s := &server{
		events:     make(map[string]event),
		scanStatus: "No scan has run yet.",
		lastStatus: "Waiting for tuner.",
		schedule:   scanSchedule{Frequency: "weekly", Time: "03:00", Weekday: 1, Monthday: 1},
	}
	s.load()
	return s
}

func (s *server) load() {
	var channels []channel
	if readJSON(filepath.Join(dataDir, "channels.json"), &channels) == nil {
		s.channels = channels
	}
	var events []event
	if readJSON(filepath.Join(dataDir, "epg.json"), &events) == nil {
		for _, item := range events {
			s.events[eventKey(item)] = item
		}
	}
	_ = readJSON(filepath.Join(dataDir, "schedule.json"), &s.schedule)
	if s.schedule.Frequency != "monthly" {
		s.schedule.Frequency = "weekly"
	}
	if !validTime(s.schedule.Time) {
		s.schedule.Time = "03:00"
	}
	if s.schedule.Weekday < 1 || s.schedule.Weekday > 7 {
		s.schedule.Weekday = 1
	}
	if s.schedule.Monthday < 1 || s.schedule.Monthday > 31 {
		s.schedule.Monthday = 1
	}
}

func readJSON(path string, out any) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, out)
}

func (s *server) save() error {
	s.saveMu.Lock()
	defer s.saveMu.Unlock()
	if err := os.MkdirAll(dataDir, 0755); err != nil {
		return err
	}
	s.mu.RLock()
	channels := append([]channel(nil), s.channels...)
	schedule := s.schedule
	events := make([]event, 0, len(s.events))
	for _, item := range s.events {
		events = append(events, item)
	}
	s.mu.RUnlock()
	if err := writeJSON(filepath.Join(dataDir, "channels.json"), channels); err != nil {
		return err
	}
	if err := writeJSON(filepath.Join(dataDir, "epg.json"), events); err != nil {
		return err
	}
	return writeJSON(filepath.Join(dataDir, "schedule.json"), schedule)
}

func writeJSON(path string, value any) error {
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func main() {
	s := newServer()
	go s.monitor()
	mux := http.NewServeMux()
	mux.HandleFunc("/", s.handlePage)
	mux.HandleFunc("/status.json", s.handleStatus)
	mux.HandleFunc("/scan", s.handleScan)
	mux.HandleFunc("/schedule", s.handleSchedule)
	mux.HandleFunc("/scan/status", s.handleScanStatus)
	mux.HandleFunc("/playlist.m3u", s.handlePlaylist)
	mux.HandleFunc("/epg.xml", s.handleEPG)
	mux.HandleFunc("/stream/", s.handleStream)
	log.Printf("OpenDTV OpenWrt server listening on :%s", port)
	if err := http.ListenAndServe(":"+port, mux); err != nil {
		log.Fatal(err)
	}
}

func (s *server) monitor() {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	lastSave := time.Now()
	for range ticker.C {
		s.discover()
		s.checkSchedule()
		if time.Since(lastSave) >= time.Minute {
			if err := s.save(); err != nil {
				log.Printf("save server state: %v", err)
			}
			lastSave = time.Now()
		}
	}
}

func (s *server) discover() {
	output, err := exec.Command("stick-cli", "list").Output()
	found := 0
	if err == nil {
		for _, line := range strings.Split(string(output), "\n") {
			if strings.Contains(line, "048d:275a") || strings.Contains(line, "048d:e275") {
				found++
			}
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if found == 0 {
		for _, item := range s.tuners {
			item.mu.Lock()
			item.present = false
			item.mu.Unlock()
		}
		s.lastStatus = "No tuner available. Connect an IT9175 tuner and verify USB access."
		return
	}
	next := make([]*tuner, found)
	for i := range next {
		if i < len(s.tuners) && s.tuners[i] != nil {
			next[i] = s.tuners[i]
		} else {
			next[i] = &tuner{index: i}
		}
		next[i].mu.Lock()
		next[i].present = true
		next[i].lastError = ""
		next[i].mu.Unlock()
	}
	s.tuners = next
	s.lastStatus = fmt.Sprintf("%d tuner(s) detected.", found)
}

func (s *server) idleTuner() *tuner {
	s.mu.RLock()
	tuners := append([]*tuner(nil), s.tuners...)
	s.mu.RUnlock()
	for _, item := range tuners {
		item.mu.Lock()
		idle := item.present && item.frequency == 0 && !item.scanning && item.worker == nil
		item.mu.Unlock()
		if idle {
			return item
		}
	}
	return nil
}

func (s *server) handleScan(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST required", http.StatusMethodNotAllowed)
		return
	}
	if !s.startScan() {
		http.Error(w, s.scanMessage(), http.StatusConflict)
		return
	}
	w.WriteHeader(http.StatusAccepted)
	_, _ = io.WriteString(w, "Full channel scan started.\n")
}

func (s *server) startScan() bool {
	s.mu.Lock()
	if s.scanRunning {
		s.mu.Unlock()
		return false
	}
	s.scanRunning = true
	s.scanStatus = "Waiting for an idle tuner to scan."
	s.mu.Unlock()
	go s.runScan()
	return true
}

func (s *server) runScan() {
	defer func() {
		s.mu.Lock()
		s.scanRunning = false
		s.mu.Unlock()
	}()
	device := s.reserveIdleTuner()
	if device == nil {
		s.setScanStatus("No idle tuner is available; existing channels were kept.")
		return
	}
	defer func() {
		device.mu.Lock()
		device.scanning = false
		device.mu.Unlock()
	}()

	s.setScanStatus("Scanning UHF channels 14-51.")
	cmd := exec.Command("stick-cli", "scan", "--from", "14", "--to", "51", "--tsv")
	cmd.Env = append(os.Environ(), fmt.Sprintf("STICK_DEVICE_INDEX=%d", device.index))
	var stderr strings.Builder
	cmd.Stderr = &stderr
	output, err := cmd.Output()
	if err != nil {
		s.setScanStatus("Scan failed: " + strings.TrimSpace(stderr.String()))
		return
	}

	channels := parseChannels(output)
	if len(channels) == 0 {
		s.setScanStatus("No channels found; existing lineup was kept.")
		return
	}
	s.setScanStatus(fmt.Sprintf("Found %d channel(s); collecting broadcast guide data.", len(channels)))
	s.collectEPG(device, channels)
	s.mu.Lock()
	s.channels = channels
	s.mu.Unlock()
	if err := s.save(); err != nil {
		s.setScanStatus(fmt.Sprintf("Scan found %d channels but saving failed: %v", len(channels), err))
		return
	}
	s.setScanStatus(fmt.Sprintf("Scan finished. Found %d channel(s).", len(channels)))
}

func (s *server) reserveIdleTuner() *tuner {
	s.mu.RLock()
	tuners := append([]*tuner(nil), s.tuners...)
	s.mu.RUnlock()
	for _, item := range tuners {
		item.mu.Lock()
		if item.present && item.frequency == 0 && !item.scanning && item.worker == nil {
			item.scanning = true
			item.mu.Unlock()
			return item
		}
		item.mu.Unlock()
	}
	return nil
}

func parseChannels(output []byte) []channel {
	var result []channel
	for _, line := range strings.Split(strings.TrimSpace(string(output)), "\n") {
		fields := strings.Split(line, "\t")
		if len(fields) != 6 {
			continue
		}
		physical, e1 := strconv.Atoi(fields[0])
		frequency, e2 := strconv.Atoi(fields[1])
		serviceID, e3 := strconv.Atoi(fields[2])
		if e1 != nil || e2 != nil || e3 != nil || len(result) >= maxChannels {
			continue
		}
		result = append(result, channel{
			Physical: physical, Frequency: frequency, ServiceID: serviceID,
			Number: fields[3], Name: fields[4], Provider: fields[5],
		})
	}
	return result
}

func (s *server) collectEPG(device *tuner, channels []channel) {
	frequencies := make(map[int]bool)
	for _, c := range channels {
		frequencies[c.Frequency] = true
	}
	for frequency := range frequencies {
		cmd := exec.Command("stick-cli", "tune", strconv.Itoa(frequency), "--seconds", "5", "-o", "-")
		cmd.Env = append(os.Environ(), fmt.Sprintf("STICK_DEVICE_INDEX=%d", device.index))
		stdout, err := cmd.StdoutPipe()
		if err != nil {
			continue
		}
		cmd.Stderr = io.Discard
		if cmd.Start() != nil {
			continue
		}
		processor := newTSProcessor()
		_ = processor.Read(stdout, func(_ map[int][]byte, items []event) {
			for _, item := range items {
				item.Frequency = frequency
			}
			s.addEvents(items)
		})
		_ = cmd.Wait()
	}
}

func (s *server) checkSchedule() {
	now := time.Now()
	s.mu.Lock()
	if !s.schedule.Enabled || !s.schedule.due(now) ||
		s.schedule.LastRun == now.Format("20060102") || s.scanRunning {
		s.mu.Unlock()
		return
	}
	s.schedule.LastRun = now.Format("20060102")
	s.scanRunning = true
	s.scanStatus = "Waiting for an idle tuner to scan."
	s.mu.Unlock()
	go s.runScan()
	_ = s.save()
}

func (schedule scanSchedule) due(now time.Time) bool {
	if !validTime(schedule.Time) {
		return false
	}
	hour, _ := strconv.Atoi(schedule.Time[:2])
	minute, _ := strconv.Atoi(schedule.Time[3:])
	if now.Hour() < hour || now.Hour() == hour && now.Minute() < minute {
		return false
	}
	if schedule.Frequency == "weekly" && int(now.Weekday())+1 != schedule.Weekday {
		return false
	}
	if schedule.Frequency == "monthly" {
		lastDay := time.Date(now.Year(), now.Month()+1, 0, 0, 0, 0, 0, now.Location()).Day()
		if now.Day() != minInt(schedule.Monthday, lastDay) {
			return false
		}
	}
	return schedule.Frequency == "weekly" || schedule.Frequency == "monthly"
}

func validTime(value string) bool {
	parsed, err := time.Parse("15:04", value)
	return err == nil && parsed.Format("15:04") == value
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func (s *server) handleSchedule(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST required", http.StatusMethodNotAllowed)
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, "Invalid form data", http.StatusBadRequest)
		return
	}
	frequency := r.FormValue("frequency")
	timeValue := r.FormValue("time")
	weekday, errDay := strconv.Atoi(r.FormValue("weekday"))
	monthday, errMonth := strconv.Atoi(r.FormValue("monthday"))
	if (frequency != "weekly" && frequency != "monthly") || !validTime(timeValue) ||
		errDay != nil || weekday < 1 || weekday > 7 || errMonth != nil || monthday < 1 || monthday > 31 {
		http.Error(w, "Choose a weekly or monthly schedule with valid day and time.", http.StatusBadRequest)
		return
	}
	s.mu.Lock()
	s.schedule = scanSchedule{
		Enabled: r.FormValue("enabled") == "1", Frequency: frequency,
		Time: timeValue, Weekday: weekday, Monthday: monthday, LastRun: s.schedule.LastRun,
	}
	s.mu.Unlock()
	if err := s.save(); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	_, _ = io.WriteString(w, "Scan schedule saved.\n")
}

func (s *server) handlePage(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = io.WriteString(w, dashboard)
}

func (s *server) handleStatus(w http.ResponseWriter, _ *http.Request) {
	s.mu.RLock()
	status := map[string]any{
		"message": s.lastStatus, "channels": append([]channel{}, s.channels...), "scanRunning": s.scanRunning,
		"scanStatus": s.scanStatus, "schedule": s.schedule,
	}
	tuners := append([]*tuner(nil), s.tuners...)
	s.mu.RUnlock()
	status["tuners"], status["streams"] = snapshotTuners(tuners)
	writeJSONResponse(w, status)
}

func snapshotTuners(tuners []*tuner) ([]map[string]any, int) {
	result := make([]map[string]any, 0, len(tuners))
	streams := 0
	for _, item := range tuners {
		item.mu.Lock()
		if !item.present {
			item.mu.Unlock()
			continue
		}
		state := "idle"
		if item.scanning {
			state = "scanning"
		} else if item.worker != nil {
			state = "streaming"
			streams += item.worker.subscriberCount()
		}
		result = append(result, map[string]any{
			"index": item.index, "state": state, "frequencyKhz": item.frequency,
			"signal": item.signal, "error": item.lastError,
		})
		item.mu.Unlock()
	}
	return result, streams
}

func writeJSONResponse(w http.ResponseWriter, value any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	if err := json.NewEncoder(w).Encode(value); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
	}
}

func (s *server) handlePlaylist(w http.ResponseWriter, r *http.Request) {
	s.mu.RLock()
	channels := append([]channel(nil), s.channels...)
	s.mu.RUnlock()
	w.Header().Set("Content-Type", "audio/x-mpegurl; charset=utf-8")
	_, _ = io.WriteString(w, "#EXTM3U\n")
	for _, item := range channels {
		name := strings.ReplaceAll(strings.ReplaceAll(item.Name, "\r", " "), "\n", " ")
		fmt.Fprintf(w, "#EXTINF:-1 tvg-id=\"%d-%d\" tvg-name=\"%s\" tvg-chno=\"%s\",%s\n",
			item.ServiceID, item.Frequency, m3u(item.Name), m3u(item.Number), name)
		fmt.Fprintf(w, "http://%s/stream/%d/%d.ts\n", r.Host, item.Frequency, item.ServiceID)
	}
}

func (s *server) handleEPG(w http.ResponseWriter, _ *http.Request) {
	s.mu.RLock()
	events := make([]event, 0, len(s.events))
	for _, item := range s.events {
		events = append(events, item)
	}
	channels := append([]channel(nil), s.channels...)
	s.mu.RUnlock()
	channelNames := make(map[string]string)
	for _, item := range channels {
		channelNames[fmt.Sprintf("%d-%d", item.ServiceID, item.Frequency)] = item.Name
	}
	type programme struct {
		Start string `xml:"start,attr"`
		Stop  string `xml:"stop,attr"`
		ID    string `xml:"channel,attr"`
		Title string `xml:"title"`
		Desc  string `xml:"desc,omitempty"`
	}
	type xmlChannel struct {
		ID   string `xml:"id,attr"`
		Name string `xml:"display-name"`
	}
	type tv struct {
		XMLName    xml.Name     `xml:"tv"`
		Channels   []xmlChannel `xml:"channel"`
		Programmes []programme  `xml:"programme"`
	}
	document := tv{}
	for key, name := range channelNames {
		document.Channels = append(document.Channels, xmlChannel{ID: key, Name: name})
	}
	for _, item := range events {
		key := fmt.Sprintf("%d-%d", item.ServiceID, item.Frequency)
		if _, ok := channelNames[key]; !ok || item.Name == "" || item.Start.IsZero() {
			continue
		}
		document.Programmes = append(document.Programmes, programme{
			Start: xmlTime(item.Start), Stop: xmlTime(item.Start.Add(time.Duration(item.Duration) * time.Second)),
			ID: key, Title: item.Name, Desc: item.Text,
		})
	}
	w.Header().Set("Content-Type", "application/xml; charset=utf-8")
	_, _ = io.WriteString(w, xml.Header)
	if err := xml.NewEncoder(w).Encode(document); err != nil {
		log.Printf("encode XMLTV: %v", err)
	}
}

func xmlTime(value time.Time) string {
	return value.Local().Format("20060102150405 -0700")
}

func (s *server) handleStream(w http.ResponseWriter, r *http.Request) {
	parts := strings.Split(strings.Trim(strings.TrimPrefix(r.URL.Path, "/stream/"), "/"), "/")
	if len(parts) != 2 || !strings.HasSuffix(parts[1], ".ts") {
		http.NotFound(w, r)
		return
	}
	frequency, err1 := strconv.Atoi(parts[0])
	serviceText := strings.TrimSuffix(parts[1], ".ts")
	serviceID, err2 := strconv.Atoi(serviceText)
	if err1 != nil || err2 != nil {
		http.Error(w, "Invalid stream address", http.StatusBadRequest)
		return
	}
	s.mu.RLock()
	found := false
	for _, item := range s.channels {
		if item.Frequency == frequency && item.ServiceID == serviceID {
			found = true
			break
		}
	}
	s.mu.RUnlock()
	if !found {
		http.Error(w, "Unknown channel; scan the lineup first.", http.StatusNotFound)
		return
	}
	started := false
	retry := time.NewTicker(2 * time.Second)
	defer retry.Stop()
	for {
		stream, remove, err := s.subscribe(r.Context(), frequency, serviceID)
		if err != nil {
			if !started {
				http.Error(w, err.Error(), http.StatusServiceUnavailable)
				return
			}
		} else {
			if !started {
				w.Header().Set("Content-Type", "video/mp2t")
				w.Header().Set("Cache-Control", "no-cache")
				started = true
			}
			if !s.relayStream(w, r, stream, remove) {
				return
			}
		}
		select {
		case <-r.Context().Done():
			return
		case <-retry.C:
		}
	}
}

func (s *server) relayStream(w http.ResponseWriter, r *http.Request, stream <-chan []byte, remove func()) bool {
	defer remove()
	flusher, _ := w.(http.Flusher)
	for {
		select {
		case <-r.Context().Done():
			return false
		case data, ok := <-stream:
			if !ok {
				return true
			}
			if _, err := w.Write(data); err != nil {
				return false
			}
			if flusher != nil {
				flusher.Flush()
			}
		}
	}
}

func (s *server) subscribe(ctx context.Context, frequency, serviceID int) (<-chan []byte, func(), error) {
	s.mu.RLock()
	tuners := append([]*tuner(nil), s.tuners...)
	s.mu.RUnlock()
	for _, item := range tuners {
		item.mu.Lock()
		if item.present && item.frequency == frequency && item.worker != nil {
			worker := item.worker
			stream, remove, err := worker.add(serviceID)
			item.mu.Unlock()
			return stream, remove, err
		}
		item.mu.Unlock()
	}
	for _, item := range tuners {
		item.mu.Lock()
		if !item.present || item.frequency != 0 || item.scanning || item.worker != nil {
			item.mu.Unlock()
			continue
		}
		item.frequency = frequency
		worker, err := startMux(item, frequency, func(runErr error) {
			item.mu.Lock()
			if runErr != nil {
				item.lastError = runErr.Error()
			} else {
				item.lastError = ""
			}
			if item.worker != nil && item.worker.isDone() {
				item.worker = nil
				item.frequency = 0
			}
			item.mu.Unlock()
		})
		if err != nil {
			item.frequency = 0
			item.lastError = err.Error()
			item.mu.Unlock()
			continue
		}
		worker.onEvents = func(events []event) {
			for i := range events {
				events[i].Frequency = frequency
			}
			s.addEvents(events)
		}
		item.signal = "Waiting for tuner lock."
		item.lastError = ""
		worker.onSignal = func(value string) {
			item.mu.Lock()
			item.signal = value
			item.mu.Unlock()
		}
		item.worker = worker
		stream, remove, err := worker.add(serviceID)
		item.mu.Unlock()
		go worker.run()
		if err == nil {
			go func() {
				select {
				case <-ctx.Done():
					remove()
				case <-worker.finished:
				}
			}()
		}
		return stream, remove, err
	}
	return nil, nil, errors.New("no idle tuner is available for this multiplex")
}

func (s *server) setScanStatus(value string) {
	s.mu.Lock()
	s.scanStatus = value
	s.mu.Unlock()
}

func (s *server) scanMessage() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.scanStatus
}

func (s *server) addEvents(events []event) {
	s.mu.Lock()
	now := time.Now()
	for key, item := range s.events {
		if item.Start.Add(time.Duration(item.Duration) * time.Second).Before(now.Add(-24 * time.Hour)) {
			delete(s.events, key)
		}
	}
	for _, item := range events {
		if !item.Start.IsZero() && !item.Start.Add(time.Duration(item.Duration)*time.Second).Before(now.Add(-24*time.Hour)) {
			s.events[eventKey(item)] = item
		}
	}
	s.mu.Unlock()
}

func eventKey(item event) string {
	return fmt.Sprintf("%d/%d/%d/%d", item.Frequency, item.ServiceID, item.EventID, item.Start.Unix())
}

func (s *server) handleScanStatus(w http.ResponseWriter, _ *http.Request) {
	s.mu.RLock()
	status := s.scanStatus
	s.mu.RUnlock()
	_, _ = io.WriteString(w, status)
}

func m3u(value string) string {
	value = strings.ReplaceAll(value, "\"", "'")
	return strings.NewReplacer("\r", " ", "\n", " ").Replace(value)
}

var dashboard = `<!doctype html><html><head><meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<title>OpenDTV TV server</title><style>
body{font:16px sans-serif;max-width:900px;margin:2em auto;padding:0 1em;color:#202124;background:#f7f9fc}
a{color:#1769aa}.card{background:#fff;border:1px solid #d9e0e8;border-radius:8px;padding:1em;margin:.7em 0}
.stats,.grid{display:grid;grid-template-columns:repeat(auto-fit,minmax(180px,1fr));gap:.7em}
button,input,select{font:inherit;padding:.5em;margin:.3em 0}.muted{color:#5f6368}
</style></head><body><h1>OpenDTV TV server</h1>
<p id="message" class="card">Connecting to tuner status…</p>
<div class="stats"><div class="card"><b id="tuner-count">0</b> tuner(s)</div>
<div class="card"><b id="streams">0</b> active service streams</div>
<div class="card"><b id="channel-count">0</b> saved channels</div></div>
<h2>Server links</h2><ul><li><a href="/playlist.m3u">M3U playlist</a></li>
<li><a href="/epg.xml">XMLTV guide</a></li><li><a href="/status.json">JSON status</a></li></ul>
<section class="card"><h2>Channel scan</h2><p id="scan-status">No scan has run yet.</p>
<button id="scan" type="button">Scan channels now</button>
<form id="schedule"><label><input type="checkbox" name="enabled" value="1"> Enable recurring scan</label><br>
<label>Repeat <select name="frequency" id="frequency"><option value="weekly">Weekly</option><option value="monthly">Monthly</option></select></label>
<label id="weekday">Weekday <select name="weekday"><option value="1">Sunday</option><option value="2">Monday</option>
<option value="3">Tuesday</option><option value="4">Wednesday</option><option value="5">Thursday</option>
<option value="6">Friday</option><option value="7">Saturday</option></select></label>
<label id="monthday" hidden>Day of month <select name="monthday">` + monthDayOptions() + `</select></label>
<label>Local time <input name="time" type="time" value="03:00" required></label>
<button type="submit">Save schedule</button></form>
<p class="muted">Monthly dates beyond a month's end run on its last day. Scans need an idle tuner; the server must remain running.</p></section>
<h2>Tuners</h2><ul id="tuner-list"></ul>
<h2>Channels</h2><label>Filter <input id="filter" type="search" placeholder="Channel name or number"></label>
<ul id="channels"></ul><p class="muted">This HTTP server has no authentication or encryption. Use it only on a trusted LAN.</p>
<script>
const frequency=document.getElementById('frequency');
function updateSchedule(){const monthly=frequency.value==='monthly';document.getElementById('weekday').hidden=monthly;document.getElementById('monthday').hidden=!monthly;}
frequency.addEventListener('change',updateSchedule);updateSchedule();
document.getElementById('scan').onclick=async()=>{const r=await fetch('/scan',{method:'POST'});document.getElementById('scan-status').textContent=await r.text();refresh();};
document.getElementById('schedule').onsubmit=async e=>{e.preventDefault();const r=await fetch('/schedule',{method:'POST',body:new URLSearchParams(new FormData(e.target))});document.getElementById('scan-status').textContent=await r.text();refresh();};
document.getElementById('filter').oninput=e=>{const q=e.target.value.toLowerCase();document.querySelectorAll('#channels li').forEach(x=>x.hidden=!x.textContent.toLowerCase().includes(q));};
let scheduleLoaded=false;
async function refresh(){try{const s=await fetch('/status.json').then(r=>r.json());document.getElementById('message').textContent=s.message;document.getElementById('channel-count').textContent=s.channels.length;document.getElementById('tuner-count').textContent=s.tuners.length;document.getElementById('streams').textContent=s.streams;document.getElementById('scan-status').textContent=s.scanStatus;
if(!scheduleLoaded){const f=document.getElementById('schedule');f.elements.enabled.checked=s.schedule.enabled;f.elements.frequency.value=s.schedule.frequency;f.elements.weekday.value=s.schedule.weekday;f.elements.monthday.value=s.schedule.monthday;f.elements.time.value=s.schedule.time;scheduleLoaded=true;updateSchedule();}
const list=document.getElementById('tuner-list');list.replaceChildren();s.tuners.forEach(t=>{const x=document.createElement('li');x.className='card';x.textContent='Tuner '+t.index+' — '+t.state+(t.frequencyKhz?' · '+t.frequencyKhz+' kHz':'')+(t.signal?' · '+t.signal:'')+(t.error?' · '+t.error:'');list.append(x);});
const c=document.getElementById('channels');c.replaceChildren();s.channels.forEach(ch=>{const x=document.createElement('li');x.innerHTML='<a href="/stream/'+ch.frequency_khz+'/'+ch.service_id+'.ts"></a> — '+ch.frequency_khz+' kHz';x.querySelector('a').textContent=(ch.number?ch.number+' ':'')+ch.name;c.append(x);});
}catch(e){document.getElementById('message').textContent='Could not refresh server status';}}
refresh();setInterval(refresh,3000);
</script></body></html>`

func monthDayOptions() string {
	var options strings.Builder
	for day := 1; day <= 31; day++ {
		fmt.Fprintf(&options, "<option value=\"%d\">%d</option>", day, day)
	}
	return options.String()
}
