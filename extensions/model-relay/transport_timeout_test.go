package main

import (
	"net/http"
	"testing"
	"time"
)

func TestNewUpstreamTransportBoundsTLSHandshake(t *testing.T) {
	transport := newUpstreamTransport(5 * time.Second)
	if transport.TLSHandshakeTimeout <= 0 {
		t.Fatalf("TLSHandshakeTimeout = %v, want a positive duration", transport.TLSHandshakeTimeout)
	}
	// Streaming proxies must not be bounded by a whole-request timeout.
	if transport.ResponseHeaderTimeout != 5*time.Second {
		t.Fatalf("ResponseHeaderTimeout = %v, want %v", transport.ResponseHeaderTimeout, 5*time.Second)
	}
	var _ http.RoundTripper = transport
}
