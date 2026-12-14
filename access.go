package main

import (
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

type passwordRecord struct {
	Salt []byte
	Hash []byte
}

type monitorAccess struct {
	mu       sync.Mutex
	path     string
	setupIP  net.IP
	password passwordRecord
	sessions map[string]time.Time
	failures map[string]time.Time
}

func openAccess(dir, setupIP string) (*monitorAccess, error) {
	if dir == "" {
		return nil, errors.New("MONITOR_LOG_DIR must point to a persistent directory")
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	a := &monitorAccess{path: filepath.Join(dir, "password.json"), setupIP: net.ParseIP(setupIP), sessions: map[string]time.Time{}, failures: map[string]time.Time{}}
	raw, err := os.ReadFile(a.path)
	if os.IsNotExist(err) && a.setupIP != nil {
		return a, nil
	}
	if err != nil {
		return nil, err
	}
	if json.Unmarshal(raw, &a.password) != nil || len(a.password.Salt) != 16 || len(a.password.Hash) != 32 {
		return nil, errors.New("invalid monitor password record")
	}
	return a, nil
}

func passwordHash(password string, salt []byte) ([]byte, error) {
	return pbkdf2.Key(sha256.New, password, salt, 600000, 32)
}

func (a *monitorAccess) setPassword(password string) error {
	r := passwordRecord{Salt: make([]byte, 16)}
	if _, err := rand.Read(r.Salt); err != nil {
		return err
	}
	var err error
	if r.Hash, err = passwordHash(password, r.Salt); err != nil {
		return err
	}
	raw, err := json.Marshal(r)
	if err != nil {
		return err
	}
	file, err := os.CreateTemp(filepath.Dir(a.path), ".password-")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	_, writeErr := file.Write(raw)
	closeErr := file.Close()
	if writeErr != nil {
		return writeErr
	}
	if closeErr != nil {
		return closeErr
	}
	if err := os.Rename(file.Name(), a.path); err != nil {
		return err
	}
	a.password = r
	clear(a.sessions)
	return nil
}

func (a *monitorAccess) verify(password string) bool {
	if len(a.password.Hash) == 0 {
		return false
	}
	hash, err := passwordHash(password, a.password.Salt)
	return err == nil && subtle.ConstantTimeCompare(hash, a.password.Hash) == 1
}

func (a *monitorAccess) validSession(r *http.Request) bool {
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	return ok && a.sessions[token].After(time.Now())
}

func requestIP(r *http.Request) string {
	host, _, _ := net.SplitHostPort(r.RemoteAddr)
	return host
}

func (a *monitorAccess) setupAllowed(r *http.Request) bool {
	return a.setupIP != nil && a.setupIP.Equal(net.ParseIP(requestIP(r)))
}

func (a *monitorAccess) state(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	defer a.mu.Unlock()
	configured := len(a.password.Hash) > 0
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	json.NewEncoder(w).Encode(map[string]bool{"configured": configured, "setupAllowed": !configured && a.setupAllowed(r), "authenticated": a.validSession(r)})
}

func (a *monitorAccess) action(mode string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req struct{ Password, Current string }
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 2048)).Decode(&req); err != nil || len(req.Password) > 256 || len(req.Current) > 256 {
			http.Error(w, "密码格式有误", http.StatusBadRequest)
			return
		}
		a.mu.Lock()
		defer a.mu.Unlock()
		now := time.Now()
		configured := len(a.password.Hash) > 0
		if mode == "setup" {
			if configured || !a.setupAllowed(r) {
				http.Error(w, "此设备不能初始化密码", http.StatusForbidden)
				return
			}
		} else if !configured || (mode == "change" && !a.validSession(r)) {
			http.Error(w, "请先登录", http.StatusUnauthorized)
			return
		}
		if (mode == "setup" || mode == "change") && len([]rune(req.Password)) < 8 {
			http.Error(w, "新密码至少 8 个字符", http.StatusBadRequest)
			return
		}
		ip := requestIP(r)
		for addr, until := range a.failures {
			if !until.After(now) {
				delete(a.failures, addr)
			}
		}
		if a.failures[ip].After(now) {
			http.Error(w, "请稍后再试", http.StatusTooManyRequests)
			return
		}
		switch mode {
		case "login":
			if !a.verify(req.Password) {
				a.failures[ip] = now.Add(2 * time.Second)
				http.Error(w, "密码有误", http.StatusUnauthorized)
				return
			}
		case "change":
			if !a.verify(req.Current) {
				a.failures[ip] = now.Add(2 * time.Second)
				http.Error(w, "当前密码有误", http.StatusUnauthorized)
				return
			}
		}
		if mode != "login" {
			if err := a.setPassword(req.Password); err != nil {
				http.Error(w, "无法保存密码", http.StatusInternalServerError)
				return
			}
		}
		for token, until := range a.sessions {
			if !until.After(now) {
				delete(a.sessions, token)
			}
		}
		var nonce [32]byte
		if _, err := rand.Read(nonce[:]); err != nil {
			http.Error(w, "无法创建会话", http.StatusInternalServerError)
			return
		}
		token := base64.RawURLEncoding.EncodeToString(nonce[:])
		a.sessions[token] = now.Add(12 * time.Hour)
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		json.NewEncoder(w).Encode(map[string]string{"token": token})
	}
}

func (a *monitorAccess) logout(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer "); ok {
		delete(a.sessions, token)
	}
	w.WriteHeader(http.StatusNoContent)
}
