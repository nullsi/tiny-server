//go:build !windows

package main

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// A FIFO in the document root must 404, not hang: opening one for
// reading blocks until a writer appears.
func TestNonRegularFileNotServed(t *testing.T) {
	root := t.TempDir()
	if err := syscall.Mkfifo(filepath.Join(root, "pipe"), 0o644); err != nil {
		t.Fatal(err)
	}
	s := testServer(t, Config{Root: root})
	done := make(chan int, 1)
	go func() {
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/pipe", nil))
		done <- rec.Code
	}()
	select {
	case code := <-done:
		if code != http.StatusNotFound {
			t.Errorf("GET /pipe = %d, want 404", code)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("GET /pipe hung")
	}
}
