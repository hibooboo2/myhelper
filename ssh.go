package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"strconv"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

type sshDialer struct {
	hops    []sshHop
	timeout time.Duration
}

type sshHop struct {
	address string
	config  *ssh.ClientConfig
}

func newSSHDialer(connName string, cfg *SSHConfig) (*sshDialer, error) {
	if cfg == nil || len(cfg.Hops) == 0 {
		return nil, fmt.Errorf("connection %q: no SSH hops configured", connName)
	}

	var hostKeyCallback ssh.HostKeyCallback
	if cfg.InsecureIgnoreHostKey {
		hostKeyCallback = ssh.InsecureIgnoreHostKey()
	} else {
		knownHostsPath, err := expandHome(cfg.KnownHostsPath)
		if err != nil {
			return nil, fmt.Errorf("connection %q: known_hosts path: %w", connName, err)
		}
		hostKeyCallback, err = knownhosts.New(knownHostsPath)
		if err != nil {
			return nil, fmt.Errorf("connection %q: load known_hosts: %w", connName, err)
		}
	}

	d := &sshDialer{timeout: cfg.timeout}
	hostKeyAlgorithms := cfg.HostKeyAlgorithms
	if len(hostKeyAlgorithms) == 0 {
		hostKeyAlgorithms = defaultHostKeyAlgorithms
	}
	for i, hopCfg := range cfg.Hops {
		label := fmt.Sprintf("connection %q: SSH hop %d (%s)", connName, i+1, hopCfg.Host)
		auth, err := sshAuthMethods(hopCfg)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", label, err)
		}
		address := net.JoinHostPort(hopCfg.Host, strconv.Itoa(hopCfg.Port))
		d.hops = append(d.hops, sshHop{
			address: address,
			config: &ssh.ClientConfig{
				User:              hopCfg.User,
				Auth:              auth,
				HostKeyCallback:   hostKeyCallback,
				HostKeyAlgorithms: append([]string(nil), hostKeyAlgorithms...),
				Timeout:           cfg.timeout,
			},
		})
	}
	return d, nil
}

// defaultHostKeyAlgorithms prefers Ed25519 like OpenSSH. The x/crypto default
// puts RSA first, which can fail known_hosts checks when the file only has the
// server's Ed25519 key.
var defaultHostKeyAlgorithms = []string{
	ssh.KeyAlgoED25519,
	ssh.KeyAlgoECDSA256,
	ssh.KeyAlgoECDSA384,
	ssh.KeyAlgoECDSA521,
	ssh.KeyAlgoRSASHA512,
	ssh.KeyAlgoRSASHA256,
	ssh.KeyAlgoRSA,
}

func sshAuthMethods(hopCfg SSHHost) ([]ssh.AuthMethod, error) {
	var auth []ssh.AuthMethod
	if hopCfg.KeyPath != "" {
		keyPath, err := expandHome(hopCfg.KeyPath)
		if err != nil {
			return nil, fmt.Errorf("key path: %w", err)
		}
		keyData, err := os.ReadFile(keyPath)
		if err != nil {
			return nil, fmt.Errorf("read SSH key: %w", err)
		}
		var signer ssh.Signer
		if hopCfg.KeyPassphrase != "" {
			signer, err = ssh.ParsePrivateKeyWithPassphrase(keyData, []byte(hopCfg.KeyPassphrase))
		} else {
			signer, err = ssh.ParsePrivateKey(keyData)
		}
		if err != nil {
			return nil, fmt.Errorf("parse SSH key %q: %w", keyPath, err)
		}
		auth = append(auth, ssh.PublicKeys(signer))
	}
	if hopCfg.Password != "" {
		auth = append(auth, ssh.Password(hopCfg.Password))
	}
	if len(auth) == 0 {
		return nil, errors.New("no SSH key or password is configured")
	}
	return auth, nil
}

// DialContext opens the SSH jump chain and returns a TCP connection to address
// through the final SSH host. Closing the returned connection closes the chain.
func (d *sshDialer) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	if network != "tcp" && network != "tcp4" && network != "tcp6" {
		return nil, fmt.Errorf("SSH tunnel: network %q is not supported", network)
	}

	var clients []*ssh.Client
	cleanup := func() {
		for i := len(clients) - 1; i >= 0; i-- {
			_ = clients[i].Close()
		}
	}

	for i, hop := range d.hops {
		var raw net.Conn
		var err error
		if i == 0 {
			dialer := &net.Dialer{Timeout: d.timeout}
			raw, err = dialer.DialContext(ctx, network, hop.address)
		} else {
			raw, err = clients[len(clients)-1].DialContext(ctx, "tcp", hop.address)
		}
		if err != nil {
			cleanup()
			return nil, fmt.Errorf("SSH hop %d (%s): %w", i+1, hop.address, err)
		}

		client, err := d.handshake(ctx, raw, hop)
		if err != nil {
			_ = raw.Close()
			cleanup()
			return nil, fmt.Errorf("SSH hop %d (%s): %w", i+1, hop.address, err)
		}
		clients = append(clients, client)
	}

	conn, err := clients[len(clients)-1].DialContext(ctx, "tcp", address)
	if err != nil {
		cleanup()
		return nil, fmt.Errorf("database address %s through SSH: %w", address, err)
	}
	return &tunnelConn{Conn: conn, clients: clients}, nil
}

func (d *sshDialer) handshake(ctx context.Context, raw net.Conn, hop sshHop) (*ssh.Client, error) {
	deadline := time.Now().Add(d.timeout)
	if ctxDeadline, ok := ctx.Deadline(); ok && ctxDeadline.Before(deadline) {
		deadline = ctxDeadline
	}
	// SSH channels do not support SetDeadline, so close the connection on
	// timeout or cancellation instead.
	timer := time.AfterFunc(time.Until(deadline), func() { _ = raw.Close() })
	stopClose := context.AfterFunc(ctx, func() { _ = raw.Close() })

	sshConn, chans, reqs, err := ssh.NewClientConn(raw, hop.address, hop.config)
	stopClose()
	timerStopped := timer.Stop()
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		if !timerStopped || time.Now().After(deadline) {
			return nil, fmt.Errorf("handshake timed out after %s", d.timeout)
		}
		return nil, fmt.Errorf("handshake: %w", err)
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		_ = sshConn.Close()
		return nil, ctxErr
	}
	if !timerStopped {
		_ = sshConn.Close()
		return nil, fmt.Errorf("handshake timed out after %s", d.timeout)
	}
	return ssh.NewClient(sshConn, chans, reqs), nil
}

type tunnelConn struct {
	net.Conn
	once     sync.Once
	clients  []*ssh.Client
	closeErr error
}

func (c *tunnelConn) Close() error {
	c.once.Do(func() {
		c.closeErr = c.Conn.Close()
		for i := len(c.clients) - 1; i >= 0; i-- {
			_ = c.clients[i].Close()
		}
	})
	return c.closeErr
}

// SSH channels do not support deadlines. Cancellation closes the tunnel.
func (c *tunnelConn) SetDeadline(time.Time) error      { return nil }
func (c *tunnelConn) SetReadDeadline(time.Time) error  { return nil }
func (c *tunnelConn) SetWriteDeadline(time.Time) error { return nil }
