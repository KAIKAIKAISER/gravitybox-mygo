package quota

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestParseQuotaSummaryAndNormalization(t *testing.T) {
	raw := []byte(`{
		"response": {
			"groups": [
				{
					"displayName": "Gemini Models",
					"buckets": [
						{"bucketId": "gemini-5h", "window": "5h", "remainingFraction": 0.89, "resetTime": "2026-11-21T07:00:00Z"},
						{"bucketId": "gemini-weekly", "window": "weekly", "remainingFraction": 0.61, "resetTime": "2026-11-25T11:33:00Z"}
					]
				},
				{
					"displayName": "Claude and GPT models",
					"buckets": [
						{"bucketId": "3p-5h", "window": "5h", "remainingFraction": 1.0, "resetTime": "2026-11-21T07:27:53Z"}
					]
				}
			]
		}
	}`)
	fams := parseQuotaSummary(raw)
	if len(fams) != 2 {
		t.Fatalf("expected 2 families, got %d", len(fams))
	}
	wins := buildQuotaWindows(fams)
	if len(wins) != 3 {
		t.Fatalf("expected 3 windows, got %d", len(wins))
	}
	if wins[0].Label != "Gemini · 5 小时" || wins[2].Label != "Claude/GPT · 5 小时" {
		t.Fatalf("unexpected window labels: %+v", wins)
	}
}

func TestLiveDaemonHubProbeIfRunning(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	st := ProbeLive(ctx)
	t.Logf("ProbeLive: connected=%v email=%q tier=%q windows=%d err=%q", st.Connected, st.Email, st.Tier, len(st.Windows), st.Error)
}

func TestLocalRPCReusesConnections(t *testing.T) {
	var newConns atomic.Int32
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/err" {
			http.Error(w, "server error", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	srv.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			newConns.Add(1)
		}
	}
	srv.StartTLS()
	defer srv.Close()
	defer CloseIdleConnections()

	port := srv.Listener.Addr().(*net.TCPAddr).Port
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	for i := 0; i < 20; i++ {
		if _, err := localRPC(ctx, "https", port, "/ok", "tok", "{}"); err != nil {
			t.Fatalf("localRPC /ok call %d failed: %v", i, err)
		}
	}
	for i := 0; i < 5; i++ {
		if _, err := localRPC(ctx, "https", port, "/err", "tok", "{}"); err == nil {
			t.Fatalf("localRPC /err call %d expected error", i)
		}
	}

	got := newConns.Load()
	t.Logf("localRPC opened %d new TCP connections across 25 calls", got)
	if got > 2 {
		t.Fatalf("expected connection reuse (<=2 new connections), got %d", got)
	}
}
