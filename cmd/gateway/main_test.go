package main

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/iago_alves333/crypto-gateway/internal/config"
	"github.com/iago_alves333/crypto-gateway/internal/middleware"
)

type stubRateLimitStore struct {
	remaining int64
}

func (s *stubRateLimitStore) AllowRequest(_ context.Context, _ string, limit int64, window time.Duration) (bool, int64, time.Duration, error) {
	if s.remaining <= 0 {
		return false, 0, window, nil
	}
	s.remaining--
	return true, s.remaining, window, nil
}

func signHMAC(secret, ts string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(ts))
	mac.Write([]byte("."))
	mac.Write(body)
	return hex.EncodeToString(mac.Sum(nil))
}

func TestBuildMuxRouting(t *testing.T) {
	const secret = "super-secret-key-with-32-bytes!!"

	cryptoAuth, err := middleware.NewCryptoAuth(secret, "", 5*time.Minute)
	if err != nil {
		t.Fatalf("NewCryptoAuth failed: %v", err)
	}
	metricsCollector := middleware.NewMetricsCollector()

	t.Run("hybrid mode preserves /api/v1 path for SPA and enforces HMAC only on webhooks", func(t *testing.T) {
		rateLimiter, err := middleware.NewRateLimiter(&stubRateLimitStore{remaining: 10}, 10, time.Minute)
		if err != nil {
			t.Fatalf("NewRateLimiter failed: %v", err)
		}

		var gotPath, gotBody string
		upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotPath = r.URL.Path
			b, _ := io.ReadAll(r.Body)
			gotBody = string(b)
			w.WriteHeader(http.StatusOK)
		})

		mux := buildMux(&config.Config{}, rateLimiter, cryptoAuth, metricsCollector, upstream)

		// 1. Healthcheck aberta
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/health", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("health: expected 200, got %d", rec.Code)
		}

		// 2. Rota da SPA e CORS preflight passam sem HMAC preservando /api/v1/...
		for _, method := range []string{http.MethodGet, http.MethodOptions} {
			gotPath = ""
			req := httptest.NewRequest(method, "/api/v1/attractions", nil)
			req.RemoteAddr = "127.0.0.1:12345"
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, req)

			if rec.Code != http.StatusOK {
				t.Fatalf("%s /api/v1/attractions: expected 200, got %d", method, rec.Code)
			}
			if gotPath != "/api/v1/attractions" {
				t.Fatalf("expected upstream path /api/v1/attractions, got %q", gotPath)
			}
		}

		// 3. Webhook sem assinatura é barrado com 401 antes do upstream
		gotPath = ""
		reqNoSig := httptest.NewRequest(http.MethodPost, "/api/v1/webhooks/reservations/123/confirm", strings.NewReader(`{"paid":true}`))
		reqNoSig.RemoteAddr = "127.0.0.1:12346"
		recNoSig := httptest.NewRecorder()
		mux.ServeHTTP(recNoSig, reqNoSig)
		if recNoSig.Code != http.StatusUnauthorized {
			t.Fatalf("webhook without signature: expected 401, got %d", recNoSig.Code)
		}
		if gotPath != "" {
			t.Fatalf("upstream should not be called on 401, got path %q", gotPath)
		}

		// 4. Webhook com assinatura HMAC válida chega ao upstream com path e body preservados
		body := `{"paid":true}`
		ts := strconv.FormatInt(time.Now().Unix(), 10)
		reqSig := httptest.NewRequest(http.MethodPost, "/api/v1/webhooks/reservations/123/confirm", strings.NewReader(body))
		reqSig.RemoteAddr = "127.0.0.1:12347"
		reqSig.Header.Set("X-Timestamp", ts)
		reqSig.Header.Set("X-Signature", signHMAC(secret, ts, []byte(body)))

		recSig := httptest.NewRecorder()
		mux.ServeHTTP(recSig, reqSig)
		if recSig.Code != http.StatusOK {
			t.Fatalf("signed webhook: expected 200, got %d (%s)", recSig.Code, recSig.Body.String())
		}
		if gotPath != "/api/v1/webhooks/reservations/123/confirm" {
			t.Fatalf("expected upstream webhook path, got %q", gotPath)
		}
		if gotBody != body {
			t.Fatalf("expected upstream body %q, got %q", body, gotBody)
		}
	})

	t.Run("strict mode with StripPrefix and HMACProtectAll", func(t *testing.T) {
		rateLimiter, err := middleware.NewRateLimiter(&stubRateLimitStore{remaining: 10}, 10, time.Minute)
		if err != nil {
			t.Fatalf("NewRateLimiter failed: %v", err)
		}

		var gotPath string
		upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotPath = r.URL.Path
			w.WriteHeader(http.StatusOK)
		})

		cfg := &config.Config{
			StripPrefix:    "/api",
			HMACProtectAll: true,
		}
		mux := buildMux(cfg, rateLimiter, cryptoAuth, metricsCollector, upstream)

		reqNoSig := httptest.NewRequest(http.MethodGet, "/api/v1/attractions", nil)
		reqNoSig.RemoteAddr = "127.0.0.1:22345"
		recNoSig := httptest.NewRecorder()
		mux.ServeHTTP(recNoSig, reqNoSig)
		if recNoSig.Code != http.StatusUnauthorized {
			t.Fatalf("strict mode without signature: expected 401, got %d", recNoSig.Code)
		}

		ts := strconv.FormatInt(time.Now().Unix(), 10)
		reqSig := httptest.NewRequest(http.MethodGet, "/api/v1/attractions", nil)
		reqSig.RemoteAddr = "127.0.0.1:22346"
		reqSig.Header.Set("X-Timestamp", ts)
		reqSig.Header.Set("X-Signature", signHMAC(secret, ts, nil))

		recSig := httptest.NewRecorder()
		mux.ServeHTTP(recSig, reqSig)
		if recSig.Code != http.StatusOK {
			t.Fatalf("strict mode with signature: expected 200, got %d", recSig.Code)
		}
		if gotPath != "/v1/attractions" {
			t.Fatalf("expected stripped path /v1/attractions, got %q", gotPath)
		}
	})

	t.Run("mercadopago webhook bypasses internal HMAC and preserves raw body and signature headers", func(t *testing.T) {
		rateLimiter, err := middleware.NewRateLimiter(&stubRateLimitStore{remaining: 10}, 10, time.Minute)
		if err != nil {
			t.Fatalf("NewRateLimiter failed: %v", err)
		}

		var gotPath, gotBody, gotSig, gotReqID string
		upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotPath = r.URL.Path
			b, _ := io.ReadAll(r.Body)
			gotBody = string(b)
			gotSig = r.Header.Get("x-signature")
			gotReqID = r.Header.Get("x-request-id")
			w.WriteHeader(http.StatusOK)
		})

		mux := buildMux(&config.Config{}, rateLimiter, cryptoAuth, metricsCollector, upstream)

		rawBody := `{"type":"payment","data":{"id":"123456"}}`
		req := httptest.NewRequest(http.MethodPost, "/api/v1/webhooks/mercadopago?data.id=123456&type=payment", strings.NewReader(rawBody))
		req.RemoteAddr = "10.0.0.5:44321"
		req.Header.Set("x-signature", "ts=1700000000,v1=abcdef123456")
		req.Header.Set("x-request-id", "mp-req-42")
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("mercadopago webhook: expected 200, got %d (%s)", rec.Code, rec.Body.String())
		}
		if gotPath != "/api/v1/webhooks/mercadopago" {
			t.Fatalf("expected path /api/v1/webhooks/mercadopago, got %q", gotPath)
		}
		if gotBody != rawBody {
			t.Fatalf("expected raw body %q, got %q", rawBody, gotBody)
		}
		if gotSig != "ts=1700000000,v1=abcdef123456" {
			t.Fatalf("expected x-signature preserved, got %q", gotSig)
		}
		if gotReqID != "mp-req-42" {
			t.Fatalf("expected x-request-id preserved, got %q", gotReqID)
		}
	})

	t.Run("booking and checkout routes enforce stricter rate limit and echo CORS headers on 429", func(t *testing.T) {
		store := &keyedRateLimitStore{counts: make(map[string]int64)}
		rateLimiter, err := middleware.NewRateLimiter(store, 100, time.Minute)
		if err != nil {
			t.Fatalf("NewRateLimiter failed: %v", err)
		}
		rateLimiter.SetAllowedOrigins([]string{"http://localhost:5173"})

		var gotIdempotencyKey string
		upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotIdempotencyKey = r.Header.Get("Idempotency-Key")
			w.WriteHeader(http.StatusCreated)
		})

		cfg := &config.Config{
			BookingRateLimitRequests: 2,
			BookingRateLimitWindow:   time.Minute,
		}
		mux := buildMux(cfg, rateLimiter, cryptoAuth, metricsCollector, upstream)

		// 1st call: POST /api/v1/reservations -> allowed
		req1 := httptest.NewRequest(http.MethodPost, "/api/v1/reservations", strings.NewReader(`{"slotId":"1"}`))
		req1.RemoteAddr = "192.168.1.10:50000"
		req1.Header.Set("Idempotency-Key", "idem-1")
		rec1 := httptest.NewRecorder()
		mux.ServeHTTP(rec1, req1)
		if rec1.Code != http.StatusCreated {
			t.Fatalf("1st booking call: expected 201, got %d", rec1.Code)
		}
		if gotIdempotencyKey != "idem-1" {
			t.Fatalf("expected Idempotency-Key preserved, got %q", gotIdempotencyKey)
		}
		if rec1.Header().Get("X-RateLimit-Limit") != "2" {
			t.Fatalf("expected booking X-RateLimit-Limit 2, got %q", rec1.Header().Get("X-RateLimit-Limit"))
		}

		// 2nd call: POST /api/v1/reservations/abc/checkout -> allowed (shares booking scope)
		req2 := httptest.NewRequest(http.MethodPost, "/api/v1/reservations/abc/checkout", nil)
		req2.RemoteAddr = "192.168.1.10:50001"
		rec2 := httptest.NewRecorder()
		mux.ServeHTTP(rec2, req2)
		if rec2.Code != http.StatusCreated {
			t.Fatalf("2nd booking/checkout call: expected 201, got %d", rec2.Code)
		}

		// 3rd call: exceeded -> 429 with CORS header
		req3 := httptest.NewRequest(http.MethodPost, "/api/v1/reservations", strings.NewReader(`{"slotId":"1"}`))
		req3.RemoteAddr = "192.168.1.10:50002"
		req3.Header.Set("Origin", "http://localhost:5173")
		rec3 := httptest.NewRecorder()
		mux.ServeHTTP(rec3, req3)
		if rec3.Code != http.StatusTooManyRequests {
			t.Fatalf("3rd booking call: expected 429, got %d", rec3.Code)
		}
		if rec3.Header().Get("Access-Control-Allow-Origin") != "http://localhost:5173" {
			t.Fatalf("expected CORS header on 429, got %q", rec3.Header().Get("Access-Control-Allow-Origin"))
		}
	})
}

type keyedRateLimitStore struct {
	counts map[string]int64
}

func (s *keyedRateLimitStore) AllowRequest(_ context.Context, key string, limit int64, window time.Duration) (bool, int64, time.Duration, error) {
	s.counts[key]++
	if s.counts[key] > limit {
		return false, 0, window, nil
	}
	return true, limit - s.counts[key], window, nil
}
