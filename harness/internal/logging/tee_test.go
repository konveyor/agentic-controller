package logging

import (
	"bytes"
	"strings"
	"sync"
	"testing"
)

type lockedBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuf) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func TestSetTeeCopiesLogAndRelayedOutput(t *testing.T) {
	logger = newLogger() // another test swaps the logger out
	var buf lockedBuf
	SetTee(&buf)
	defer SetTee(nil)
	Info("hello %s", "tee")
	_, _ = TeeWriter(&bytes.Buffer{}).Write([]byte("goose line\n"))
	SetTee(nil)
	Info("after detach")

	buf.mu.Lock()
	out := buf.b.String()
	buf.mu.Unlock()
	if !strings.Contains(out, "hello tee") || !strings.Contains(out, "goose line") {
		t.Fatalf("tee got %q", out)
	}
	if strings.Contains(out, "after detach") {
		t.Fatalf("tee still receiving after SetTee(nil): %q", out)
	}
}
