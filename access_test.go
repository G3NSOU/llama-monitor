package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestFirstSetupAndPasswordChange(t *testing.T) {
	dir := t.TempDir()
	a, err := openAccess(dir, "192.0.2.8")
	if err != nil {
		t.Fatal(err)
	}
	act := func(mode, body, ip, token string) (int, string) {
		req := httptest.NewRequest("POST", "/", strings.NewReader(body))
		req.RemoteAddr = ip + ":49362"
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		w := httptest.NewRecorder()
		a.action(mode)(w, req)
		var payload map[string]string
		json.Unmarshal(w.Body.Bytes(), &payload)
		return w.Code, payload["token"]
	}
	initial := "{\"password\":\"fixture-password\"}"
	if code, _ := act("setup", initial, "192.0.2.9", ""); code != http.StatusForbidden {
		t.Fatalf("setup from another device: %d", code)
	}
	if code, _ := act("login", initial, "192.0.2.8", ""); code != http.StatusUnauthorized {
		t.Fatalf("login before setup: %d", code)
	}
	code, token := act("setup", initial, "192.0.2.8", "")
	if code != http.StatusOK || token == "" {
		t.Fatalf("setup failed: %d", code)
	}
	if code, _ := act("setup", initial, "192.0.2.8", ""); code != http.StatusForbidden {
		t.Fatalf("second setup: %d", code)
	}
	change := "{\"current\":\"fixture-password\",\"password\":\"another-password\"}"
	code, newToken := act("change", change, "192.0.2.8", token)
	if code != http.StatusOK || newToken == "" || newToken == token {
		t.Fatalf("password change: %d", code)
	}
	if code, _ := act("change", change, "192.0.2.8", token); code != http.StatusUnauthorized {
		t.Fatalf("old session survived: %d", code)
	}
	a, err = openAccess(dir, "")
	if err != nil {
		t.Fatal(err)
	}
	if code, _ := act("login", "{\"password\":\"another-password\"}", "192.0.2.8", ""); code != http.StatusOK {
		t.Fatalf("password did not persist: %d", code)
	}
}
