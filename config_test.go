package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeConfigFile(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestLoadConfigDefaultsAndEnvPassword(t *testing.T) {
	t.Setenv("TEST_DB_PASSWORD", "from-env")
	path := writeConfigFile(t, `{
		"query_timeout": "12s",
		"connections": {
			"lab": {
				"driver": "cockroachdb",
				"host": "db.example.test",
				"database": "lab",
				"user": "lab_user",
				"password_env": "TEST_DB_PASSWORD",
				"sslmode": "require",
				"ssh": {
					"hops": [
						{"host": "jump.example.test", "user": "jump_user"},
						{"host": "target.example.test", "user": "target_user", "port": 2222}
					]
				}
			}
		}
	}`)

	cfg, err := loadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.DefaultConnection != "lab" {
		t.Fatalf("default connection = %q, want lab", cfg.DefaultConnection)
	}
	if cfg.maxRows != defaultMaxRows || cfg.MaxRows != defaultMaxRows {
		t.Fatalf("max rows = %d/%d, want %d", cfg.maxRows, cfg.MaxRows, defaultMaxRows)
	}
	if cfg.queryTimeout != 12*time.Second {
		t.Fatalf("query timeout = %s, want 12s", cfg.queryTimeout)
	}
	conn := cfg.Connections["lab"]
	if conn.Driver != "postgres" {
		t.Fatalf("driver = %q, want postgres", conn.Driver)
	}
	if conn.Port != 5432 {
		t.Fatalf("port = %d, want 5432", conn.Port)
	}
	if conn.Password != "from-env" {
		t.Fatal("password was not loaded from password_env")
	}
	if conn.SSH == nil || len(conn.SSH.Hops) != 2 {
		t.Fatalf("ssh config = %#v, want 2 hops", conn.SSH)
	}
	if conn.SSH.timeout != defaultSSHTimeout {
		t.Fatalf("ssh timeout = %s, want %s", conn.SSH.timeout, defaultSSHTimeout)
	}
	if conn.SSH.KnownHostsPath != defaultKnownHosts {
		t.Fatalf("known_hosts = %q, want %q", conn.SSH.KnownHostsPath, defaultKnownHosts)
	}
	hop1 := conn.SSH.Hops[0]
	if hop1.Port != 22 || hop1.KeyPath != defaultIdentityKey {
		t.Fatalf("hop 1 = %#v, want default port and key", hop1)
	}
	hop2 := conn.SSH.Hops[1]
	if hop2.Port != 2222 {
		t.Fatalf("hop 2 port = %d, want 2222", hop2.Port)
	}
}

func TestConfigValidationErrors(t *testing.T) {
	tests := []struct {
		name    string
		config  string
		wantErr string
	}{
		{
			name:    "unknown field",
			config:  `{"connections": {"a": {"host":"h","database":"d","user":"u","unknown":1}}}`,
			wantErr: "unknown field",
		},
		{
			name:    "no connections",
			config:  `{"connections": {}}`,
			wantErr: "at least one connection",
		},
		{
			name:    "missing default with multiple connections",
			config:  `{"connections": {"a": {"host":"h","database":"d","user":"u"}, "b": {"host":"h2","database":"d","user":"u"}}}`,
			wantErr: "default_connection is required",
		},
		{
			name:    "default not defined",
			config:  `{"default_connection":"missing","connections": {"a": {"host":"h","database":"d","user":"u"}}}`,
			wantErr: "is not defined",
		},
		{
			name:    "unsupported driver",
			config:  `{"connections": {"a": {"driver":"oracle","host":"h","database":"d","user":"u"}}}`,
			wantErr: "is not supported",
		},
		{
			name:    "missing host",
			config:  `{"connections": {"a": {"database":"d","user":"u"}}}`,
			wantErr: "host is required",
		},
		{
			name:    "missing database",
			config:  `{"connections": {"a": {"host":"h","user":"u"}}}`,
			wantErr: "database is required",
		},
		{
			name:    "missing user",
			config:  `{"connections": {"a": {"host":"h","database":"d"}}}`,
			wantErr: "user is required",
		},
		{
			name:    "bad sslmode",
			config:  `{"connections": {"a": {"host":"h","database":"d","user":"u","sslmode":"sometimes"}}}`,
			wantErr: "invalid sslmode",
		},
		{
			name:    "password env not set",
			config:  `{"connections": {"a": {"host":"h","database":"d","user":"u","password_env":"MISSING_TEST_PASSWORD"}}}`,
			wantErr: "password_env",
		},
		{
			name:    "bad query timeout",
			config:  `{"query_timeout":"soon","connections": {"a": {"host":"h","database":"d","user":"u"}}}`,
			wantErr: "query_timeout",
		},
		{
			name:    "bad max rows",
			config:  `{"max_rows":-1,"connections": {"a": {"host":"h","database":"d","user":"u"}}}`,
			wantErr: "max_rows",
		},
		{
			name:    "ssh without hops",
			config:  `{"connections": {"a": {"host":"h","database":"d","user":"u","ssh":{}}}}`,
			wantErr: "at least one host",
		},
		{
			name:    "ssh hop missing user",
			config:  `{"connections": {"a": {"host":"h","database":"d","user":"u","ssh":{"hops":[{"host":"jump"}]}}}}`,
			wantErr: "user is required",
		},
		{
			name:    "ssh bad timeout",
			config:  `{"connections": {"a": {"host":"h","database":"d","user":"u","ssh":{"timeout":"later","hops":[{"host":"jump","user":"u"}]}}}}`,
			wantErr: "ssh.timeout",
		},
		{
			name:    "trailing json",
			config:  `{"connections":{"a":{"host":"h","database":"d","user":"u"}}} {}`,
			wantErr: "unexpected data",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := loadConfig(writeConfigFile(t, tc.config))
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("loadConfig error = %v, want containing %q", err, tc.wantErr)
			}
		})
	}
}

func TestExpandHome(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	got, err := expandHome("~/.ssh/id_ed25519")
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(home, ".ssh", "id_ed25519"); got != want {
		t.Fatalf("expandHome = %q, want %q", got, want)
	}
	got, err = expandHome("/absolute/path")
	if err != nil || got != "/absolute/path" {
		t.Fatalf("expandHome absolute = %q, %v", got, err)
	}
}
