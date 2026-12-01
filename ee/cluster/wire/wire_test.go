//go:build ee

package wire

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestPeerErrorRoundTrip(t *testing.T) {
	rec := httptest.NewRecorder()
	WriteError(rec, http.StatusServiceUnavailable, "BUSY", "too many streams")
	if got := rec.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", got)
	}
	if got := rec.Header().Get("Content-Type"); got != "application/json" {
		t.Errorf("Content-Type = %q", got)
	}
	var pe *PeerError
	if err := DecodePeerError(rec.Result()); !errors.As(err, &pe) {
		t.Fatalf("want a *PeerError, got %v", err)
	}
	if pe.Status != 503 || pe.Code != "BUSY" || pe.Message != "too many streams" || pe.Error() != "BUSY: too many streams" {
		t.Fatalf("round trip = %+v", pe)
	}

	// A body that is not the cluster's error shape still carries the status.
	plain := httptest.NewRecorder()
	plain.WriteHeader(http.StatusBadGateway)
	plain.WriteString("<html>proxy error</html>")
	if err := DecodePeerError(plain.Result()); !errors.As(err, &pe) || pe.Status != 502 || pe.Code != "HTTP_502" {
		t.Fatalf("non-JSON body = %+v", pe)
	}
	empty := httptest.NewRecorder()
	empty.WriteHeader(http.StatusTeapot)
	empty.WriteString(`{"message":"no code"}`)
	if err := DecodePeerError(empty.Result()); !errors.As(err, &pe) || pe.Code != "HTTP_418" || strings.Contains(pe.Message, "no code") {
		t.Fatalf("a body without a code = %+v", pe)
	}
}

// DecodePeerError closes the body it read.
func TestDecodePeerErrorClosesBody(t *testing.T) {
	rec := httptest.NewRecorder()
	WriteError(rec, 400, "BAD_REQUEST", "no")
	resp := rec.Result()
	body := &closeSpy{ReadCloser: resp.Body}
	resp.Body = body
	DecodePeerError(resp)
	if !body.closed {
		t.Fatal("the body was left open")
	}
}

type closeSpy struct {
	io.ReadCloser
	closed bool
}

func (c *closeSpy) Close() error { c.closed = true; return c.ReadCloser.Close() }
