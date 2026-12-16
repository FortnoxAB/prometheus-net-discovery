package main

import (
	"math"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestWriteJSONKeepsOldFileOnError(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "node.json")

	groups := []Group{{Targets: []string{"10.0.0.1:9100"}}}
	require.NoError(t, writeJSON(path, groups))
	before, err := os.ReadFile(path)
	require.NoError(t, err)

	// JSON cannot encode +Inf, so this write fails part way.
	require.Error(t, writeJSON(path, math.Inf(1)))

	after, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, string(before), string(after), "old file must be unchanged")

	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	assert.Len(t, entries, 1, "no temp file may be left")
}

func TestWriteJSONFileMode(t *testing.T) {
	path := filepath.Join(t.TempDir(), "node.json")
	require.NoError(t, writeJSON(path, []Group{}))

	info, err := os.Stat(path)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o644), info.Mode().Perm(), "Prometheus must be able to read it")
}

func TestInitLogging(t *testing.T) {
	tests := []struct {
		name    string
		config  LogConfig
		wantErr bool
	}{
		{"defaults", LogConfig{Level: "info", Format: "text"}, false},
		{"json debug", LogConfig{Level: "DEBUG", Format: "json"}, false},
		{"bad level", LogConfig{Level: "loud", Format: "text"}, true},
		{"bad format", LogConfig{Level: "info", Format: "xml"}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := initLogging(tt.config)
			if tt.wantErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}
