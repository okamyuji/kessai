package main

import (
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"syscall"
	"testing"
	"time"
)

// 待ち受けに失敗したら失敗として返し、停止の合図で止めたら成功として返す
func TestServe_reports_listen_failure(t *testing.T) {
	lg := slog.New(slog.NewTextHandler(io.Discard, nil))
	taken, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = taken.Close() }()

	stopped := false
	if serve(&http.Server{Addr: taken.Addr().String(), ReadHeaderTimeout: time.Second}, lg, make(chan os.Signal), func() { stopped = true }) {
		t.Fatal("使用中のアドレスで待ち受けたのに成功を返した")
	}
	if !stopped {
		t.Fatal("待ち受けの失敗でも裏の処理を止める")
	}

	sig := make(chan os.Signal, 1)
	sig <- syscall.SIGTERM
	if !serve(&http.Server{Addr: "127.0.0.1:0", ReadHeaderTimeout: time.Second}, lg, sig, func() {}) {
		t.Fatal("停止の合図で止めたのに失敗を返した")
	}
}
