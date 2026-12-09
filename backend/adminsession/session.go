// Package adminsession handles browser sessions independently from project API keys.
package adminsession

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

const cookieName = "h2_console"
const lifetime = 12 * time.Hour

type attempt struct {
	count int
	until time.Time
}
type Sessions struct {
	key    [32]byte
	mu     sync.Mutex
	valid  map[[32]byte]time.Time
	failed map[string]attempt
	audit  func(*http.Request, string)
}

func New(key string, audit func(*http.Request, string)) *Sessions {
	return &Sessions{key: sha256.Sum256([]byte(key)), valid: map[[32]byte]time.Time{}, failed: map[string]attempt{}, audit: audit}
}
func reply(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
func deny(w http.ResponseWriter, status int, msg string) {
	reply(w, status, map[string]any{"error": map[string]string{"message": msg}})
}
func validOrigin(r *http.Request) bool {
	if r.Header.Get("Sec-Fetch-Site") == "cross-site" {
		return false
	}
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true
	}
	u, err := url.Parse(origin)
	return err == nil && (u.Scheme == "https" || u.Scheme == "http") && strings.EqualFold(u.Host, r.Host)
}
func (s *Sessions) current(r *http.Request) bool {
	c, err := r.Cookie(cookieName)
	if err != nil {
		return false
	}
	k := sha256.Sum256([]byte(c.Value))
	s.mu.Lock()
	defer s.mu.Unlock()
	if until, ok := s.valid[k]; ok {
		if time.Now().Before(until) {
			return true
		}
		delete(s.valid, k)
	}
	return false
}
func (s *Sessions) Protect(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if !validOrigin(r) {
			deny(w, 403, "请从同源管理台访问")
			return
		}
		if !s.current(r) {
			deny(w, 401, "请先登录管理台")
			return
		}
		next.ServeHTTP(w, r)
	})
}
func (s *Sessions) Handler(w http.ResponseWriter, r *http.Request) {
	if !validOrigin(r) {
		deny(w, 403, "请从同源管理台登录")
		return
	}
	switch r.Method {
	case "GET", "HEAD":
		reply(w, 200, map[string]bool{"authenticated": s.current(r)})
	case "POST":
		s.login(w, r)
	case "DELETE":
		if c, err := r.Cookie(cookieName); err == nil {
			key := sha256.Sum256([]byte(c.Value))
			s.mu.Lock()
			_, ok := s.valid[key]
			delete(s.valid, key)
			s.mu.Unlock()
			if ok && s.audit != nil {
				s.audit(r, "admin.logout")
			}
		}
		http.SetCookie(w, &http.Cookie{Name: cookieName, Path: "/admin/", MaxAge: -1, HttpOnly: true, Secure: r.TLS != nil, SameSite: http.SameSiteStrictMode})
		reply(w, 200, map[string]bool{"authenticated": false})
	default:
		w.Header().Set("Allow", "GET, POST, DELETE")
		deny(w, 405, "不支持此操作")
	}
}
func (s *Sessions) login(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Key string `json:"key"`
	}
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
	d.DisallowUnknownFields()
	if d.Decode(&body) != nil || d.Decode(new(any)) != io.EOF || body.Key == "" {
		deny(w, 400, "请输入管理密钥")
		return
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	now := time.Now()
	s.mu.Lock()
	for ip, b := range s.failed {
		if !now.Before(b.until) {
			delete(s.failed, ip)
		}
	}
	if s.failed[host].count >= 8 {
		s.mu.Unlock()
		w.Header().Set("Retry-After", "60")
		deny(w, 429, "登录尝试过于频繁，请稍后重试")
		return
	}
	hash := sha256.Sum256([]byte(body.Key))
	if subtle.ConstantTimeCompare(hash[:], s.key[:]) != 1 {
		b := s.failed[host]
		if b.count == 0 {
			b.until = now.Add(time.Minute)
		}
		b.count++
		if len(s.failed) >= 4096 && b.count == 1 {
			s.mu.Unlock()
			deny(w, 429, "登录尝试过于频繁，请稍后重试")
			return
		} else {
			s.failed[host] = b
		}
		s.mu.Unlock()
		if b.count == 1 && s.audit != nil {
			s.audit(r, "admin.login_failed")
		}
		deny(w, 401, "管理密钥无效")
		return
	}
	delete(s.failed, host)
	var oldest [32]byte
	var earliest time.Time
	for k, until := range s.valid {
		if !until.After(now) {
			delete(s.valid, k)
		} else if earliest.IsZero() || until.Before(earliest) {
			earliest = until
			oldest = k
		}
	}
	if len(s.valid) >= 128 {
		delete(s.valid, oldest)
	}
	var token [32]byte
	_, _ = rand.Read(token[:])
	value := base64.RawURLEncoding.EncodeToString(token[:])
	s.valid[sha256.Sum256([]byte(value))] = now.Add(lifetime)
	s.mu.Unlock()
	http.SetCookie(w, &http.Cookie{Name: cookieName, Value: value, Path: "/admin/", HttpOnly: true, Secure: r.TLS != nil, SameSite: http.SameSiteStrictMode, MaxAge: int(lifetime.Seconds())})
	if s.audit != nil {
		s.audit(r, "admin.login")
	}
	reply(w, 200, map[string]bool{"authenticated": true})
}
