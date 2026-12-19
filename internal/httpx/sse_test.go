package httpx_test

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/okamyuji/kessai/internal/httpx"
)

func TestSSEHub_PublishReachesSubscriber(t *testing.T) {
	t.Parallel()
	hub := httpx.NewSSEHub(slog.New(slog.NewTextHandler(io.Discard, nil)), 4)
	srv := httptest.NewServer(http.HandlerFunc(hub.Handler))
	defer srv.Close()

	// httptest経由でGET → keep-alive読取
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", srv.URL, nil)
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	// Publishが購読者に届くまで少し待つ
	go func() {
		time.Sleep(100 * time.Millisecond)
		hub.Publish("payment.updated", `{"id":"P1"}`)
	}()
	buf := make([]byte, 2048)
	deadline := time.Now().Add(2 * time.Second)
	var got string
	for time.Now().Before(deadline) {
		n, _ := resp.Body.Read(buf)
		got += string(buf[:n])
		if strings.Contains(got, "payment.updated") {
			break
		}
	}
	if !strings.Contains(got, "payment.updated") {
		t.Fatalf("イベントが届いていない: %q", got)
	}
}

// TestSSEHub_DeliversAfterServerWriteTimeout サーバーのWriteTimeoutを過ぎた後の通知も、AccessLog越しに届くことを検証する
func TestSSEHub_DeliversAfterServerWriteTimeout(t *testing.T) {
	t.Parallel()
	lg := slog.New(slog.NewTextHandler(io.Discard, nil))
	hub := httpx.NewSSEHub(lg, 4)
	srv := httptest.NewUnstartedServer(httpx.AccessLog(lg)(http.HandlerFunc(hub.Handler)))
	srv.Config.WriteTimeout = 300 * time.Millisecond
	srv.Start()
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", srv.URL, nil)
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	got := make(chan string, 1)
	go func() {
		b, _ := io.ReadAll(resp.Body)
		got <- string(b)
	}()
	time.Sleep(600 * time.Millisecond)
	hub.Publish("payment.updated", `{"id":"P1"}`)
	time.Sleep(200 * time.Millisecond)
	cancel()
	if s := <-got; !strings.Contains(s, "payment.updated") {
		t.Fatalf("WriteTimeout後の通知が届いていない: %q", s)
	}
}

// TestSSEHub_LogsWhenWriteDeadlineUnsupported 書き込み期限を外せないResponseWriterでは警告を残し、外せるときは残さないことを検証する
func TestSSEHub_LogsWhenWriteDeadlineUnsupported(t *testing.T) {
	t.Parallel()
	var logs strings.Builder
	hub := httpx.NewSSEHub(slog.New(slog.NewTextHandler(&logs, nil)), 4)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	hub.Handler(httptest.NewRecorder(), httptest.NewRequest("GET", "/", nil).WithContext(ctx))
	if !strings.Contains(logs.String(), "SSEの書き込み期限を外せない") {
		t.Fatalf("警告が無い: %q", logs.String())
	}

	logs.Reset()
	srv := httptest.NewServer(http.HandlerFunc(hub.Handler))
	defer srv.Close()
	rctx, rcancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer rcancel()
	req, _ := http.NewRequestWithContext(rctx, "GET", srv.URL, nil)
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	_ = resp.Body.Close()
	if strings.Contains(logs.String(), "SSEの書き込み期限を外せない") {
		t.Fatalf("外せるのに警告した: %q", logs.String())
	}
}
