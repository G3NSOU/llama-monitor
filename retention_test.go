package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestRawHistoryAndForwarding(t *testing.T) {
	dir := t.TempDir()
	c := &collector{history: openHistory(dir), sources: []*source{{device: "gpu"}}, access: &monitorAccess{sessions: map[string]time.Time{"test-code": time.Now().Add(time.Hour)}}, forwardLevel: "error"}
	header := "<27>1 " + time.Now().UTC().Format(time.RFC3339Nano) + " fnos llama-monitor-gpu 345 llama-monitor-gpu - "
	c.ingest(header + "123.321 I srv update: one info message")
	c.ingest(header + "123.322 W srv alloc: - making room for prompt cache entry, removing oldest entry (size = 120 MiB)")
	c.ingest(header + "123.323 W srv x: another warning")
	c.ingest(header + "123.324 E srv send_error: failed to decode")
	c.ingest(header + "\tcontinuation content")
	if len(c.history.lines) != 5 || len(c.events) != 2 {
		t.Fatalf("raw=%d summaries=%d", len(c.history.lines), len(c.events))
	}
	r := httptest.NewRequest("GET", "/api/v1/logs?level=warn&format=jsonl", nil)
	out := httptest.NewRecorder()
	c.logs(out, r)
	if out.Code != http.StatusUnauthorized {
		t.Fatal("raw logs exposed without a code")
	}
	r.Header.Set("Authorization", "Bearer test-code")
	out = httptest.NewRecorder()
	c.logs(out, r)
	if !strings.Contains(out.Body.String(), "removing oldest entry") || strings.Contains(out.Body.String(), "one info message") {
		t.Fatal("raw level filter lost or disclosed an unrelated entry")
	}
	out = httptest.NewRecorder()
	c.status(out, httptest.NewRequest("GET", "/api/v1/status", nil))
	if strings.Contains(out.Body.String(), "警告") || strings.Contains(out.Body.String(), "failed to decode") || !strings.Contains(out.Body.String(), "推理解码失败") {
		t.Fatal("public API leaked raw logs or failed to apply the default")
	}
	change := httptest.NewRequest("PUT", "/api/v1/log-forwarding", strings.NewReader("{\"level\":\"warn\"}"))
	change.Header.Set("Authorization", "Bearer test-code")
	out = httptest.NewRecorder()
	c.forwarding(out, change)
	if out.Code != http.StatusOK || loadForwardLevel(dir) != "warn" {
		t.Fatal("forwarding preference was not saved")
	}
	if restore := openHistory(dir); len(restore.lines) != 5 {
		t.Fatal("rolling history was not recoverable")
	}
	c.history.file.Close()
}

func TestExpiredLogsAreRemoved(t *testing.T) {
	now := time.Now()
	h := openHistory("")
	h.add(logLine{Time: now.Add(-16 * time.Minute), Raw: "old"})
	h.add(logLine{Time: now.Add(-14 * time.Minute), Raw: "recent"})
	h.expire(now)
	if len(h.lines) != 1 || h.lines[0].Raw != "recent" {
		t.Fatal("rolling window was not enforced")
	}
}
