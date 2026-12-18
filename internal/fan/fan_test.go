package fan_test

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/afplana/delegate/internal/fan"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func writeManifest(t *testing.T, dir, body string) string {
	t.Helper()
	for _, f := range []string{"a.md", "b.md", "contract.md"} {
		require.NoError(t, os.WriteFile(filepath.Join(dir, f), []byte("x"), 0o600))
	}
	path := filepath.Join(dir, "m.yaml")
	require.NoError(t, os.WriteFile(path, []byte(body), 0o600))
	return path
}

func TestLoad_ResolvesPathsAndDefaults(t *testing.T) {
	dir := t.TempDir()
	path := writeManifest(t, dir, `
group: add-fees
contract: contract.md
slices:
  - repo: ../svc-a
    plan: a.md
    profile: claude-sonnet
    verify: ["make test"]
    timeout: 45m
  - repo: /abs/svc-b
    plan: b.md
`)
	m, err := fan.Load(path)
	require.NoError(t, err)
	assert.Equal(t, fan.DefaultParallel, m.Parallel)
	assert.Equal(t, filepath.Join(dir, "contract.md"), m.Contract)
	assert.Equal(t, filepath.Join(filepath.Dir(dir), "svc-a"), m.Slices[0].Repo)
	assert.Equal(t, filepath.Join(dir, "a.md"), m.Slices[0].Plan)
	assert.Equal(t, 45*time.Minute, m.Slices[0].Timeout)
	assert.Equal(t, []string{"make test"}, m.Slices[0].Verify)
	assert.Equal(t, "/abs/svc-b", m.Slices[1].Repo)
}

func TestLoad_RejectsUnknownKeys(t *testing.T) {
	path := writeManifest(t, t.TempDir(), "group: x\ndepends_on: [a]\n")
	_, err := fan.Load(path)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "depends_on")
}

func TestLoad_MissingFile(t *testing.T) {
	_, err := fan.Load(filepath.Join(t.TempDir(), "nope.yaml"))
	require.Error(t, err)
}

func TestValidate(t *testing.T) {
	tests := []struct {
		name string
		yaml string
		want []string // substrings of the joined error; none means valid
	}{
		{"valid", "group: g-1\nslices:\n  - {repo: r1, plan: a.md}\n  - {repo: r2, plan: b.md}\n", nil},
		{"empty group", "slices:\n  - {repo: r1, plan: a.md}\n", []string{"group is required"}},
		{"bad group", "group: Bad_Name\nslices:\n  - {repo: r1, plan: a.md}\n", []string{`group "Bad_Name"`}},
		{"path-like group", "group: ../x\nslices:\n  - {repo: r1, plan: a.md}\n", []string{"group"}},
		{"no slices", "group: g\n", []string{"no slices"}},
		{"same repo twice", "group: g\nslices:\n  - {repo: r1, plan: a.md}\n  - {repo: ./r1/, plan: b.md}\n", []string{"slice 2: repo", "already slice 1"}},
		{"missing plan", "group: g\nslices:\n  - {repo: r1, plan: nope.md}\n", []string{"slice 1: plan", "nope.md"}},
		{"missing contract", "group: g\ncontract: nope.md\nslices:\n  - {repo: r1, plan: a.md}\n", []string{"contract", "nope.md"}},
		{"parallel too high", "group: g\nparallel: 9\nslices:\n  - {repo: r1, plan: a.md}\n", []string{"parallel 9"}},
		{"parallel negative", "group: g\nparallel: -1\nslices:\n  - {repo: r1, plan: a.md}\n", []string{"parallel -1"}},
		{"all problems at once", "group: BAD\nslices:\n  - {repo: r1, plan: nope.md}\n  - {repo: r1, plan: a.md}\n", []string{"group", "slice 1: plan", "already slice 1"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m, err := fan.Load(writeManifest(t, t.TempDir(), tt.yaml))
			require.NoError(t, err)
			err = m.Validate()
			if tt.want == nil {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			for _, w := range tt.want {
				assert.Contains(t, err.Error(), w)
			}
		})
	}
}
