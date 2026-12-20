package main

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func testNode(t *testing.T) nodeRuntime {
	t.Helper()
	// Keep paths below sockaddr_un's limit even on hosts with long TMPDIRs.
	dir, err := os.MkdirTemp("/tmp", "hyper-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	n := system
	n.platform = "linux/amd64"
	n.socket = filepath.Join(dir, "api.sock")
	t.Setenv("HYPER_LISTEN", "")
	return n
}

func TestCommandRejectsUnsupportedPlatform(t *testing.T) {
	previous, die := system, fatal
	defer func() { system, fatal = previous, die }()
	system.platform = "linux/arm64"
	var reason string
	fatal = func(v ...any) { reason = fmt.Sprint(v...) }
	main()
	if reason != "Hyper requires Linux amd64" {
		t.Fatalf("unexpected startup failure %q", reason)
	}
}

func TestLocalSocket(t *testing.T) {
	n := testNode(t)
	first, err := n.localSocket()
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	st, err := os.Stat(n.socket)
	if err != nil || st.Mode().Perm() != 0600 {
		t.Fatalf("insecure socket: %v, %v", st, err)
	}
	if _, err = n.localSocket(); err == nil || err.Error() != "node already running" {
		t.Fatalf("duplicate listener: %v", err)
	}
	first.(*net.UnixListener).SetUnlinkOnClose(false)
	if err = first.Close(); err != nil {
		t.Fatal(err)
	}
	denied := n
	denied.remove = func(string) error { return os.ErrPermission }
	if _, err = denied.localSocket(); !errors.Is(err, os.ErrPermission) {
		t.Fatalf("unlink error: %v", err)
	}
	replacement, err := n.localSocket()
	if err != nil {
		t.Fatal(err)
	}
	replacement.Close()
}

func TestSocketFailures(t *testing.T) {
	n := testNode(t)
	if err := os.WriteFile(n.socket, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := n.run(t.Context()); err == nil || !strings.Contains(err.Error(), "not a socket") {
		t.Fatalf("regular file replaced: %v", err)
	}
	if data, err := os.ReadFile(n.socket); err != nil || string(data) != "keep" {
		t.Fatalf("lost file: %q, %v", data, err)
	}
	file := n.socket
	n.socket = filepath.Join(file, "sock")
	if _, err := n.localSocket(); !errors.Is(err, syscall.ENOTDIR) {
		t.Fatalf("stat error: %v", err)
	}
	n.socket = filepath.Join(filepath.Dir(file), "missing", "sock")
	if _, err := n.localSocket(); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("bind error: %v", err)
	}

	n.socket = file + ".datagram"
	other, err := net.ListenPacket("unixgram", n.socket)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	if _, err = n.localSocket(); err == nil {
		t.Fatal("removed live datagram socket")
	}
	if _, err = os.Stat(n.socket); err != nil {
		t.Fatal(err)
	}
}

func TestSocketDisappearsBeforeChmod(t *testing.T) {
	n := testNode(t)
	var socket net.Listener
	n.listen = func(network, path string) (net.Listener, error) {
		l, err := net.Listen(network, path)
		if err != nil {
			return nil, err
		}
		socket = l
		if err = os.Remove(path); err != nil {
			t.Fatal(err)
		}
		return l, nil
	}
	if _, err := n.localSocket(); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("chmod error: %v", err)
	}
	if err := socket.Close(); !errors.Is(err, net.ErrClosed) {
		t.Fatalf("leaked socket: %v", err)
	}
}

// Issue independent node and controller certificates from a short-lived test CA.
func certificates(t *testing.T) *tls.Config {
	t.Helper()
	dir := t.TempDir()
	write := func(name, kind string, der []byte) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: kind, Bytes: der}), 0600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	now := time.Now()
	ca := &x509.Certificate{SerialNumber: big.NewInt(1), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign, NotBefore: now.Add(-time.Hour), NotAfter: now.Add(time.Hour)}
	caPub, caKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	caDER, err := x509.CreateCertificate(rand.Reader, ca, ca, caPub, caKey)
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	caPath := write("ca.pem", "CERTIFICATE", caDER)
	parsed, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatal(err)
	}
	roots.AddCert(parsed)
	issue := func(id int64, usage x509.ExtKeyUsage) tls.Certificate {
		pub, key, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		cert := &x509.Certificate{SerialNumber: big.NewInt(id), DNSNames: []string{"hyper.test"}, ExtKeyUsage: []x509.ExtKeyUsage{usage}, NotBefore: ca.NotBefore, NotAfter: ca.NotAfter}
		raw, err := x509.CreateCertificate(rand.Reader, cert, ca, pub, caKey)
		if err != nil {
			t.Fatal(err)
		}
		return tls.Certificate{Certificate: [][]byte{raw}, PrivateKey: key}
	}
	node := issue(2, x509.ExtKeyUsageServerAuth)
	keyDER, err := x509.MarshalPKCS8PrivateKey(node.PrivateKey)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HYPER_TLS_CERT", write("node.pem", "CERTIFICATE", node.Certificate[0]))
	t.Setenv("HYPER_TLS_KEY", write("node.key", "PRIVATE KEY", keyDER))
	t.Setenv("HYPER_TLS_CA", caPath)
	return &tls.Config{ServerName: "hyper.test", RootCAs: roots, Certificates: []tls.Certificate{issue(3, x509.ExtKeyUsageClientAuth)}}
}

func TestTLSStartupFailures(t *testing.T) {
	n := testNode(t)
	certificates(t)
	t.Setenv("HYPER_LISTEN", "invalid-address")
	if err := n.run(t.Context()); err == nil || !strings.Contains(err.Error(), "missing port") {
		t.Fatalf("invalid address: %v", err)
	}
	for _, key := range []string{"HYPER_TLS_KEY", "HYPER_TLS_CA", "HYPER_TLS_CERT"} {
		t.Run(key, func(t *testing.T) {
			t.Setenv(key, filepath.Join(t.TempDir(), "missing"))
			if err := n.run(t.Context()); !errors.Is(err, os.ErrNotExist) || !strings.Contains(err.Error(), "mTLS configuration") {
				t.Fatalf("missing TLS file: %v", err)
			}
			if _, err := os.Stat(n.socket); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("socket leak: %v", err)
			}
		})
	}
	t.Setenv("HYPER_TLS_CA", os.Getenv("HYPER_TLS_KEY"))
	if err := n.run(t.Context()); err == nil || !strings.Contains(err.Error(), "invalid client CA") {
		t.Fatalf("invalid CA: %v", err)
	}
}

func TestServeFailure(t *testing.T) {
	n := testNode(t)
	listeners := make(chan net.Listener, 1)
	n.listen = func(network, path string) (net.Listener, error) {
		l, err := net.Listen(network, path)
		if err != nil {
			return nil, err
		}
		listeners <- l
		return l, nil
	}
	done := make(chan error, 1)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	go func() { done <- n.run(ctx) }()
	select {
	case l := <-listeners:
		// Keep the path in place until startup has secured the socket.
		l.(*net.UnixListener).SetUnlinkOnClose(false)
		l.Close()
	case err := <-done:
		t.Fatalf("startup: %v", err)
	}
	if err := <-done; !errors.Is(err, net.ErrClosed) {
		t.Fatalf("serve error: %v", err)
	}
}

func TestServeAndShutdown(t *testing.T) {
	n := testNode(t)
	client := certificates(t)
	t.Setenv("HYPER_LISTEN", "127.0.0.1:0")
	addresses := make(chan string, 1)
	n.listen = func(network, addr string) (net.Listener, error) {
		l, err := net.Listen(network, addr)
		if err == nil && network == "tcp" {
			addresses <- l.Addr().String()
		}
		return l, err
	}
	done := make(chan error, 1)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	go func() { done <- n.run(ctx) }()
	var address string
	select {
	case address = <-addresses:
	case err := <-done:
		t.Fatalf("startup: %v", err)
	}
	health := func(url string, transport *http.Transport, wantOK bool) {
		t.Helper()
		defer transport.CloseIdleConnections()
		c := http.Client{Timeout: 3 * time.Second, Transport: transport}
		res, err := c.Get(url + "/healthz")
		if err != nil {
			if wantOK {
				t.Fatal(err)
			}
			return
		}
		defer res.Body.Close()
		if !wantOK || res.StatusCode != http.StatusNoContent {
			t.Fatalf("unexpected health response %s", res.Status)
		}
		if res.TLS != nil && res.TLS.Version != tls.VersionTLS13 {
			t.Fatalf("TLS version %d", res.TLS.Version)
		}
	}
	health("http://localhost", &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		var dialer net.Dialer
		return dialer.DialContext(ctx, "unix", n.socket)
	}}, true)
	url := "https://" + address
	health(url, &http.Transport{TLSClientConfig: client}, true)
	anonymous := client.Clone()
	anonymous.Certificates = nil
	health(url, &http.Transport{TLSClientConfig: anonymous}, false)
	invalid := client.Clone()
	invalid.Certificates = certificates(t).Certificates
	health(url, &http.Transport{TLSClientConfig: invalid}, false)
	legacy := client.Clone()
	legacy.MaxVersion = tls.VersionTLS12
	health(url, &http.Transport{TLSClientConfig: legacy}, false)
	health(url, &http.Transport{TLSClientConfig: client}, true)
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(n.socket); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("socket leak: %v", err)
	}
	if conn, err := net.DialTimeout("tcp", address, time.Second); err == nil {
		conn.Close()
		t.Fatal("listener remained open")
	}
}
