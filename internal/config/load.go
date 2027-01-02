package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/afplana/delegate/internal/acp"
	"github.com/afplana/delegate/internal/runner"

	"go.yaml.in/yaml/v3"
)

// Config is the set of profiles delegate can run and the one it uses when
// --profile is not given.
type Config struct {
	Default  string
	Profiles map[string]runner.Profile
	// Permissions answers the permission requests of ACP workers.
	Permissions acp.Policy
}

// Defaults returns the built-in profiles with DefaultProfile as the default.
// The default allow list is the shell patterns of claudeAllowedTools.
func Defaults() Config {
	var allow []string
	for _, tool := range claudeAllowedTools {
		allow = append(allow, strings.TrimSuffix(strings.TrimPrefix(tool, "Bash("), ")"))
	}
	return Config{Default: DefaultProfile, Profiles: Builtin(), Permissions: acp.Policy{Allow: allow}}
}

// outputAgy is the `output` of the Antigravity CLI. It is more than a parser:
// see runner.Profile.Agy.
const outputAgy = "agy-json"

// outputs maps a profile's `output` key to the parser for that CLI's stdout.
var outputs = map[string]runner.ParseFunc{
	"text":        nil,
	"claude-json": runner.ParseClaudeJSON,
	"cursor-json": runner.ParseCursorJSON,
	"codex-json":  runner.ParseCodexJSON,
	outputAgy:     nil,
}

// promptVias maps a profile's `prompt_via` key to runner.Profile.PromptVia.
var promptVias = map[string]string{"arg": runner.PromptArg, "stdin": runner.PromptStdin}

// transports maps a profile's `transport` key to runner.Profile.Transport.
var transports = map[string]string{"exec": runner.TransportExec, "acp": runner.TransportACP}

// fileConfig is the YAML shape. Pointers tell "not set" from "set to zero",
// so a file can override one field of a profile and keep the rest.
type fileConfig struct {
	DefaultProfile *string                `yaml:"default_profile"`
	Profiles       map[string]fileProfile `yaml:"profiles"`
	Permissions    *filePermissions       `yaml:"permissions"`
}

// filePermissions is the `permissions` block: shell command patterns for ACP
// workers. A set list replaces the default one.
type filePermissions struct {
	Allow *[]string `yaml:"allow"`
	Deny  *[]string `yaml:"deny"`
}

type fileProfile struct {
	Command   *string   `yaml:"command"`
	Args      *[]string `yaml:"args"`
	Timeout   *string   `yaml:"timeout"`
	Output    *string   `yaml:"output"`
	PromptVia *string   `yaml:"prompt_via"`
	Transport *string   `yaml:"transport"`
	// ACPMeta is sent as _meta in the ACP session/new request.
	ACPMeta *map[string]any `yaml:"acp_meta"`
	// ACPMode is requested with session/set_mode after session/new.
	ACPMode *string `yaml:"acp_mode"`
}

// WithUserFile merges the user's own config file over c. The user's file is
// trusted: it can add profiles and change what they run. A missing file
// returns c unchanged.
func (c Config) WithUserFile(path string) (Config, error) {
	return c.merge(path, true)
}

// WithRepoFile merges a repository's .delegate.yaml over c. A repo is not
// trusted to choose what runs, so it may only set default_profile and the
// timeout of existing profiles. A missing file returns c unchanged.
func (c Config) WithRepoFile(path string) (Config, error) {
	return c.merge(path, false)
}

func (c Config) merge(path string, trusted bool) (Config, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return c, nil
	}
	if err != nil {
		return Config{}, fmt.Errorf("read config %s: %w", path, err)
	}
	var file fileConfig
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&file); err != nil && !errors.Is(err, io.EOF) {
		return Config{}, fmt.Errorf("%s: %w", path, err)
	}

	out := Config{Default: c.Default, Profiles: maps.Clone(c.Profiles), Permissions: c.Permissions}
	if file.Permissions != nil {
		if !trusted {
			return Config{}, fmt.Errorf("%s: permissions: not allowed in a repo file (only default_profile and timeout)", path)
		}
		for key, list := range map[string]*[]string{"allow": file.Permissions.Allow, "deny": file.Permissions.Deny} {
			if list != nil && slices.Contains(*list, "") {
				return Config{}, fmt.Errorf("%s: permissions.%s: empty pattern (remove it, or write the command to match)", path, key)
			}
		}
		if file.Permissions.Allow != nil {
			out.Permissions.Allow = slices.Clone(*file.Permissions.Allow)
		}
		if file.Permissions.Deny != nil {
			out.Permissions.Deny = slices.Clone(*file.Permissions.Deny)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(file.Profiles)) {
		profile, err := mergeProfile(out.Profiles, name, file.Profiles[name], trusted)
		if err != nil {
			return Config{}, fmt.Errorf("%s: profiles.%s%w", path, name, err)
		}
		out.Profiles[name] = profile
	}
	if file.DefaultProfile != nil {
		out.Default = *file.DefaultProfile
	}
	if _, ok := out.Profiles[out.Default]; !ok {
		return Config{}, fmt.Errorf("%s: default_profile: unknown profile %q", path, out.Default)
	}
	return out, nil
}

// mergeProfile applies the fields set in fp to the existing profile called
// name, or builds a new one. Errors start with ".<key>: " or ": " so the
// caller can prefix "profiles.<name>".
func mergeProfile(profiles map[string]runner.Profile, name string, fp fileProfile, trusted bool) (runner.Profile, error) {
	profile, exists := profiles[name]
	if !trusted {
		if !exists {
			return runner.Profile{}, errors.New(": a repo file cannot add profiles")
		}
		for key, set := range map[string]bool{"command": fp.Command != nil, "args": fp.Args != nil, "output": fp.Output != nil, "prompt_via": fp.PromptVia != nil, "transport": fp.Transport != nil, "acp_meta": fp.ACPMeta != nil, "acp_mode": fp.ACPMode != nil} {
			if set {
				return runner.Profile{}, fmt.Errorf(".%s: not allowed in a repo file (only default_profile and timeout)", key)
			}
		}
	}
	if !exists {
		if fp.Command == nil {
			return runner.Profile{}, errors.New(".command: required for a new profile")
		}
		profile = runner.Profile{Name: name, Timeout: defaultTimeout}
	}

	if fp.Command != nil {
		profile.Command = *fp.Command
	}
	if fp.Args != nil {
		profile.Args = *fp.Args
	}
	if fp.Transport != nil {
		transport, ok := transports[*fp.Transport]
		if !ok {
			return runner.Profile{}, fmt.Errorf(".transport: unknown %q (want exec, acp)", *fp.Transport)
		}
		profile.Transport = transport
	}
	if fp.ACPMeta != nil {
		if profile.Transport != runner.TransportACP {
			return runner.Profile{}, errors.New(".acp_meta: only valid with transport: acp")
		}
		profile.ACPMeta = *fp.ACPMeta
	}
	if fp.ACPMode != nil {
		if profile.Transport != runner.TransportACP {
			return runner.Profile{}, errors.New(".acp_mode: only valid with transport: acp")
		}
		profile.ACPMode = *fp.ACPMode
	}
	if fp.PromptVia != nil {
		via, ok := promptVias[*fp.PromptVia]
		if !ok {
			return runner.Profile{}, fmt.Errorf(".prompt_via: unknown %q (want arg, stdin)", *fp.PromptVia)
		}
		profile.PromptVia = via
	}
	hasPlaceholder := slices.ContainsFunc(profile.Args, func(a string) bool { return strings.Contains(a, "{prompt}") })
	if profile.Transport == runner.TransportACP {
		switch {
		case fp.PromptVia != nil:
			return runner.Profile{}, errors.New(".prompt_via: not valid with transport: acp (the prompt travels in the protocol)")
		case fp.Output != nil:
			return runner.Profile{}, errors.New(".output: not valid with transport: acp (the reply travels in the protocol)")
		case hasPlaceholder:
			return runner.Profile{}, errors.New(".args: {prompt} is not valid with transport: acp (the prompt travels in the protocol)")
		}
	} else {
		switch {
		case profile.PromptVia == runner.PromptStdin && hasPlaceholder:
			return runner.Profile{}, errors.New(".args: {prompt} is not replaced when prompt_via is stdin (remove it, or set prompt_via: arg)")
		case profile.PromptVia == runner.PromptArg && !hasPlaceholder:
			return runner.Profile{}, errors.New(".args: must contain {prompt}, or the task never reaches the worker")
		}
	}
	if fp.Timeout != nil {
		timeout, err := time.ParseDuration(*fp.Timeout)
		if err != nil {
			return runner.Profile{}, fmt.Errorf(".timeout: %w", err)
		}
		profile.Timeout = timeout
	}
	if fp.Output != nil {
		parse, ok := outputs[*fp.Output]
		if !ok {
			return runner.Profile{}, fmt.Errorf(".output: unknown %q (want text, claude-json, cursor-json, codex-json, agy-json)", *fp.Output)
		}
		profile.Parse = parse
		profile.Agy = *fp.Output == outputAgy
	}
	if profile.Transport == runner.TransportACP {
		// Exec-only fields inherited from a built-in profile mean nothing here.
		profile.Parse = nil
		profile.Agy = false
		profile.PromptVia = runner.PromptArg
	}
	return profile, nil
}
