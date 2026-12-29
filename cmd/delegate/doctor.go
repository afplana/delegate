package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"time"

	"github.com/afplana/delegate/internal/acp"
	"github.com/afplana/delegate/internal/config"
	"github.com/afplana/delegate/internal/runner"
	"github.com/afplana/delegate/skills"
)

// warning is a check result worth showing that does not make doctor fail.
type warning string

func (w warning) Error() string { return string(w) }

// acpLoginTimeout bounds one ACP login check.
var acpLoginTimeout = 30 * time.Second

// acpLogin checks that an ACP profile's agent is logged in: it starts the
// agent, plays initialize and session/new (never a prompt) and reads the
// login status the agent reports. The account's email is never shown.
func acpLogin(ctx context.Context, profile runner.Profile) (string, error) {
	if _, err := exec.LookPath(profile.Command); err != nil {
		return "", warning(profile.Command + " not on PATH; login not checked")
	}
	dir, err := os.MkdirTemp("", "delegate-doctor-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(dir)
	ctx, cancel := context.WithTimeout(ctx, acpLoginTimeout)
	defer cancel()
	status, err := acp.Login(ctx, acp.Options{
		Command: profile.Command,
		Args:    profile.Args,
		Dir:     dir,
		Meta:    profile.ACPMeta,
	})
	if err != nil {
		return "", err
	}
	switch status.State {
	case "authenticated":
		if status.Label != "" {
			return fmt.Sprintf("logged in (%s)", status.Label), nil
		}
		return "logged in", nil
	case "unauthenticated":
		return "", errors.New("not logged in; log the agent CLI in (e.g. claude auth login)")
	default:
		return "", warning("the agent reported no login status")
	}
}

// runDoctor checks git, the state dir, the default profile binary, the
// installed skill and, for each ACP profile, that its agent is logged in
// (initialize and session/new only, no prompt); it prints one line per check
// and returns 1 if any check fails. An exec CLI's login is not checked: the
// default profile's line warns about that. Warnings are printed but do not fail.
func runDoctor(ctx context.Context, stdout io.Writer, cfg config.Config) int {
	checks := []struct {
		name  string
		check func() (string, error)
	}{
		{
			name: "git",
			check: func() (string, error) {
				return exec.LookPath("git")
			},
		},
		{
			name: "state dir",
			check: func() (string, error) {
				dir, err := stateDir()
				if err != nil {
					return "", err
				}
				if err := checkWritable(dir); err != nil {
					return "", fmt.Errorf("%s not writable: %w", dir, err)
				}
				return dir, nil
			},
		},
		{
			name: "default profile",
			check: func() (string, error) {
				profile, err := config.Lookup(cfg.Profiles, cfg.Default)
				if err != nil {
					return "", err
				}
				path, err := findCommand(cfg, profile, true)
				if err != nil {
					return "", err
				}
				detail := fmt.Sprintf("%s: %s", profile.Name, path)
				if profile.Transport != runner.TransportACP { // those have their own login line
					return "", warning(detail + "; login not checked")
				}
				return detail, nil
			},
		},
		{
			// A stale copy still works, just with older instructions: warn.
			name: "skill",
			check: func() (string, error) {
				dir := skillDir()
				if !skills.InstalledMatches(dir) {
					return "", warning(fmt.Sprintf("%s is missing or differs from this binary's; run delegate skill install", filepath.Join(dir, "SKILL.md")))
				}
				return filepath.Join(dir, "SKILL.md"), nil
			},
		},
	}
	for _, name := range slices.Sorted(maps.Keys(cfg.Profiles)) {
		profile := cfg.Profiles[name]
		if profile.Transport != runner.TransportACP {
			continue
		}
		checks = append(checks, struct {
			name  string
			check func() (string, error)
		}{
			name:  "acp login " + name,
			check: func() (string, error) { return acpLogin(ctx, profile) },
		})
	}

	failed := false
	for _, c := range checks {
		detail, err := c.check()
		if w, ok := errors.AsType[warning](err); ok {
			fmt.Fprintf(stdout, "%-6s%s: %s\n", "WARN", c.name, w)
			continue
		}
		if err != nil {
			fmt.Fprintf(stdout, "%-6s%s: %s\n", "FAIL", c.name, err)
			failed = true
			continue
		}
		fmt.Fprintf(stdout, "%-6s%s: %s\n", "ok", c.name, detail)
	}
	if failed {
		return 1
	}
	return 0
}

// checkWritable creates dir if needed and proves files can be written there
// by creating and removing a temporary file.
func checkWritable(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".doctor-*")
	if err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Remove(f.Name())
}
