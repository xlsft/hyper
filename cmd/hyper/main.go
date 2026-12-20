// Command hyper runs the node's Connect API on a private socket and optional mTLS.
package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"runtime"
	"syscall"
	"time"

	"connectrpc.com/connect"
	"github.com/xlsft/hyper/gen/hyper/v1/hyperv1connect"
	"github.com/xlsft/hyper/internal/compute"
	"github.com/xlsft/hyper/internal/service"
	"github.com/xlsft/hyper/internal/storage"
)

func mutualTLS(cert, key, ca string) (*tls.Config, error) {
	pair, err := tls.LoadX509KeyPair(cert, key)
	if err != nil {
		return nil, err
	}
	pem, err := os.ReadFile(ca)
	if err != nil {
		return nil, err
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(pem) {
		return nil, errors.New("invalid client CA")
	}
	return &tls.Config{MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{pair}, ClientCAs: pool, ClientAuth: tls.RequireAndVerifyClientCert}, nil
}

type nodeRuntime struct {
	platform string
	socket   string
	listen   func(network, address string) (net.Listener, error)
	remove   func(string) error
}

var system = nodeRuntime{
	platform: runtime.GOOS + "/" + runtime.GOARCH,
	socket:   "/run/hyper/hyper.sock",
	listen:   net.Listen,
	remove:   os.Remove,
}

var fatal = log.Fatal

func (n nodeRuntime) localSocket() (net.Listener, error) {
	path := n.socket
	info, err := os.Lstat(path)
	if err == nil {
		if info.Mode()&os.ModeSocket == 0 {
			return nil, fmt.Errorf("%s is not a socket", path)
		}
		conn, dialErr := net.DialTimeout("unix", path, time.Second)
		if dialErr == nil {
			conn.Close()
			return nil, errors.New("node already running")
		}
		if !errors.Is(dialErr, syscall.ECONNREFUSED) {
			return nil, dialErr
		}
		if err = n.remove(path); err != nil {
			return nil, err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	l, err := n.listen("unix", path)
	if err != nil {
		return nil, err
	}
	if err = os.Chmod(path, 0600); err != nil {
		l.Close()
		return nil, err
	}
	return l, nil
}

func (n nodeRuntime) run(ctx context.Context) error {
	if n.platform != "linux/amd64" {
		return errors.New("Hyper requires Linux amd64")
	}
	mux := http.NewServeMux()
	node := service.New(compute.Driver{}, storage.Local{Root: "/var/lib/hyper"})
	mux.Handle(hyperv1connect.NewHyperServiceHandler(node, connect.WithReadMaxBytes(2<<20)))
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 30 * time.Second, IdleTimeout: time.Minute, WriteTimeout: 2 * time.Minute}
	local, err := n.localSocket()
	if err != nil {
		return err
	}
	defer local.Close()
	failed := make(chan error, 2)
	if addr := os.Getenv("HYPER_LISTEN"); addr != "" {
		srv.TLSConfig, err = mutualTLS(os.Getenv("HYPER_TLS_CERT"), os.Getenv("HYPER_TLS_KEY"), os.Getenv("HYPER_TLS_CA"))
		if err != nil {
			return fmt.Errorf("mTLS configuration: %w", err)
		}
		listener, err := n.listen("tcp", addr)
		if err != nil {
			return err
		}
		defer listener.Close()
		go func() { failed <- srv.ServeTLS(listener, "", "") }()
	}
	go func() { failed <- srv.Serve(local) }()
	select {
	case <-ctx.Done():
	case err = <-failed:
	}
	deadline, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	return errors.Join(err, srv.Shutdown(deadline))
}

func main() {
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer cancel()
	if err := system.run(ctx); err != nil {
		fatal(err)
	}
}
