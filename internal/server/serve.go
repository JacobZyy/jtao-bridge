package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"
)

func (b *Bridge) Serve(addr string, stdout io.Writer) error {
	host, _, err := net.SplitHostPort(addr)
	if err != nil || !loopbackHost(host) {
		return fmt.Errorf("serve address %q must specify a loopback host and port", addr)
	}
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	defer listener.Close()
	if !listener.Addr().(*net.TCPAddr).IP.IsLoopback() {
		return fmt.Errorf("serve address %q did not resolve to loopback", addr)
	}
	if _, err := fmt.Fprintf(stdout, "jtao-bridge listening on http://%s\n", listener.Addr()); err != nil {
		return err
	}

	b.configMu.Lock()
	b.serving = true
	b.restartBot(b.currentConfig())
	b.StartReconciler()
	b.StartPoller()
	b.configMu.Unlock()

	handler := b.Handler()
	server := &http.Server{
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		IdleTimeout:       time.Minute,
		BaseContext:       func(net.Listener) context.Context { return b.ctx },
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			host, _, err := net.SplitHostPort(r.Host)
			if err != nil {
				host = strings.Trim(r.Host, "[]")
			}
			if !loopbackHost(host) {
				writeError(w, http.StatusForbidden, errors.New("jtao-bridge requires a loopback HTTP host"))
				return
			}
			handler.ServeHTTP(w, r)
		}),
	}
	stopped := make(chan error, 1)
	stop := context.AfterFunc(b.ctx, func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := server.Shutdown(ctx); err != nil {
			stopped <- errors.Join(err, server.Close())
			return
		}
		stopped <- nil
	})
	err = server.Serve(listener)
	if errors.Is(err, http.ErrServerClosed) {
		err = nil
	}
	if !stop() {
		err = errors.Join(err, <-stopped)
	}
	return err
}

func loopbackHost(host string) bool {
	return strings.EqualFold(host, "localhost") || net.ParseIP(host).IsLoopback()
}
