package httpapi

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"os"
	"strings"
	"time"

	"github.com/yuxincs/loom/backend/internal/library"
)

type Listeners struct {
	local, mobile net.Listener
	config        *tls.Config
}

func (l Listeners) Close() {
	if l.local != nil {
		_ = l.local.Close()
	}
	if l.mobile != nil {
		_ = l.mobile.Close()
	}
}

// Bind reserves the development and optional device ports before starting workers.
func Bind() (Listeners, error) {
	var l Listeners
	bind, configured := os.LookupEnv("LOOM_BIND")
	if !configured {
		bind = "127.0.0.1:8020"
	}
	if port, ok := strings.CutPrefix(bind, "localhost:"); ok {
		bind = "127.0.0.1:" + port
	}
	addr, err := netip.ParseAddrPort(bind)
	if err != nil {
		return l, errors.New("Expected a loopback address and port for LOOM_BIND")
	}
	if !addr.Addr().IsLoopback() {
		return l, errors.New("LOOM_BIND must use loopback. Use LOOM_HTTPS_BIND with a certificate and key for device access.")
	}
	mobile, haveMobile := os.LookupEnv("LOOM_HTTPS_BIND")
	cert, haveCert := os.LookupEnv("LOOM_TLS_CERT")
	key, haveKey := os.LookupEnv("LOOM_TLS_KEY")
	if haveMobile || haveCert || haveKey {
		if !haveMobile || !haveCert || !haveKey {
			return l, errors.New("Device access requires LOOM_HTTPS_BIND, LOOM_TLS_CERT and LOOM_TLS_KEY together")
		}
		if _, err = netip.ParseAddrPort(mobile); err != nil {
			return l, errors.New("Expected an IP address and port for LOOM_HTTPS_BIND")
		}
		pair, err := tls.LoadX509KeyPair(cert, key)
		if err != nil {
			return l, fmt.Errorf("Read the Loom TLS certificate chain and private key: %w", err)
		}
		l.config = &tls.Config{Certificates: []tls.Certificate{pair}, MinVersion: tls.VersionTLS12}
		l.mobile, err = net.Listen("tcp", mobile)
		if err != nil {
			return l, fmt.Errorf("Bind LOOM_HTTPS_BIND: %w", err)
		}
	}
	l.local, err = net.Listen("tcp", addr.String())
	if err != nil {
		l.Close()
		return l, fmt.Errorf("Bind LOOM_BIND: %w", err)
	}
	return l, nil
}

// Serve shares one request handler and preview concurrency limit across listeners.
func (l Listeners) Serve(ctx context.Context, lib *library.Library) error {
	api := &server{lib: lib, render: make(chan struct{}, 4)}
	routes := api.routes()
	done := make(chan error, 2)
	var servers []*http.Server
	for _, listener := range []net.Listener{l.local, l.mobile} {
		if listener == nil {
			continue
		}
		local := listener == l.local
		s := &http.Server{
			Handler:           api.handler(routes, local),
			ReadHeaderTimeout: 10 * time.Second,
			IdleTimeout:       90 * time.Second,
			BaseContext:       func(net.Listener) context.Context { return ctx },
		}
		if !local {
			s.TLSConfig = l.config
		}
		servers = append(servers, s)
		go func() {
			if local {
				done <- s.Serve(listener)
			} else {
				done <- s.ServeTLS(listener, "", "")
			}
		}()
	}
	var err error
	select {
	case <-ctx.Done():
	case err = <-done:
	}
	shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for _, s := range servers {
		if s.Shutdown(shutdown) != nil {
			_ = s.Close()
		}
	}
	return err
}
