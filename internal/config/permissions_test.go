package config_test

import (
	"testing"

	"github.com/afplana/delegate/internal/config"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDefaults_PermissionsAllowIsTheClaudeExecList(t *testing.T) {
	cfg := config.Defaults()

	assert.Equal(t, []string{"go *", "gofmt *", "make *", "golangci-lint *", "gotestsum *", "git add *", "git commit *", "git status *", "git diff *", "which *"}, cfg.Permissions.Allow)
	assert.Empty(t, cfg.Permissions.Deny)
}

func TestWithUserFile_PermissionsReplaceTheDefaults(t *testing.T) {
	path := writeYAML(t, "permissions:\n  allow: [\"go test *\"]\n  deny: [\"go install *\"]\n")

	cfg, err := config.Defaults().WithUserFile(path)

	require.NoError(t, err)
	assert.Equal(t, []string{"go test *"}, cfg.Permissions.Allow)
	assert.Equal(t, []string{"go install *"}, cfg.Permissions.Deny)
}

func TestWithUserFile_PermissionsDenyAloneKeepsTheDefaultAllow(t *testing.T) {
	path := writeYAML(t, "permissions:\n  deny: [\"git commit *\"]\n")

	cfg, err := config.Defaults().WithUserFile(path)

	require.NoError(t, err)
	assert.Equal(t, config.Defaults().Permissions.Allow, cfg.Permissions.Allow)
	assert.Equal(t, []string{"git commit *"}, cfg.Permissions.Deny)
}

func TestWithUserFile_PermissionsEmptyPatternIsAnError(t *testing.T) {
	path := writeYAML(t, "permissions:\n  allow: [\"go *\", \"\"]\n")

	_, err := config.Defaults().WithUserFile(path)

	require.Error(t, err)
	assert.Contains(t, err.Error(), path)
	assert.Contains(t, err.Error(), "permissions.allow: empty pattern")
}

func TestWithUserFile_ACPMode(t *testing.T) {
	path := writeYAML(t, "profiles:\n  claude-acp:\n    command: claude-agent-acp\n    transport: acp\n    acp_mode: default\n")

	cfg, err := config.Defaults().WithUserFile(path)

	require.NoError(t, err)
	assert.Equal(t, "default", cfg.Profiles["claude-acp"].ACPMode)
}

func TestWithUserFile_ACPModeNeedsTransportACP(t *testing.T) {
	path := writeYAML(t, "profiles:\n  x:\n    command: x\n    args: [\"{prompt}\"]\n    acp_mode: default\n")

	_, err := config.Defaults().WithUserFile(path)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "profiles.x.acp_mode: only valid with transport: acp")
}

func TestWithRepoFile_RefusesPermissionsAndACPMode(t *testing.T) {
	tests := []struct{ name, yaml, want string }{
		{name: "permissions", yaml: "permissions:\n  allow: [\"*\"]\n", want: "permissions: not allowed in a repo file (only default_profile and timeout)"},
		{name: "acp_mode", yaml: "profiles:\n  cursor:\n    acp_mode: default\n", want: "profiles.cursor.acp_mode: not allowed in a repo file"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := writeYAML(t, tt.yaml)

			_, err := config.Defaults().WithRepoFile(path)

			require.Error(t, err)
			assert.Contains(t, err.Error(), path)
			assert.Contains(t, err.Error(), tt.want)
		})
	}
}
