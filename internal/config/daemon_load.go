package config

import (
	"bufio"
	"context"
	"fmt"
	"github.com/spf13/viper"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
)

// LoadFile loads one worker project without changing global flags, environment,
// or working directory. Relative paths and credential commands use root.
func LoadFile(file, root string) (*Config, error) {
	root, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	if !filepath.IsAbs(file) {
		file = filepath.Join(root, file)
	}
	dir := filepath.Dir(file)
	env := map[string]string{}
	for _, entry := range os.Environ() {
		k, v, ok := strings.Cut(entry, "=")
		if ok {
			env[k] = v
		}
	}
	if f, err := os.Open(filepath.Join(dir, ".env")); err == nil {
		scanner := bufio.NewScanner(f)
		for scanner.Scan() {
			line := strings.TrimSpace(scanner.Text())
			if strings.HasPrefix(line, "#") {
				continue
			}
			k, v, ok := strings.Cut(line, "=")
			k = strings.TrimSpace(k)
			if ok && k != "" && env[k] == "" {
				env[k] = strings.TrimSpace(v)
			}
		}
		err = scanner.Err()
		f.Close()
		if err != nil {
			return nil, fmt.Errorf("read project environment: %w", err)
		}
	}
	v := viper.New()
	setDefaults(v)
	v.SetEnvPrefix("CODEEAGLE")
	v.AutomaticEnv()
	v.SetEnvKeyReplacer(strings.NewReplacer(".", "_"))
	v.SetConfigFile(file)
	if err := v.ReadInConfig(); err != nil {
		return nil, fmt.Errorf("read project config: %w", err)
	}
	var cfg Config
	if err := v.Unmarshal(&cfg); err != nil {
		return nil, err
	}
	cfg.resolved = map[string]resolvedValue{}
	err = walkStrings(reflect.ValueOf(&cfg), "config", func(path, value string) (string, error) {
		out := strings.ReplaceAll(value, "$$", escapedDollar)
		var failure error
		out = cmdPattern.ReplaceAllStringFunc(out, func(match string) string {
			if failure != nil {
				return ""
			}
			ctx, cancel := context.WithTimeout(context.Background(), expandCommandTimeout)
			defer cancel()
			cmd := exec.CommandContext(ctx, "sh", "-c", cmdPattern.FindStringSubmatch(match)[1])
			cmd.Dir = root
			for k, v := range env {
				cmd.Env = append(cmd.Env, k+"="+v)
			}
			data, err := cmd.Output()
			if err != nil {
				failure = fmt.Errorf("%s: credential command failed", path)
				return ""
			}
			return strings.TrimSpace(string(data))
		})
		if failure != nil {
			return "", failure
		}
		out = envPattern.ReplaceAllStringFunc(out, func(match string) string {
			p := envPattern.FindStringSubmatch(match)
			if env[p[1]] != "" {
				return env[p[1]]
			}
			return p[2]
		})
		out = strings.ReplaceAll(out, escapedDollar, "$")
		if out != value {
			cfg.resolved[path] = resolvedValue{expression: value, resolved: out}
		}
		return out, nil
	})
	if err != nil {
		return nil, err
	}
	cfg.ConfigDir = dir
	absolute := func(path string) string {
		if path == "" {
			return path
		}
		if strings.HasPrefix(path, "~/") {
			home, _ := os.UserHomeDir()
			return filepath.Join(home, path[2:])
		}
		if !filepath.IsAbs(path) {
			return filepath.Join(root, path)
		}
		return filepath.Clean(path)
	}
	for i := range cfg.Repositories {
		cfg.Repositories[i].Path = absolute(cfg.Repositories[i].Path)
	}
	cfg.Graph.DBPath = absolute(cfg.Graph.DBPath)
	for i := range cfg.Transcripts.SessionsDir {
		cfg.Transcripts.SessionsDir[i] = absolute(cfg.Transcripts.SessionsDir[i])
	}
	if path, pc, err := DiscoverProjectConf(root); err == nil && pc != nil {
		cfg.ProjectConf = pc
		cfg.ProjectConfDir = filepath.Dir(path)
	}
	return &cfg, nil
}
