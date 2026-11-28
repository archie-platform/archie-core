package setup

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"

	"github.com/archie-platform/archie-core/internal/fsutil"
)

// EnvFileSink stores secrets as KEY='value' lines in the env file beside
// config.toml. Put buffers; Commit rewrites the file atomically with mode
// 0600. Commit only after the config is proven loadable.
type EnvFileSink struct {
	path    string
	entries map[string]string
}

// NewEnvFileSink returns a sink that writes the env file at path.
func NewEnvFileSink(path string) *EnvFileSink {
	return &EnvFileSink{path: path, entries: map[string]string{}}
}

// Put records an env-file entry. Only the "env" engine has a representation
// in the env file; every key setup writes uses engine "env".
func (s *EnvFileSink) Put(engine, key, value string) error {
	if engine != "env" {
		return fmt.Errorf("setup: env file sink cannot store engine %q secrets", engine)
	}
	if strings.TrimSpace(key) == "" {
		return fmt.Errorf("setup: env file sink: empty key")
	}
	s.entries[key] = value
	return nil
}

// Commit writes every Put entry, replacing any existing line for the same
// key, leaving unrelated lines byte-identical, and persists the result
// atomically.
func (s *EnvFileSink) Commit() error {
	if len(s.entries) == 0 {
		return nil
	}
	keys := slices.Sorted(maps.Keys(s.entries))

	var out []string
	existing, err := readEnvLines(s.path)
	if err != nil {
		return fmt.Errorf("setup: read env file: %w", err)
	}
	for _, line := range existing {
		keep := true
		for _, key := range keys {
			if strings.HasPrefix(line, key+"=") {
				keep = false
				break
			}
		}
		if keep {
			out = append(out, line)
		}
	}
	for _, key := range keys {
		out = append(out, key+"='"+escapeEnvValue(s.entries[key])+"'")
	}

	if err := fsutil.WriteFileAtomic(s.path, []byte(strings.Join(out, "\n")+"\n"), 0o600); err != nil {
		return fmt.Errorf("setup: write env file: %w", err)
	}
	return nil
}

// readEnvLines reads the env file's lines, without their trailing newline.
// A missing or empty file yields no lines.
func readEnvLines(path string) ([]string, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	text := strings.TrimSuffix(string(b), "\n")
	if text == "" {
		return nil, nil
	}
	return strings.Split(text, "\n"), nil
}

// escapeEnvValue escapes v for a single-quoted EnvironmentFile value, as
// install.sh's set_env_key does.
func escapeEnvValue(v string) string {
	return strings.ReplaceAll(v, "'", `'\''`)
}
