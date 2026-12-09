package llm

import (
	"net"
	"net/http"
	"time"
)

// NewTunedHTTPTransport returns an *http.Transport configured for HTTP/2 multiplexing
// and persistent TCP/TLS connection reuse across multi-tool turns.
func NewTunedHTTPTransport(responseHeaderTimeout time.Duration) *http.Transport {
	if responseHeaderTimeout <= 0 {
		responseHeaderTimeout = 60 * time.Second
	}
	return &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		DialContext: (&net.Dialer{
			Timeout:   15 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          100,
		MaxIdleConnsPerHost:   16,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
		ResponseHeaderTimeout: responseHeaderTimeout,
	}
}

// NewTunedHTTPClient returns an *http.Client backed by NewTunedHTTPTransport.
// Do not set Client.Timeout on streaming clients; stream timeouts are managed per-turn.
func NewTunedHTTPClient(responseHeaderTimeout time.Duration) *http.Client {
	return &http.Client{
		Transport: NewTunedHTTPTransport(responseHeaderTimeout),
	}
}

// NewLocalProbeHTTPClient returns a short-timeout *http.Client for loopback engine discovery.
func NewLocalProbeHTTPClient(timeout time.Duration) *http.Client {
	if timeout <= 0 {
		timeout = 750 * time.Millisecond
	}
	return &http.Client{
		Timeout: timeout,
		Transport: &http.Transport{
			DialContext: (&net.Dialer{
				Timeout: timeout,
			}).DialContext,
			DisableKeepAlives: true,
		},
	}
}
