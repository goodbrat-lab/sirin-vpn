package ai

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func newMockGeminiServer(t *testing.T) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req GenerateRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		if len(req.Contents) == 0 {
			http.Error(w, "no contents", 400)
			return
		}

		resp := GenerateResponse{}
		resp.Candidates = make([]struct {
			Content struct {
				Parts []struct {
					Text string `json:"text"`
				} `json:"parts"`
				Role string `json:"role"`
			} `json:"content"`
			FinishReason string `json:"finishReason"`
		}, 1)
		resp.Candidates[0].Content.Role = "model"
		resp.Candidates[0].Content.Parts = []struct {
			Text string `json:"text"`
		}{{Text: "Привет! Я Sirin AI. Чем могу помочь?"}}
		resp.Candidates[0].FinishReason = "STOP"

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	}))
}

func TestGeminiAsk(t *testing.T) {
	ts := newMockGeminiServer(t)
	defer ts.Close()

	client := NewClient("dummy_key")
	client.http = ts.Client()
	client.endpointBase = ts.URL

	reply, err := client.Ask(42, "Привет")
	if err != nil {
		t.Fatalf("Ask failed: %v", err)
	}
	if reply == "" {
		t.Fatal("expected non-empty reply")
	}
}

func TestGeminiAsk_RateLimit(t *testing.T) {
	ts := newMockGeminiServer(t)
	defer ts.Close()

	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	client := NewClient("dummy_key")
	client.http = ts.Client()
	client.endpointBase = ts.URL
	client.nowFunc = func() time.Time { return now }

	// 10 запросов в минуту должны пройти
	for i := 0; i < defaultRateLimitMaxReqs; i++ {
		if _, err := client.Ask(100, "msg"); err != nil {
			t.Fatalf("request %d failed unexpectedly: %v", i+1, err)
		}
	}

	// 11-й запрос от того же пользователя -> ErrRateLimited
	if _, err := client.Ask(100, "overflow"); !errors.Is(err, ErrRateLimited) {
		t.Fatalf("expected ErrRateLimited on 11th request, got %v", err)
	}

	// Другой пользователь не затронут
	if _, err := client.Ask(200, "hello"); err != nil {
		t.Fatalf("other user should not be rate limited: %v", err)
	}

	// Спустя минуту лимит сбрасывается
	now = now.Add(time.Minute + time.Second)
	if _, err := client.Ask(100, "after window"); err != nil {
		t.Fatalf("expected request after rate limit window to succeed, got %v", err)
	}
}

func TestGeminiAsk_BoundedHistoryEviction(t *testing.T) {
	ts := newMockGeminiServer(t)
	defer ts.Close()

	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	client := NewClient("dummy_key")
	client.http = ts.Client()
	client.endpointBase = ts.URL
	client.maxTrackedUsers = 3
	client.nowFunc = func() time.Time { return now }

	for uid := int64(1); uid <= 4; uid++ {
		now = now.Add(time.Second)
		if _, err := client.Ask(uid, "hi"); err != nil {
			t.Fatalf("Ask user %d failed: %v", uid, err)
		}
	}

	client.historyMu.Lock()
	defer client.historyMu.Unlock()
	if len(client.history) != 3 {
		t.Fatalf("expected history capped at 3 users, got %d", len(client.history))
	}
	if _, exists := client.history[1]; exists {
		t.Fatal("expected oldest user 1 to be evicted")
	}
	for _, uid := range []int64{2, 3, 4} {
		if _, exists := client.history[uid]; !exists {
			t.Fatalf("expected user %d to remain in history", uid)
		}
	}
}
