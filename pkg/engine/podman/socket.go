package podman

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"
)

// defaultSocket matches the packaged podman_service rc.d unit
// (root:operator 0770, see fjord.md architecture decisions).
const defaultSocket = "/var/run/podman/podman.sock"

// socketPath is the podman unix socket. Override with FJORD_PODMAN_SOCKET
// (useful for rootless/dev setups where the packaged default isn't running).
func socketPath() string {
	if s := os.Getenv("FJORD_PODMAN_SOCKET"); s != "" {
		return s
	}
	return defaultSocket
}

// SocketPath exposes the resolved socket path for diagnostics (pkg/doctor).
func SocketPath() string { return socketPath() }

// Ping verifies the libpod REST API is actually answering on the socket --
// distinguishing a live service from a stale socket file left by a service
// that predates a podman upgrade.
func Ping(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://d/v4.0.0/libpod/_ping", nil)
	if err != nil {
		return err
	}
	resp, err := sharedSocketClient().Do(req)
	if err != nil {
		return err
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("unexpected status %s", resp.Status)
	}
	return nil
}

var (
	sharedClientMu   sync.Mutex
	sharedClientPath string
	sharedClient     *socketClient
)

// httpDoer is implemented by *socketClient and *http.Client (used in tests).
type httpDoer interface {
	Do(*http.Request) (*http.Response, error)
}

// socketClient wraps *http.Client to strip Go net/http's dummy "http://d/..."
// URL prefix from Unix-socket request errors. Fast libpod queries always keep
// Client.Timeout (10s) even under long workflow contexts; genuinely slow calls
// must opt into noTimeout explicitly via withLongSocketTimeout(ctx).
type socketClient struct {
	*http.Client
	noTimeout *http.Client
}

type longSocketTimeoutKey struct{}

// withLongSocketTimeout opts a request context into socketClient.noTimeout so
// genuinely slow libpod RPCs (such as full-host mount scans) are governed by
// ctx's deadline instead of the default 10s fast-query timeout.
func withLongSocketTimeout(ctx context.Context) context.Context {
	return context.WithValue(ctx, longSocketTimeoutKey{}, true)
}

func useLongSocketTimeout(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	v, _ := ctx.Value(longSocketTimeoutKey{}).(bool)
	return v
}

func (c *socketClient) Do(req *http.Request) (*http.Response, error) {
	hc := c.Client
	if _, ok := req.Context().Deadline(); ok && useLongSocketTimeout(req.Context()) && c.noTimeout != nil {
		hc = c.noTimeout
	}
	resp, err := hc.Do(req)
	if err != nil {
		return nil, cleanSocketErr(err)
	}
	return resp, nil
}

// cleanSocketErr unwraps a *url.Error whose URL is the dummy "http://d/..."
// Unix-socket host so genuine socket errors report the socket path cleanly.
func cleanSocketErr(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) && strings.HasPrefix(ue.URL, "http://d/") && ue.Err != nil {
		return ue.Err
	}
	return err
}

// sharedSocketClient reuses one pooled client per socket path so one-shot
// libpod probes (Ping, NetworkBackendInfo, DNSContainers) do not leak an
// idle http.Transport and Unix domain socket FD on every call.
func sharedSocketClient() *socketClient {
	sockPath := socketPath()
	sharedClientMu.Lock()
	defer sharedClientMu.Unlock()
	if sharedClient != nil && sharedClientPath == sockPath {
		return sharedClient
	}
	if sharedClient != nil {
		sharedClient.CloseIdleConnections()
	}
	sharedClientPath = sockPath
	sharedClient = newSocketClientFor(sockPath)
	return sharedClient
}

// newSocketClient returns a socketClient that talks to the libpod REST API
// over the podman unix socket.
func newSocketClient() *socketClient {
	return newSocketClientFor(socketPath())
}

// newRawSocketClient returns the underlying *http.Client for callers that
// require a concrete *http.Client (such as logTail's test hook).
func newRawSocketClient() *http.Client {
	return newSocketClientFor(socketPath()).Client
}

func newSocketClientFor(sockPath string) *socketClient {
	tr := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", sockPath)
		},
		MaxIdleConns:        8,
		MaxIdleConnsPerHost: 4,
		IdleConnTimeout:     30 * time.Second,
	}
	return &socketClient{
		Client:    &http.Client{Transport: tr, Timeout: 10 * time.Second},
		noTimeout: &http.Client{Transport: tr},
	}
}
