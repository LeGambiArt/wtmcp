package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// TestConfigRewriteRefusesMultiDocument verifies that the wtmcpctl config
// rewriters refuse a multi-document config.yaml instead of writing back
// only the first document and deleting the rest.
func TestConfigRewriteRefusesMultiDocument(t *testing.T) {
	content := "plugins:\n  disabled: [a]\n---\nprofiles:\n  default: ro\n"
	val := true
	rewriters := map[string]func(path string) error{
		"bool":       func(p string) error { return updateConfigBool(p, "server", "x", &val) },
		"stringList": func(p string) error { return updateConfigStringList(p, "plugins", "disabled", []string{"b"}) },
		"stats":      func(p string) error { return updateStatsConfig(p, "enabled", false) },
	}
	for name, rewrite := range rewriters {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.yaml")
			writeTestFile(t, path, content)
			err := rewrite(path)
			if err == nil || !strings.Contains(err.Error(), "multi-document") {
				t.Fatalf("expected multi-document error, got %v", err)
			}
			got, _ := os.ReadFile(path) //nolint:gosec // test temp file
			if string(got) != content {
				t.Errorf("file was modified:\n%s", got)
			}
		})
	}
}
