package main

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeKey(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "key")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestParseServeConfig(t *testing.T) {
	data, key := t.TempDir(), writeKey(t, "secret\n")

	tests := []struct {
		name string
		args []string
		want serveConfig
	}{
		{"defaults", nil, serveConfig{addr: "127.0.0.1:8090", maxObject: 1 << 30, checkInterval: 24 * time.Hour, sweepInterval: time.Hour}},
		{"all interfaces", []string{"-addr", ":9000"}, serveConfig{addr: ":9000", maxObject: 1 << 30, checkInterval: 24 * time.Hour, sweepInterval: time.Hour}},
		{"numbers", []string{"-max-object", "10", "-check-interval", "1m", "-sweep-interval", "1s"},
			serveConfig{addr: "127.0.0.1:8090", maxObject: 10, checkInterval: time.Minute, sweepInterval: time.Second}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt.want.dataDir, tt.want.key = data, "secret"
			args := append([]string{"-data", data, "-key-file", key}, tt.args...)
			got, err := parseServeConfig(args, io.Discard)
			if err != nil {
				t.Fatal(err)
			}
			if got != tt.want {
				t.Errorf("got %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestParseServeConfigRefuses(t *testing.T) {
	data, key := t.TempDir(), writeKey(t, "secret\n")
	missing := filepath.Join(t.TempDir(), "missing")

	tests := []struct {
		name  string
		args  []string
		want  string
		usage bool
	}{
		{"no data", []string{"-key-file", key}, "-data is required", true},
		{"no key file", []string{"-data", data}, "-key-file is required", true},
		{"unknown flag", []string{"-data", data, "-key-file", key, "-sync"}, "not defined: -sync", true},
		{"stray argument", []string{"-data", data, "-key-file", key, "x"}, "unexpected argument: x", true},
		{"address without port", []string{"-data", data, "-key-file", key, "-addr", "127.0.0.1"}, "invalid -addr", true},
		{"address with empty port", []string{"-data", data, "-key-file", key, "-addr", "127.0.0.1:"}, "missing port", true},
		{"address with bad port", []string{"-data", data, "-key-file", key, "-addr", ":99999"}, "invalid port", true},
		{"no room for objects", []string{"-data", data, "-key-file", key, "-max-object", "0"}, "must be positive", true},
		{"no time between checks", []string{"-data", data, "-key-file", key, "-check-interval", "0"}, "must be positive", true},
		{"no time between sweeps", []string{"-data", data, "-key-file", key, "-sweep-interval", "-1s"}, "must be positive", true},
		{"missing key file", []string{"-data", data, "-key-file", missing}, "failed to read key file", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := parseServeConfig(tt.args, io.Discard)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("got error %v, want one with %q", err, tt.want)
			}
			if _, usage := errors.AsType[usageError](err); usage != tt.usage {
				t.Errorf("usage error: got %v, want %v", usage, tt.usage)
			}
		})
	}
}

func TestReadKey(t *testing.T) {
	tests := []struct {
		name, content string
		want          string
		wantErr       string
	}{
		{"line break", "secret\n", "secret", ""},
		{"no line break", "secret", "secret", ""},
		{"Windows line break", "secret\r\n", "secret", ""},
		{"empty", "", "", "is empty"},
		{"only a line break", "\n", "", "is empty"},
		{"only spaces", "  \n", "", "is empty"},
		{"two lines", "secret\nother\n", "", "one line of printable ASCII"},
		{"space inside", "secret words", "", "one line of printable ASCII"},
		{"not ASCII", "secret鍵", "", "one line of printable ASCII"},
		{"too large", strings.Repeat("secret", maxKeyFile), "", "larger than"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := readKey(writeKey(t, tt.content))
			if tt.wantErr == "" {
				if got != tt.want || err != nil {
					t.Errorf("got %q, %v, want %q", got, err, tt.want)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("got error %v, want one with %q", err, tt.wantErr)
			}
			if strings.Contains(err.Error(), "secret") {
				t.Errorf("the error reveals the key: %v", err)
			}
		})
	}
}
