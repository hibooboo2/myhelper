package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/rsa"
	"encoding/pem"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

func makeClientKey(t *testing.T) (string, ssh.PublicKey) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	sshPub, err := ssh.NewPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	block, err := ssh.MarshalPrivateKey(priv, "")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "id_ed25519")
	if err := os.WriteFile(path, pem.EncodeToMemory(block), 0o600); err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(signer.PublicKey().Marshal(), sshPub.Marshal()) {
		t.Fatal("generated public key does not match signer")
	}
	return path, sshPub
}

func newEd25519HostSigner(t *testing.T) ssh.Signer {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	return signer
}

func newRSAHostSigner(t *testing.T) ssh.Signer {
	t.Helper()
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	return signer
}

type testSSHServer struct {
	addr string
}

type directTCPIPPayload struct {
	DestAddr   string
	DestPort   uint32
	OriginAddr string
	OriginPort uint32
}

func startTestSSHServer(t *testing.T, authorized ssh.PublicKey, hostKeys ...ssh.Signer) testSSHServer {
	t.Helper()
	serverConfig := &ssh.ServerConfig{
		PublicKeyCallback: func(_ ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			if bytes.Equal(key.Marshal(), authorized.Marshal()) {
				return &ssh.Permissions{}, nil
			}
			return nil, errors.New("unauthorized test key")
		},
	}
	for _, signer := range hostKeys {
		serverConfig.AddHostKey(signer)
	}

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })

	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go serveTestSSHConn(conn, serverConfig)
		}
	}()
	return testSSHServer{addr: listener.Addr().String()}
}

func serveTestSSHConn(conn net.Conn, serverConfig *ssh.ServerConfig) {
	defer conn.Close()
	serverConn, chans, reqs, err := ssh.NewServerConn(conn, serverConfig)
	if err != nil {
		return
	}
	defer serverConn.Close()
	go ssh.DiscardRequests(reqs)

	for newChan := range chans {
		if newChan.ChannelType() != "direct-tcpip" {
			_ = newChan.Reject(ssh.UnknownChannelType, "only direct-tcpip is supported")
			continue
		}
		var request directTCPIPPayload
		if err := ssh.Unmarshal(newChan.ExtraData(), &request); err != nil {
			_ = newChan.Reject(ssh.ConnectionFailed, err.Error())
			continue
		}
		target, err := net.DialTimeout("tcp", net.JoinHostPort(request.DestAddr, strconv.Itoa(int(request.DestPort))), 2*time.Second)
		if err != nil {
			_ = newChan.Reject(ssh.ConnectionFailed, err.Error())
			continue
		}
		channel, channelReqs, err := newChan.Accept()
		if err != nil {
			_ = target.Close()
			continue
		}
		go ssh.DiscardRequests(channelReqs)
		go proxyTestChannel(channel, target)
	}
}

func proxyTestChannel(channel ssh.Channel, target net.Conn) {
	done := make(chan struct{}, 2)
	go func() {
		_, _ = io.Copy(channel, target)
		done <- struct{}{}
	}()
	go func() {
		_, _ = io.Copy(target, channel)
		done <- struct{}{}
	}()
	<-done
	_ = channel.Close()
	_ = target.Close()
}

func startEchoServer(t *testing.T) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				_, _ = io.Copy(conn, conn)
			}()
		}
	}()
	return listener.Addr().String()
}

func sshPort(t *testing.T, addr string) int {
	t.Helper()
	_, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		t.Fatal(err)
	}
	return port
}

func sshTestConfig(t *testing.T, hops []SSHHost, insecure bool, knownHostsPath string, timeout string) *Config {
	t.Helper()
	cfg := &Config{
		Connections: map[string]ConnectionConfig{
			"test": {
				Host:     "db.invalid",
				Database: "db",
				User:     "db_user",
				SSH: &SSHConfig{
					Hops:                  hops,
					Timeout:               timeout,
					InsecureIgnoreHostKey: insecure,
					KnownHostsPath:        knownHostsPath,
				},
			},
		},
	}
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	return cfg
}

func TestSSHDialerChainsHops(t *testing.T) {
	keyPath, clientKey := makeClientKey(t)
	hop1 := startTestSSHServer(t, clientKey, newEd25519HostSigner(t))
	hop2 := startTestSSHServer(t, clientKey, newEd25519HostSigner(t))
	echoAddr := startEchoServer(t)

	cfg := sshTestConfig(t, []SSHHost{
		{Host: "127.0.0.1", Port: sshPort(t, hop1.addr), User: "jump_user", KeyPath: keyPath},
		{Host: "127.0.0.1", Port: sshPort(t, hop2.addr), User: "target_user", KeyPath: keyPath},
	}, true, "", "5s")

	dialer, err := newSSHDialer("test", cfg.Connections["test"].SSH)
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, err := dialer.DialContext(ctx, "tcp", echoAddr)
	if err != nil {
		t.Fatalf("DialContext: %v", err)
	}
	defer conn.Close()

	payload := []byte("hello through two hops")
	if _, err := conn.Write(payload); err != nil {
		t.Fatalf("write: %v", err)
	}
	got := make([]byte, len(payload))
	if _, err := io.ReadFull(conn, got); err != nil {
		t.Fatalf("read: %v", err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("echo = %q, want %q", got, payload)
	}
	if err := conn.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
}

func TestSSHDialerKnownHostsWithDefaultAlgorithmOrder(t *testing.T) {
	keyPath, clientKey := makeClientKey(t)
	ed25519Signer := newEd25519HostSigner(t)
	rsaSigner := newRSAHostSigner(t)
	server := startTestSSHServer(t, clientKey, rsaSigner, ed25519Signer)

	knownHostsPath := filepath.Join(t.TempDir(), "known_hosts")
	line := knownhosts.Line([]string{server.addr}, ed25519Signer.PublicKey())
	if err := os.WriteFile(knownHostsPath, []byte(line+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg := sshTestConfig(t, []SSHHost{
		{Host: "127.0.0.1", Port: sshPort(t, server.addr), User: "jump_user", KeyPath: keyPath},
	}, false, knownHostsPath, "5s")
	dialer, err := newSSHDialer("test", cfg.Connections["test"].SSH)
	if err != nil {
		t.Fatal(err)
	}
	echoAddr := startEchoServer(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, err := dialer.DialContext(ctx, "tcp", echoAddr)
	if err != nil {
		t.Fatalf("DialContext with known_hosts: %v", err)
	}
	_ = conn.Close()

	// A known_hosts file with a different key must fail verification.
	wrongPath := filepath.Join(t.TempDir(), "known_hosts_wrong")
	wrongLine := knownhosts.Line([]string{server.addr}, newEd25519HostSigner(t).PublicKey())
	if err := os.WriteFile(wrongPath, []byte(wrongLine+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg = sshTestConfig(t, []SSHHost{
		{Host: "127.0.0.1", Port: sshPort(t, server.addr), User: "jump_user", KeyPath: keyPath},
	}, false, wrongPath, "5s")
	dialer, err = newSSHDialer("test", cfg.Connections["test"].SSH)
	if err != nil {
		t.Fatal(err)
	}
	if conn, err := dialer.DialContext(ctx, "tcp", echoAddr); err == nil {
		_ = conn.Close()
		t.Fatal("DialContext accepted a host key mismatch")
	}
}

func TestSSHDialerHandshakeTimeout(t *testing.T) {
	keyPath, clientKey := makeClientKey(t)
	_ = clientKey

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	var mu sync.Mutex
	var accepted []net.Conn
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			accepted = append(accepted, conn)
			mu.Unlock()
		}
	}()
	t.Cleanup(func() {
		mu.Lock()
		defer mu.Unlock()
		for _, conn := range accepted {
			_ = conn.Close()
		}
	})

	cfg := sshTestConfig(t, []SSHHost{
		{Host: "127.0.0.1", Port: sshPort(t, listener.Addr().String()), User: "user", KeyPath: keyPath},
	}, true, "", "150ms")
	dialer, err := newSSHDialer("test", cfg.Connections["test"].SSH)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	start := time.Now()
	if conn, err := dialer.DialContext(ctx, "tcp", "127.0.0.1:1"); err == nil {
		_ = conn.Close()
		t.Fatal("DialContext succeeded against a non-SSH listener")
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("handshake timeout took %s, want under 2s", elapsed)
	}
}

func TestNewSSHDialerReportsMissingKey(t *testing.T) {
	cfg := sshTestConfig(t, []SSHHost{
		{Host: "127.0.0.1", User: "user", KeyPath: filepath.Join(t.TempDir(), "missing-key")},
	}, true, "", "1s")
	_, err := newSSHDialer("test", cfg.Connections["test"].SSH)
	if err == nil || !strings.Contains(err.Error(), "read SSH key") {
		t.Fatalf("newSSHDialer error = %v, want missing SSH key error", err)
	}
}
