package config

import (
	"github.com/spf13/viper"
	"testing"
)

func TestMCPDefaultAndExplicitMode(t *testing.T) {
	for _, mode := range []string{"", "code", "verbs", "all"} {
		v := viper.New()
		setDefaults(v)
		if mode != "" {
			v.Set("mcp.tools", mode)
		}
		var cfg Config
		if err := v.Unmarshal(&cfg); err != nil {
			t.Fatal(err)
		}
		want := mode
		if want == "" {
			want = "code"
		}
		if cfg.MCP.Tools != want {
			t.Fatalf("mode %q: got %q", mode, cfg.MCP.Tools)
		}
	}
}
