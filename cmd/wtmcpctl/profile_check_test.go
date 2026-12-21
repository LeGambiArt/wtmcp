package main

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/LeGambiArt/wtmcp/internal/config"
)

// captureStdout runs fn and returns what it printed to os.Stdout.
func captureStdout(t *testing.T, fn func()) string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	orig := os.Stdout
	os.Stdout = w
	done := make(chan string)
	go func() {
		b, _ := io.ReadAll(r)
		done <- string(b)
	}()
	defer func() { os.Stdout = orig }()
	fn()
	w.Close() //nolint:errcheck,gosec // test pipe
	return <-done
}

// useCtlWorkdir points discovery at workdir (and configPath, if set) for
// the duration of the test and drops any cached discovery result.
func useCtlWorkdir(t *testing.T, workdir, configPath string) {
	t.Helper()
	oldWorkdir, oldConfig, oldResult := globalWorkdir, globalConfigPath, discoveryResult
	globalWorkdir, globalConfigPath, discoveryResult = workdir, configPath, nil
	t.Cleanup(func() {
		globalWorkdir, globalConfigPath, discoveryResult = oldWorkdir, oldConfig, oldResult
	})
}

func writeTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// TestProfileCheckReportsConfigWarnings verifies that config warnings,
// which wtmcpctl's discarded log would otherwise swallow, appear in the
// check report: a misspelled "profiles:" heading must not be "status: ok".
func TestProfileCheckReportsConfigWarnings(t *testing.T) {
	wd := t.TempDir()
	writeTestFile(t, filepath.Join(wd, "config.yaml"), "profile:\n  dir: /etc/wtmcp/profiles.d\n")
	useCtlWorkdir(t, wd, "")

	var runErr error
	out := captureStdout(t, func() { runErr = runProfileCheck(profileCheckCmd, nil) })
	if runErr != nil {
		t.Fatalf("runProfileCheck: %v", runErr)
	}
	if !strings.Contains(out, `config: unknown top-level key "profile"`) {
		t.Errorf("report is missing the config warning:\n%s", out)
	}
	if strings.Contains(out, "status: ok") {
		t.Errorf("report must not say ok when config has warnings:\n%s", out)
	}
}

// TestProfileCheckConfigFlag verifies that --config selects the config
// file the check reads, as 'wtmcp serve --config' does.
func TestProfileCheckConfigFlag(t *testing.T) {
	wd := t.TempDir()
	writeTestFile(t, filepath.Join(wd, "config.yaml"), "read_only: true\n")
	alt := filepath.Join(wd, "alt.yaml")
	writeTestFile(t, alt, "profile:\n  default: x\n")

	useCtlWorkdir(t, wd, "")
	out := captureStdout(t, func() { _ = runProfileCheck(profileCheckCmd, nil) })
	if !strings.Contains(out, "status: ok") {
		t.Fatalf("workdir config.yaml should check clean:\n%s", out)
	}

	useCtlWorkdir(t, wd, alt)
	out = captureStdout(t, func() { _ = runProfileCheck(profileCheckCmd, nil) })
	if !strings.Contains(out, "config file: "+alt) {
		t.Errorf("report should name the --config file:\n%s", out)
	}
	if !strings.Contains(out, `unknown top-level key "profile"`) {
		t.Errorf("--config file was not the one checked:\n%s", out)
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

// TestProfileCheckFailClosedLineOnlyWithProfiles is a regression test for
// the report claiming "unmatched agents are DENIED all tools (fail
// closed)" when no profiles are configured, where the server does not
// filter at all.
func TestProfileCheckFailClosedLineOnlyWithProfiles(t *testing.T) {
	wd := t.TempDir()
	writeTestFile(t, filepath.Join(wd, "config.yaml"), "read_only: true\n")
	useCtlWorkdir(t, wd, "")

	out := captureStdout(t, func() { _ = runProfileCheck(profileCheckCmd, nil) })
	if strings.Contains(out, "fail closed") {
		t.Errorf("report must not claim fail closed without profiles:\n%s", out)
	}
	if !strings.Contains(out, "profiles: not configured") {
		t.Errorf("report should say profiles are not configured:\n%s", out)
	}

	loaded := &config.ProfileLoadResult{
		Definitions: map[string]config.ProfileDefinition{"ro": {}},
	}
	out = captureStdout(t, func() { printProfileCheckReport("profiles.d", "", loaded, nil) })
	if !strings.Contains(out, "fail closed") {
		t.Errorf("with profiles and no default the report should say fail closed:\n%s", out)
	}
}
