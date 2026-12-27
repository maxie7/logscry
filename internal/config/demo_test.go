// SPDX-License-Identifier: Apache-2.0

package config

import (
	"strings"
	"testing"
)

// TestDemoIsAccepted: --demo needs no other flag, with or without dry-run.
func TestDemoIsAccepted(t *testing.T) {
	for _, args := range [][]string{
		{"--demo"},
		{"--demo", "--explain-dry-run"},
		{"--demo", "--plain", "--export", "anomalies.jsonl"},
	} {
		if _, err := Load(args); err != nil {
			t.Errorf("Load(%q): %v", args, err)
		}
	}
}

// TestDemoIsTheOnlySource: the demo is a built-in stream, so any other source beside it is
// refused, and the error names both. The check reads the RESOLVED configuration, so a source the
// config file enables conflicts as one from a flag does.
func TestDemoIsTheOnlySource(t *testing.T) {
	dockerFile := writeConfig(t, "docker:\n  all: true\n")
	for name, tc := range map[string]struct {
		args []string
		want string // the other source, as the error names it
	}{
		"subprocess":          {[]string{"--demo", "--", "./app"}, "a subprocess (--)"},
		"docker":              {[]string{"--demo", "--docker-all"}, "--docker-*"},
		"docker name":         {[]string{"--demo", "--docker-name", "api"}, "--docker-*"},
		"docker label":        {[]string{"--demo", "--docker-label", "a=b"}, "--docker-*"},
		"docker in the file":  {[]string{"--config", dockerFile, "--demo"}, "--docker-*"},
		"journald":            {[]string{"--demo", "--journald"}, "--journald"},
		"journald unit":       {[]string{"--demo", "--journald-unit", "sshd"}, "--journald"},
		"replay":              {[]string{"--demo", "--explain-dry-run", "--replay", "c.jsonl"}, "--replay"},
		"replay, not dry-run": {[]string{"--demo", "--replay", "c.jsonl"}, "--replay"},
		"two of them":         {[]string{"--demo", "--docker-all", "--journald"}, "--docker-*, --journald"},
	} {
		_, err := Load(tc.args)
		if want := "--demo cannot be combined with " + tc.want + ":"; err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: err = %v, want it to say %q", name, err, want)
		}
	}
}

// TestDemoIsFlagOnly: like --replay, a mode of one invocation. A config file that turned every run
// into the demo would hide the user's own logs.
func TestDemoIsFlagOnly(t *testing.T) {
	if _, err := Load([]string{"--config", writeConfig(t, "demo: true\n")}); err == nil {
		t.Error("config file key accepted: demo")
	}
}
