package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

const (
	defaultMaxRows      = 200
	defaultQueryTimeout = 900 * time.Second
	defaultSSHTimeout   = 60 * time.Second
	defaultKnownHosts   = "~/.ssh/known_hosts"
	defaultIdentityKey  = "~/.ssh/id_ed25519"
)

type Config struct {
	DefaultConnection string                      `json:"default_connection"`
	MaxRows           int                         `json:"max_rows,omitempty"`
	QueryTimeout      string                      `json:"query_timeout,omitempty"`
	Connections       map[string]ConnectionConfig `json:"connections"`

	maxRows      int
	queryTimeout time.Duration
}

type ConnectionConfig struct {
	Driver      string            `json:"driver,omitempty"`
	Host        string            `json:"host"`
	Port        int               `json:"port,omitempty"`
	Database    string            `json:"database"`
	User        string            `json:"user"`
	Password    string            `json:"password,omitempty"`
	PasswordEnv string            `json:"password_env,omitempty"`
	SSLMode     string            `json:"sslmode,omitempty"`
	Params      map[string]string `json:"params,omitempty"`
	SSH         *SSHConfig        `json:"ssh,omitempty"`
}

type SSHConfig struct {
	Hops                  []SSHHost `json:"hops"`
	Timeout               string    `json:"timeout,omitempty"`
	KnownHostsPath        string    `json:"known_hosts_path,omitempty"`
	HostKeyAlgorithms     []string  `json:"host_key_algorithms,omitempty"`
	InsecureIgnoreHostKey bool      `json:"insecure_ignore_host_key,omitempty"`

	timeout time.Duration
}

type SSHHost struct {
	Host             string `json:"host"`
	Port             int    `json:"port,omitempty"`
	User             string `json:"user"`
	KeyPath          string `json:"key_path,omitempty"`
	KeyPassphrase    string `json:"key_passphrase,omitempty"`
	KeyPassphraseEnv string `json:"key_passphrase_env,omitempty"`
	Password         string `json:"password,omitempty"`
	PasswordEnv      string `json:"password_env,omitempty"`
}

func defaultConfigPath() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return "myhelper-config.json"
	}
	return filepath.Join(home, ".config", "myhelper", "config.json")
}

func loadConfig(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config %q: %w", path, err)
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var cfg Config
	if err := dec.Decode(&cfg); err != nil {
		return nil, fmt.Errorf("parse config %q: %w", path, err)
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("parse config %q: unexpected data after JSON object", path)
	}
	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("config %q: %w", path, err)
	}
	return &cfg, nil
}

func (c *Config) Validate() error {
	if c.MaxRows == 0 {
		c.MaxRows = defaultMaxRows
	}
	if c.MaxRows < 1 {
		return errors.New("max_rows must be positive")
	}
	c.maxRows = c.MaxRows

	queryTimeout := c.QueryTimeout
	if queryTimeout == "" {
		queryTimeout = defaultQueryTimeout.String()
	}
	d, err := time.ParseDuration(queryTimeout)
	if err != nil || d <= 0 {
		return fmt.Errorf("query_timeout %q must be a positive duration", c.QueryTimeout)
	}
	c.queryTimeout = d

	if len(c.Connections) == 0 {
		return errors.New("connections must contain at least one connection")
	}
	if c.DefaultConnection == "" {
		if len(c.Connections) == 1 {
			for name := range c.Connections {
				c.DefaultConnection = name
			}
		} else {
			return errors.New("default_connection is required when more than one connection is configured")
		}
	}
	if _, ok := c.Connections[c.DefaultConnection]; !ok {
		return fmt.Errorf("default_connection %q is not defined", c.DefaultConnection)
	}

	names := c.ConnectionNames()
	for _, name := range names {
		conn := c.Connections[name]
		if err := validateConnection(name, &conn); err != nil {
			return err
		}
		c.Connections[name] = conn
	}
	return nil
}

func validateConnection(name string, conn *ConnectionConfig) error {
	switch strings.ToLower(strings.TrimSpace(conn.Driver)) {
	case "", "postgres", "postgresql", "cockroach", "cockroachdb":
		conn.Driver = "postgres"
	default:
		return fmt.Errorf("connection %q: driver %q is not supported; use postgres", name, conn.Driver)
	}
	conn.Host = strings.TrimSpace(conn.Host)
	if conn.Host == "" {
		return fmt.Errorf("connection %q: host is required", name)
	}
	if conn.Port == 0 {
		conn.Port = 5432
	}
	if conn.Port < 1 || conn.Port > 65535 {
		return fmt.Errorf("connection %q: port %d is out of range", name, conn.Port)
	}
	if strings.TrimSpace(conn.Database) == "" {
		return fmt.Errorf("connection %q: database is required", name)
	}
	if strings.TrimSpace(conn.User) == "" {
		return fmt.Errorf("connection %q: user is required", name)
	}
	if conn.PasswordEnv != "" {
		value, ok := os.LookupEnv(conn.PasswordEnv)
		if !ok {
			return fmt.Errorf("connection %q: password_env %q is not set", name, conn.PasswordEnv)
		}
		conn.Password = value
	}
	if conn.SSLMode == "" {
		conn.SSLMode = "disable"
	}
	switch conn.SSLMode {
	case "disable", "allow", "prefer", "require", "verify-ca", "verify-full":
	default:
		return fmt.Errorf("connection %q: invalid sslmode %q", name, conn.SSLMode)
	}
	if conn.SSH != nil {
		if err := validateSSH(name, conn.SSH); err != nil {
			return err
		}
	}
	return nil
}

func validateSSH(connName string, sshCfg *SSHConfig) error {
	if len(sshCfg.Hops) == 0 {
		return fmt.Errorf("connection %q: ssh.hops must contain at least one host", connName)
	}
	timeout := sshCfg.Timeout
	if timeout == "" {
		timeout = defaultSSHTimeout.String()
	}
	parsedTimeout, err := time.ParseDuration(timeout)
	if err != nil || parsedTimeout <= 0 {
		return fmt.Errorf("connection %q: ssh.timeout %q must be a positive duration", connName, sshCfg.Timeout)
	}
	sshCfg.timeout = parsedTimeout
	if !sshCfg.InsecureIgnoreHostKey && sshCfg.KnownHostsPath == "" {
		sshCfg.KnownHostsPath = defaultKnownHosts
	}

	for i := range sshCfg.Hops {
		hop := &sshCfg.Hops[i]
		label := fmt.Sprintf("connection %q: ssh hop %d", connName, i+1)
		hop.Host = strings.TrimSpace(hop.Host)
		if hop.Host == "" {
			return fmt.Errorf("%s: host is required", label)
		}
		if hop.Port == 0 {
			hop.Port = 22
		}
		if hop.Port < 1 || hop.Port > 65535 {
			return fmt.Errorf("%s: port %d is out of range", label, hop.Port)
		}
		hop.User = strings.TrimSpace(hop.User)
		if hop.User == "" {
			return fmt.Errorf("%s: user is required", label)
		}
		if hop.KeyPassphraseEnv != "" {
			value, ok := os.LookupEnv(hop.KeyPassphraseEnv)
			if !ok {
				return fmt.Errorf("%s: key_passphrase_env %q is not set", label, hop.KeyPassphraseEnv)
			}
			hop.KeyPassphrase = value
		}
		if hop.PasswordEnv != "" {
			value, ok := os.LookupEnv(hop.PasswordEnv)
			if !ok {
				return fmt.Errorf("%s: password_env %q is not set", label, hop.PasswordEnv)
			}
			hop.Password = value
		}
		if hop.KeyPath == "" && hop.Password == "" {
			hop.KeyPath = defaultIdentityKey
		}
	}
	return nil
}

func (c *Config) ConnectionNames() []string {
	names := make([]string, 0, len(c.Connections))
	for name := range c.Connections {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func expandHome(path string) (string, error) {
	if path == "" {
		return "", nil
	}
	if path == "~" {
		return os.UserHomeDir()
	}
	if strings.HasPrefix(path, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		return filepath.Join(home, path[2:]), nil
	}
	return path, nil
}
