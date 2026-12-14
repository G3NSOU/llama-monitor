package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const retention = 15 * time.Minute
const historyLimit = 64 << 20

type logLine struct {
	Time   time.Time `json:"time"`
	Source string    `json:"source"`
	Level  string    `json:"level"`
	Raw    string    `json:"raw"`
}

type logHistory struct {
	mu          sync.Mutex
	lines       []logLine
	bytes       int
	capped      time.Time
	dir, minute string
	file        *os.File
	diskOK      bool
}

func openHistory(dir string) *logHistory {
	h := &logHistory{dir: dir}
	if dir == "" {
		return h
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		log.Printf("log archive: %v", err)
		return h
	}
	h.diskOK = true
	files, err := filepath.Glob(filepath.Join(dir, "logs-*.jsonl"))
	if err != nil {
		log.Printf("log archive: %v", err)
		return h
	}
	sort.Strings(files)
	for _, name := range files {
		if min, ok := archiveMinute(name); !ok || min.Add(time.Minute).Before(time.Now().Add(-retention)) {
			continue
		}
		f, err := os.Open(name)
		if err != nil {
			h.diskOK = false
			log.Printf("log archive: %v", err)
			continue
		}
		lines := bufio.NewScanner(f)
		lines.Buffer(make([]byte, 4096), 512<<10)
		for lines.Scan() {
			var row logLine
			if err := json.Unmarshal(lines.Bytes(), &row); err == nil && row.Time.After(time.Now().Add(-retention)) {
				h.remember(row, time.Now())
			}
		}
		if err := lines.Err(); err != nil {
			h.diskOK = false
			log.Printf("log archive: %v", err)
		}
		f.Close()
	}
	h.prune(time.Now())
	return h
}

func archiveMinute(name string) (time.Time, bool) {
	key := strings.TrimSuffix(strings.TrimPrefix(filepath.Base(name), "logs-"), ".jsonl")
	t, err := time.Parse("20060102T1504", key)
	return t, err == nil
}

func (h *logHistory) expire(now time.Time) {
	cut := now.Add(-retention)
	for len(h.lines) > 0 && h.lines[0].Time.Before(cut) {
		h.bytes -= len(h.lines[0].Raw) + 96
		h.lines[0] = logLine{}
		h.lines = h.lines[1:]
	}
}

func (h *logHistory) prune(now time.Time) {
	h.expire(now)
	if h.dir == "" {
		return
	}
	files, err := filepath.Glob(filepath.Join(h.dir, "logs-*.jsonl"))
	if err != nil {
		return
	}
	for _, name := range files {
		if min, ok := archiveMinute(name); ok && min.Add(time.Minute).Before(now.Add(-retention)) {
			if err := os.Remove(name); err != nil && !os.IsNotExist(err) {
				h.diskOK = false
			}
		}
	}
}

func (h *logHistory) remember(row logLine, now time.Time) {
	h.expire(now)
	h.lines = append(h.lines, row)
	h.bytes += len(row.Raw) + 96
	for h.bytes > historyLimit {
		h.bytes -= len(h.lines[0].Raw) + 96
		h.capped = h.lines[0].Time
		h.lines[0] = logLine{}
		h.lines = h.lines[1:]
	}
}

func (h *logHistory) add(row logLine) {
	now := time.Now()
	h.mu.Lock()
	defer h.mu.Unlock()
	h.remember(row, now)
	if h.dir == "" {
		return
	}
	minute := now.UTC().Format("20060102T1504")
	if minute != h.minute {
		if h.file != nil {
			h.file.Close()
			h.file = nil
		}
		h.minute = minute
		h.prune(now)
		f, err := os.OpenFile(filepath.Join(h.dir, "logs-"+minute+".jsonl"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
		if err != nil {
			h.diskOK = false
			log.Printf("log archive: %v", err)
			return
		}
		h.file = f
		h.diskOK = true
	}
	if h.file != nil {
		if err := json.NewEncoder(h.file).Encode(row); err != nil {
			h.diskOK = false
			log.Printf("log archive: %v", err)
			h.file.Close()
			h.file = nil
		}
	}
}

func minimumLogTime(now time.Time) time.Time { return now.Add(-retention) }

func (c *collector) logAuthorized(r *http.Request) bool {
	c.access.mu.Lock()
	defer c.access.mu.Unlock()
	return c.access.validSession(r)
}

func (c *collector) logs(w http.ResponseWriter, r *http.Request) {
	if !c.logAuthorized(r) {
		http.Error(w, "log access required", http.StatusUnauthorized)
		return
	}
	params := r.URL.Query()
	source, level, query := params.Get("source"), params.Get("level"), strings.ToLower(params.Get("q"))
	now := time.Now()
	start := minimumLogTime(now)
	c.history.mu.Lock()
	c.history.expire(now)
	rows := make([]logLine, 0)
	for _, row := range c.history.lines {
		if row.Time.Before(start) || (source != "" && row.Source != source) || (level != "" && row.Level != level) || (query != "" && !strings.Contains(strings.ToLower(row.Raw), query)) {
			continue
		}
		rows = append(rows, row)
	}
	capped := c.history.capped.After(start)
	disk := c.history.diskOK
	c.history.mu.Unlock()
	if params.Get("format") == "jsonl" {
		w.Header().Set("Content-Type", "application/x-ndjson; charset=utf-8")
		w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=llama-server-%s.jsonl", now.Format("20060102-150405")))
		enc := json.NewEncoder(w)
		for _, row := range rows {
			if enc.Encode(row) != nil {
				return
			}
		}
		return
	}
	page, _ := strconv.Atoi(params.Get("page"))
	if page < 0 || page > len(rows)/250 {
		page = 0
	}
	end := len(rows) - page*250
	begin := max(0, end-250)
	view := rows[begin:end]
	for a, b := 0, len(view)-1; a < b; a, b = a+1, b-1 {
		view[a], view[b] = view[b], view[a]
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	json.NewEncoder(w).Encode(struct {
		Rows   []logLine `json:"rows"`
		Total  int       `json:"total"`
		Page   int       `json:"page"`
		Disk   bool      `json:"disk"`
		Capped bool      `json:"capped"`
	}{view, len(rows), page, disk, capped})
}

func loadForwardLevel(dir string) string {
	if dir != "" {
		if raw, err := os.ReadFile(filepath.Join(dir, "forward-level")); err == nil {
			if level := strings.TrimSpace(string(raw)); level == "warn" || level == "off" {
				return level
			}
		}
	}
	return "error"
}

func (c *collector) forwarding(w http.ResponseWriter, r *http.Request) {
	if !c.logAuthorized(r) {
		http.Error(w, "log access required", http.StatusUnauthorized)
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if r.Method == http.MethodPut {
		var request struct{ Level string }
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 512)).Decode(&request); err != nil || (request.Level != "warn" && request.Level != "error" && request.Level != "off") {
			http.Error(w, "invalid log level", http.StatusBadRequest)
			return
		}
		if c.history.dir != "" {
			path := filepath.Join(c.history.dir, "forward-level")
			if err := os.WriteFile(path+".tmp", []byte(request.Level+"\n"), 0600); err != nil {
				http.Error(w, "could not save log level", http.StatusInternalServerError)
				return
			}
			if err := os.Rename(path+".tmp", path); err != nil {
				http.Error(w, "could not save log level", http.StatusInternalServerError)
				return
			}
		}
		c.forwardLevel = request.Level
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	json.NewEncoder(w).Encode(map[string]string{"level": c.forwardLevel})
}
