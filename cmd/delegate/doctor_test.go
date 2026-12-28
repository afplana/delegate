package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/afplana/delegate/internal/acp/acptest"
	"github.com/afplana/delegate/internal/config"
	"github.com/afplana/delegate/internal/runner"
	"github.com/afplana/delegate/skills"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDoctor(t *testing.T) {
	lineFor := func(lines []string, name string) string {
		prefix := name + ":"
		for _, line := range lines {
			if strings.Contains(line, prefix) {
				return line
			}
		}
		return ""
	}

	tests := []struct {
		name      string
		profiles  map[string]runner.Profile
		setup     func(t *testing.T)
		wantCode  int
		assertOut func(t *testing.T, lines []string)
	}{
		{
			name: "all checks pass",
			profiles: map[string]runner.Profile{
				config.DefaultProfile: {Name: config.DefaultProfile, Command: "sh"},
			},
			wantCode: 0,
			assertOut: func(t *testing.T, lines []string) {
				require.Len(t, lines, 4)
				for _, name := range []string{"git", "state dir", "skill"} {
					assert.True(t, strings.HasPrefix(lineFor(lines, name), "ok"), "%s should be ok", name)
				}
				// The CLI is installed, but nobody asked it whether it is logged in.
				def := lineFor(lines, "default profile")
				assert.True(t, strings.HasPrefix(def, "WARN"), "got %q", def)
				assert.Contains(t, def, "login not checked")
			},
		},
		{
			name: "default binary missing",
			profiles: map[string]runner.Profile{
				config.DefaultProfile: {Name: config.DefaultProfile, Command: "delegate-no-such-binary"},
			},
			wantCode: 1,
			assertOut: func(t *testing.T, lines []string) {
				require.Len(t, lines, 4)
				assert.True(t, strings.HasPrefix(lineFor(lines, "git"), "ok"))
				assert.True(t, strings.HasPrefix(lineFor(lines, "state dir"), "ok"))
				def := lineFor(lines, "default profile")
				assert.True(t, strings.HasPrefix(def, "FAIL"))
				assert.Contains(t, def, "delegate-no-such-binary")
			},
		},
		{
			name: "default binary missing names what is installed",
			profiles: map[string]runner.Profile{
				config.DefaultProfile: {Name: config.DefaultProfile, Command: "delegate-no-such-binary"},
				"other":               {Name: "other", Command: "sh"},
			},
			wantCode: 1,
			assertOut: func(t *testing.T, lines []string) {
				def := lineFor(lines, "default profile")
				assert.True(t, strings.HasPrefix(def, "FAIL"))
				assert.Contains(t, def, "installed profiles: other")
			},
		},
		{
			name:     "default profile not configured",
			profiles: map[string]runner.Profile{},
			wantCode: 1,
			assertOut: func(t *testing.T, lines []string) {
				require.Len(t, lines, 4)
				assert.True(t, strings.HasPrefix(lineFor(lines, "git"), "ok"))
				assert.True(t, strings.HasPrefix(lineFor(lines, "state dir"), "ok"))
				def := lineFor(lines, "default profile")
				assert.True(t, strings.HasPrefix(def, "FAIL"))
				assert.Contains(t, def, "unknown profile")
			},
		},
		{
			// A stale skill still works, so it warns without failing doctor.
			name: "installed skill differs from the binary's",
			profiles: map[string]runner.Profile{
				config.DefaultProfile: {Name: config.DefaultProfile, Command: "sh"},
			},
			setup: func(t *testing.T) {
				t.Setenv("XDG_STATE_HOME", t.TempDir())
				config := t.TempDir()
				t.Setenv("CLAUDE_CONFIG_DIR", config)
				dir := filepath.Join(config, "skills", "delegate")
				require.NoError(t, os.MkdirAll(dir, 0o700))
				require.NoError(t, os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte("old\n"), 0o600))
			},
			wantCode: 0,
			assertOut: func(t *testing.T, lines []string) {
				require.Len(t, lines, 4)
				line := lineFor(lines, "skill")
				assert.True(t, strings.HasPrefix(line, "WARN"), "got %q", line)
				assert.Contains(t, line, "delegate skill install")
			},
		},
		{
			name: "state dir not writable",
			profiles: map[string]runner.Profile{
				config.DefaultProfile: {Name: config.DefaultProfile, Command: "sh"},
			},
			setup: func(t *testing.T) {
				dir := t.TempDir()
				require.NoError(t, os.Chmod(dir, 0o500))
				t.Cleanup(func() {
					_ = os.Chmod(dir, 0o700)
				})
				t.Setenv("XDG_STATE_HOME", dir)
			},
			wantCode: 1,
			assertOut: func(t *testing.T, lines []string) {
				require.Len(t, lines, 4)
				assert.True(t, strings.HasPrefix(lineFor(lines, "state dir"), "FAIL"))
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Every case starts with this binary's skill installed.
			t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
			_, err := skills.Install(skillDir(), false)
			require.NoError(t, err)
			if tt.setup != nil {
				tt.setup(t)
			} else {
				t.Setenv("XDG_STATE_HOME", t.TempDir())
			}

			var stdout, stderr bytes.Buffer
			code := runCommands(t.Context(), []string{"doctor"}, &stdout, &stderr, withProfiles(tt.profiles))

			assert.Equal(t, tt.wantCode, code)
			assert.Empty(t, stderr.String())
			lines := strings.Split(strings.TrimSpace(stdout.String()), "\n")
			tt.assertOut(t, lines)
		})
	}
}

func TestDoctor_ACPLogin(t *testing.T) {
	tests := []struct {
		name     string
		script   acptest.Script
		command  string
		wantCode int
		wantLine string
	}{
		{"authenticated", acptest.Script{AuthState: "authenticated", AuthLabel: "Claude Enterprise"}, "", 0, "ok    acp login fake: logged in (Claude Enterprise)"},
		{"unauthenticated", acptest.Script{AuthState: "unauthenticated", AuthLabel: "Someone"}, "", 1, "claude auth login"},
		{"no status", acptest.Script{}, "", 0, "WARN  acp login fake: the agent reported no login status"},
		{"missing command", acptest.Script{}, "delegate-no-such-binary", 0, "WARN  acp login fake: delegate-no-such-binary not on PATH; login not checked"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
			_, err := skills.Install(skillDir(), false)
			require.NoError(t, err)
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			profiles := acpWorker(t, tt.script)
			if tt.command != "" {
				p := profiles["fake"]
				p.Command = tt.command
				profiles["fake"] = p
			}
			profiles[config.DefaultProfile] = runner.Profile{Name: config.DefaultProfile, Command: "sh"}

			var stdout, stderr bytes.Buffer
			code := runCommands(t.Context(), []string{"doctor"}, &stdout, &stderr, withProfiles(profiles))

			assert.Equal(t, tt.wantCode, code)
			assert.Empty(t, stderr.String())
			assert.Contains(t, stdout.String(), tt.wantLine)
			assert.NotContains(t, stdout.String(), "fake@example.com")
			lines := strings.Split(strings.TrimSpace(stdout.String()), "\n")
			assert.Len(t, lines, 5)
		})
	}
}

// Ctrl-C cancels the command context; doctor must pass it to the ACP login
// check so the agent is stopped instead of waiting out its timeout.
func TestDoctor_ACPLoginCancelled(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	_, err := skills.Install(skillDir(), false)
	require.NoError(t, err)
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	profiles := acpWorker(t, acptest.Script{AuthState: "authenticated", AuthLabel: "Claude Enterprise"})
	profiles[config.DefaultProfile] = runner.Profile{Name: config.DefaultProfile, Command: "sh"}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	var stdout, stderr bytes.Buffer
	code := runCommands(ctx, []string{"doctor"}, &stdout, &stderr, withProfiles(profiles))

	assert.Equal(t, 1, code)
	assert.Empty(t, stderr.String())
	assert.Contains(t, stdout.String(), "FAIL  acp login fake:")
}

// Its login has its own line, so the default profile's line stays ok.
func TestDoctor_ACPDefaultProfileIsOK(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	acpProfile := acpWorker(t, acptest.Script{AuthState: "authenticated"})["fake"]
	acpProfile.Name = config.DefaultProfile
	var stdout, stderr bytes.Buffer

	code := runCommands(t.Context(), []string{"doctor"}, &stdout, &stderr, withProfiles(map[string]runner.Profile{config.DefaultProfile: acpProfile}))

	assert.Equal(t, 0, code)
	assert.Contains(t, stdout.String(), "ok    default profile: ")
	assert.NotContains(t, stdout.String(), "login not checked")
}
