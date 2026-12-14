package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestObservesInferenceWithoutPublishingRawLogs(t *testing.T) {
	c := &collector{since: time.Now(), sources: []*source{
		{device: "gpu", totals: make(map[int]int)},
		{device: "cpu", totals: make(map[int]int)},
	}}
	send := func(device, line string) {
		c.ingest(fmt.Sprintf("<30>1 2026-12-11T02:20:05.123456+08:00 fnos llama-monitor-%s 225 llama-monitor-%s - 2.12.171.771 %s", device, device, line))
	}
	send("gpu", "I slot   operator(): id  0 | task 27 | new prompt, n_ctx_slot = 16384, n_keep = 0, task.n_tokens = 501")
	send("gpu", "I srv  log_server_r: done request: GET /slots 192.0.2.4 200")
	send("gpu", "I slot      release: id  0 | task 27 | stop processing: n_tokens = 501, truncated = 0")
	send("cpu", "I slot      release: id  0 | task 28 | stop processing: n_tokens = 3, truncated = 0")
	send("cpu", "E srv   send_error: task id = 30, error: input (4097 tokens) is too large to process")
	send("gpu", "E unclassified error contains private test input")
	send("gpu", "E unclassified error contains other private test input")
	if c.sources[0].totals[27] != 501 || c.sources[0].count != 1 || c.sources[1].count != 1 || len(c.events) != 2 {
		t.Fatalf("unexpected aggregation: totals=%v, gpu=%d, cpu=%d, events=%d",
			c.sources[0].totals, c.sources[0].count, c.sources[1].count, len(c.events))
	}
	resp := httptest.NewRecorder()
	c.status(resp, httptest.NewRequest("GET", "/api/v1/status", nil))
	if strings.Contains(resp.Body.String(), "private") || strings.Contains(resp.Body.String(), "192.0.2.4") {
		t.Fatal("status published raw log data")
	}
}

func TestMetricKeepsMissingDistinctFromZero(t *testing.T) {
	m := []byte("# TYPE llamacpp:requests_deferred gauge\nllamacpp:requests_deferred 0\n")
	if n := metric(m, "requests_deferred"); n == nil || *n != 0 {
		t.Fatal("missing zero queue")
	}
	if n := metric(m, "requests_processing"); n != nil {
		t.Fatal("missing data should be absent")
	}
}

func TestSampleSeparatesPrefillAndGeneration(t *testing.T) {
	processed, decoded := 120, 0
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-token" {
			t.Error("missing upstream authentication")
		}
		switch r.URL.Path {
		case "/health":
			w.WriteHeader(http.StatusOK)
		case "/metrics":
			w.Header().Set("Process-Start-Time-Unix", "123")
			fmt.Fprint(w, "llamacpp:requests_deferred 2\nllamacpp:requests_processing 1\n")
		case "/slots":
			fmt.Fprintf(w, `[{"id_task":27,"is_processing":true,"n_prompt_tokens_processed":%d,"n_prompt_tokens_cache":40,"next_token":[{"n_decoded":%d}]},{"id_task":9,"is_processing":false}]`, processed, decoded)
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()
	s := &source{id: "test", device: "gpu", base: upstream.URL, totals: map[int]int{27: 500}}
	c := &collector{key: "test-token"}
	c.sample(s)
	m := s.current
	if m.State != "ready" || m.Queue == nil || *m.Queue != 2 || len(m.Tasks) != 1 ||
		m.Tasks[0].Input != 160 || m.Tasks[0].Total != 500 || m.Tasks[0].Speed != nil {
		t.Fatalf("unexpected prefill sample: %+v", m)
	}
	processed, decoded = 460, 3
	c.sample(s)
	if s.current.Tasks[0].Speed != nil {
		t.Fatal("first generation sample produced a speed")
	}
	s.current.Sampled = s.current.Sampled.Add(-time.Second)
	decoded = 13
	c.sample(s)
	if task := s.current.Tasks[0]; task.Generated != 13 || task.Speed == nil || *task.Speed < 1 || *task.Speed > 10 {
		t.Fatalf("unexpected generation sample: %+v", task)
	}
}
