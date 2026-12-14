package main

import (
	"context"
	_ "embed"
	"encoding/json"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

//go:embed index.html
var page []byte

type slot struct {
	ID        *int `json:"id_task"`
	Active    bool `json:"is_processing"`
	Processed int  `json:"n_prompt_tokens_processed"`
	Cached    int  `json:"n_prompt_tokens_cache"`
	Next      []struct {
		Decoded int `json:"n_decoded"`
	} `json:"next_token"`
}
type task struct {
	ID        int      `json:"id"`
	Input     int      `json:"input"`
	Total     int      `json:"total,omitempty"`
	Generated int      `json:"generated"`
	Speed     *float64 `json:"speed"`
}
type model struct {
	ID        string    `json:"id"`
	Device    string    `json:"device"`
	State     string    `json:"state"`
	Queue     *int      `json:"queue"`
	Active    *int      `json:"active"`
	Completed *uint64   `json:"completed"`
	Tasks     []task    `json:"tasks"`
	Sampled   time.Time `json:"sampled"`
}
type event struct {
	Time    time.Time `json:"time"`
	Source  string    `json:"source"`
	Level   string    `json:"level"`
	Message string    `json:"message"`
}
type snapshot struct {
	Version int       `json:"version"`
	Since   time.Time `json:"since"`
	Models  []model   `json:"models"`
	Events  []event   `json:"events"`
}
type source struct {
	id, device, base string
	current          model
	processStart     string
	count            uint64
	observed         bool
	totals           map[int]int
}
type collector struct {
	mu           sync.Mutex
	sources      []*source
	since        time.Time
	events       []event
	client       http.Client
	key          string
	access       *monitorAccess
	history      *logHistory
	forwardLevel string
}

func (c *collector) fetch(ctx context.Context, s *source, path string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.base+path, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.key)
	return c.client.Do(req)
}

func metric(data []byte, name string) *int {
	prefix := "llamacpp:" + name + " "
	for _, line := range strings.Split(string(data), "\n") {
		value, ok := strings.CutPrefix(line, prefix)
		if !ok {
			continue
		}
		n, err := strconv.Atoi(strings.TrimSpace(value))
		if err == nil && n >= 0 {
			return &n
		}
	}
	return nil
}

func (c *collector) sample(s *source) {
	m := model{ID: s.id, Device: s.device, State: "offline", Sampled: time.Now(), Tasks: []task{}}
	ctx, cancel := context.WithTimeout(context.Background(), 1700*time.Millisecond)
	defer cancel()
	health, err := c.fetch(ctx, s, "/health")
	var slots []slot
	var generation string
	if err == nil {
		health.Body.Close()
		switch health.StatusCode {
		case http.StatusOK:
			m.State = "ready"
			var wg sync.WaitGroup
			wg.Add(2)
			go func() {
				defer wg.Done()
				res, err := c.fetch(ctx, s, "/metrics")
				if err != nil {
					return
				}
				defer res.Body.Close()
				if res.StatusCode != http.StatusOK {
					return
				}
				data, err := io.ReadAll(io.LimitReader(res.Body, 64<<10))
				if err != nil {
					return
				}
				m.Queue = metric(data, "requests_deferred")
				m.Active = metric(data, "requests_processing")
				generation = res.Header.Get("Process-Start-Time-Unix")
			}()
			go func() {
				defer wg.Done()
				res, err := c.fetch(ctx, s, "/slots")
				if err != nil {
					return
				}
				defer res.Body.Close()
				if res.StatusCode == http.StatusOK {
					if json.NewDecoder(io.LimitReader(res.Body, 64<<10)).Decode(&slots) != nil {
						slots = nil
					}
				}
			}()
			wg.Wait()
		case http.StatusServiceUnavailable:
			m.State = "loading"
		default:
			m.State = "unavailable"
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if m.Active == nil && slots != nil {
		active := 0
		for _, row := range slots {
			if row.Active {
				active++
			}
		}
		m.Active = &active
	}
	for _, row := range slots {
		if !row.Active || row.ID == nil || *row.ID < 0 {
			continue
		}
		t := task{ID: *row.ID, Input: row.Processed + row.Cached, Total: s.totals[*row.ID]}
		if len(row.Next) > 0 {
			t.Generated = row.Next[0].Decoded
		}
		if t.Generated > 0 && generation == s.processStart {
			for _, last := range s.current.Tasks {
				if last.ID == t.ID && last.Generated > 0 && t.Generated >= last.Generated {
					elapsed := m.Sampled.Sub(s.current.Sampled).Seconds()
					if elapsed > 0 {
						speed := float64(t.Generated-last.Generated) / elapsed
						t.Speed = &speed
					}
				}
			}
		}
		m.Tasks = append(m.Tasks, t)
	}
	s.processStart = generation
	s.current = m
}

var syslogLine = regexp.MustCompile(`(?s)^<\d+>1 (\S+) \S+ llama-monitor-(gpu|cpu) \d+ llama-monitor-(?:gpu|cpu) - (.*)$`)
var logPrefix = regexp.MustCompile(`(?s)^(?:[\d.]+\s+)?([DIWE])\s+(.+)$`)
var taskFinished = regexp.MustCompile(`^slot\s+release:\s+id\s+\d+ \| task \d+ \| stop processing:`)
var newPrompt = regexp.MustCompile(`^slot\s+\S+:\s+id\s+\d+ \| task (\d+) \| new prompt, .*task\.n_tokens = (\d+)$`)

func (c *collector) ingest(line string) {
	match := syslogLine.FindStringSubmatch(strings.TrimRight(line, "\r\n"))
	if len(match) != 4 {
		return
	}
	stamp, err := time.Parse(time.RFC3339Nano, match[1])
	if err != nil {
		stamp = time.Now()
	}
	level := "other"
	msg := match[3]
	if prefixed := logPrefix.FindStringSubmatch(msg); prefixed != nil {
		level = map[string]string{"D": "debug", "I": "info", "W": "warn", "E": "error"}[prefixed[1]]
		msg = prefixed[2]
	}
	if c.history != nil {
		c.history.add(logLine{Time: stamp, Source: match[2], Level: level, Raw: match[3]})
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, s := range c.sources {
		if s.device != match[2] {
			continue
		}
		s.observed = true
		if parsed := newPrompt.FindStringSubmatch(msg); parsed != nil {
			id, e1 := strconv.Atoi(parsed[1])
			total, e2 := strconv.Atoi(parsed[2])
			if e1 != nil || e2 != nil {
				return
			}
			if len(s.totals) >= 128 {
				clear(s.totals)
			}
			s.totals[id] = total
			return
		}
		if taskFinished.MatchString(msg) {
			s.count++
			return
		}
		if level != "warn" && level != "error" {
			return
		}
		switch {
		case strings.Contains(msg, "need to evaluate at least 1 token"), strings.Contains(msg, "n_past was set to"):
			return
		case level == "warn" && strings.Contains(msg, "making room for prompt cache entry, removing oldest entry"):
			return
		case strings.Contains(msg, "available context size"), strings.Contains(msg, "exceeds the context"), strings.Contains(msg, "larger than the max context"):
			c.addEvent(s, level, "请求超过模型上下文限制")
		case strings.Contains(msg, "input (") && strings.Contains(msg, "too large to process"):
			c.addEvent(s, level, "输入超过单次处理的 token 上限")
		case strings.Contains(msg, "failed to decode"), strings.Contains(msg, "decode failed"):
			c.addEvent(s, level, "推理解码失败")
		case strings.Contains(msg, "failed to load"), strings.Contains(msg, "unable to load"):
			c.addEvent(s, level, "模型或运行组件加载失败")
		case strings.Contains(msg, "out of memory"), strings.Contains(msg, "failed to allocate"):
			c.addEvent(s, level, "运行内存分配失败")
		case strings.Contains(msg, "context checkpoint"):
			c.addEvent(s, level, "上下文检查点出现异常")
		default:
			c.addEvent(s, level, "llama-server 发出"+map[string]string{"warn": "警告", "error": "错误"}[level]+"，详情见容器日志")
		}
		return
	}
}

func (c *collector) addEvent(s *source, level, message string) {
	now := time.Now()
	for i := len(c.events) - 1; i >= 0 && now.Sub(c.events[i].Time) < 5*time.Second; i-- {
		e := c.events[i]
		if e.Source == s.device && e.Level == level && e.Message == message {
			return
		}
	}
	c.events = append(c.events, event{Time: now, Source: s.device, Level: level, Message: message})
	if len(c.events) > 40 {
		c.events = c.events[1:]
	}
}

func (c *collector) status(w http.ResponseWriter, r *http.Request) {
	data := snapshot{Version: 1, Since: c.since, Models: []model{}, Events: []event{}}
	c.mu.Lock()
	for _, e := range c.events {
		if c.forwardLevel != "off" && (e.Level == "error" || c.forwardLevel == "warn") {
			data.Events = append(data.Events, e)
		}
	}
	for _, s := range c.sources {
		m := s.current
		if s.observed {
			count := s.count
			m.Completed = &count
		}
		data.Models = append(data.Models, m)
	}
	c.mu.Unlock()
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	json.NewEncoder(w).Encode(data)
}

func (c *collector) listenLogs(conn net.PacketConn) {
	buf := make([]byte, 65535)
	for {
		n, _, err := conn.ReadFrom(buf)
		if err != nil {
			log.Printf("syslog receiver stopped: %v", err)
			return
		}
		c.ingest(string(buf[:n]))
	}
}

func main() {
	keyPath := os.Getenv("MONITOR_KEY_FILE")
	if keyPath == "" {
		keyPath = "/run/model-key"
	}
	key, err := os.ReadFile(keyPath)
	if err != nil || len(strings.TrimSpace(string(key))) == 0 {
		log.Fatal("model key unavailable")
	}
	host := os.Getenv("MONITOR_HOST")
	if net.ParseIP(host) == nil {
		log.Fatal("MONITOR_HOST must be a local IP address")
	}
	c := &collector{key: strings.TrimSpace(string(key)), since: time.Now(), client: http.Client{
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse },
	}}
	dir := os.Getenv("MONITOR_LOG_DIR")
	c.access, err = openAccess(dir, os.Getenv("MONITOR_SETUP_IP"))
	if err != nil {
		log.Fatal(err)
	}
	c.history = openHistory(dir)
	c.forwardLevel = loadForwardLevel(c.history.dir)
	go func() {
		ticker := time.NewTicker(time.Minute)
		defer ticker.Stop()
		for now := range ticker.C {
			c.history.mu.Lock()
			c.history.prune(now)
			c.history.mu.Unlock()
		}
	}()
	for _, fields := range [][3]string{
		{"GPU", "gpu", "18081"},
		{"CPU", "cpu", "18082"},
	} {
		prefix := "MONITOR_" + fields[0]
		base := strings.TrimSpace(os.Getenv(prefix + "_URL"))
		if base == "off" {
			continue
		}
		if base == "" {
			base = "http://" + net.JoinHostPort(host, fields[2])
		}
		parsed, err := url.Parse(base)
		if err != nil || parsed.Hostname() == "" || parsed.User != nil || parsed.RawQuery != "" ||
			parsed.Fragment != "" || (parsed.Scheme != "http" && parsed.Scheme != "https") {
			log.Fatalf("%s_URL must be a valid HTTP(S) server base URL", prefix)
		}
		name := strings.TrimSpace(os.Getenv(prefix + "_MODEL"))
		if name == "" {
			name = "llama-server · " + fields[0]
		}
		s := &source{id: name, device: fields[1], base: strings.TrimRight(base, "/"), totals: make(map[int]int)}
		s.current = model{ID: s.id, Device: s.device, State: "checking", Tasks: []task{}}
		c.sources = append(c.sources, s)
		go func() {
			ticker := time.NewTicker(2 * time.Second)
			defer ticker.Stop()
			for {
				c.sample(s)
				<-ticker.C
			}
		}()
	}
	if len(c.sources) == 0 {
		log.Fatal("configure at least one model server")
	}
	syslog := os.Getenv("MONITOR_SYSLOG_ADDR")
	if syslog == "" {
		syslog = "127.0.0.1:15142"
	}
	logHost, _, err := net.SplitHostPort(syslog)
	if err != nil || !net.ParseIP(logHost).IsLoopback() {
		log.Fatal("MONITOR_SYSLOG_ADDR must use a loopback address")
	}
	conn, err := net.ListenPacket("udp", syslog)
	if err != nil {
		log.Fatal(err)
	}
	defer conn.Close()
	go c.listenLogs(conn)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/status", c.status)
	mux.HandleFunc("GET /api/v1/access", c.access.state)
	mux.HandleFunc("POST /api/v1/access/setup", c.access.action("setup"))
	mux.HandleFunc("POST /api/v1/access/login", c.access.action("login"))
	mux.HandleFunc("POST /api/v1/access/change", c.access.action("change"))
	mux.HandleFunc("POST /api/v1/access/logout", c.access.logout)
	mux.HandleFunc("GET /api/v1/logs", c.logs)
	mux.HandleFunc("GET /api/v1/log-forwarding", c.forwarding)
	mux.HandleFunc("PUT /api/v1/log-forwarding", c.forwarding)
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Write(page)
	})
	port := os.Getenv("MONITOR_PORT")
	if port == "" {
		port = "18083"
	}
	server := http.Server{Addr: net.JoinHostPort(host, port), ReadHeaderTimeout: 3 * time.Second, WriteTimeout: 5 * time.Second,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("X-Content-Type-Options", "nosniff")
			mux.ServeHTTP(w, r)
		}),
	}
	log.Fatal(server.ListenAndServe())
}
