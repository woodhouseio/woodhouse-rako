package main

import (
	"reflect"
	"testing"

	"github.com/urfave/cli/v2"
)

// runApp runs the real flag set in-process and calls fn from the action.
func runApp(t *testing.T, args []string, fn func(c *cli.Context) error) {
	t.Helper()
	app := &cli.App{Flags: flags(), Action: fn}
	if err := app.Run(append([]string{"woodhouse-rako", "--store", "/tmp/unused"}, args...)); err != nil {
		t.Fatal(err)
	}
}

func TestSettingsPrecedence(t *testing.T) {
	const env = `{"host":["192.0.2.10","192.0.2.11"],"read_only":true,"debug":true}`
	envWant := Settings{Host: []string{"192.0.2.10", "192.0.2.11"}, ReadOnly: true, Debug: true}
	tests := []struct {
		name string
		env  string
		args []string
		want Settings
	}{
		{"defaults", "", nil, Settings{}},
		{"env", env, nil, envWant},
		{"flag over env", env, []string{"--host", "192.0.2.20", "--read-only=false", "--debug=false"},
			Settings{Host: []string{"192.0.2.20"}}},
		{"flag only", "", []string{"--host", "192.0.2.20", "--read-only", "-v"},
			Settings{Host: []string{"192.0.2.20"}, ReadOnly: true, Debug: true}},
		{"partial flag keeps env for the rest", env, []string{"--read-only=false"},
			Settings{Host: []string{"192.0.2.10", "192.0.2.11"}, Debug: true}},
		{"partial env", `{"read_only":true}`, nil, Settings{ReadOnly: true}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("WOODHOUSE_CLIENT_CONFIG", tt.env)
			runApp(t, tt.args, func(c *cli.Context) error {
				got, err := settings(c)
				if err != nil {
					t.Fatal(err)
				}
				if !reflect.DeepEqual(got, tt.want) {
					t.Errorf("got %+v, want %+v", got, tt.want)
				}
				return nil
			})
		})
	}
}

func TestSettingsInvalid(t *testing.T) {
	tests := []struct {
		name string
		env  string
		args []string
	}{
		{"wrong type in env", `{"read_only":"yes"}`, nil},
		{"non-IP host in env", `{"host":["bridge.example"]}`, nil},
		{"non-IP host flag", "", []string{"--host", "bridge.example"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("WOODHOUSE_CLIENT_CONFIG", tt.env)
			runApp(t, tt.args, func(c *cli.Context) error {
				if _, err := settings(c); err == nil {
					t.Error("want error")
				}
				return nil
			})
		})
	}
}

func TestClientConfig(t *testing.T) {
	clear := func(t *testing.T) {
		t.Setenv("WOODHOUSE_CORE_ADDR", "")
		t.Setenv("WOODHOUSE_CLIENT_ID", "")
		t.Setenv("WOODHOUSE_PAIR_TOKEN_FILE", "")
		t.Setenv("WOODHOUSE_PAIR_TOKEN", "")
	}

	t.Run("addr required", func(t *testing.T) {
		clear(t)
		runApp(t, nil, func(c *cli.Context) error {
			if _, err := clientConfig(c); err == nil {
				t.Error("want error without addr")
			}
			return nil
		})
	})
	t.Run("defaults", func(t *testing.T) {
		clear(t)
		runApp(t, []string{"--addr", "192.0.2.1:4000"}, func(c *cli.Context) error {
			cfg, err := clientConfig(c)
			if err != nil {
				t.Fatal(err)
			}
			if cfg.ServerAddr != "192.0.2.1:4000" || cfg.ClientID != "rako" || cfg.ClientVersion != version {
				t.Errorf("unexpected config %+v", cfg)
			}
			return nil
		})
	})
	t.Run("env", func(t *testing.T) {
		clear(t)
		t.Setenv("WOODHOUSE_CORE_ADDR", "unix:///run/woodhouse/core.sock")
		t.Setenv("WOODHOUSE_CLIENT_ID", "rako-env")
		t.Setenv("WOODHOUSE_PAIR_TOKEN_FILE", "/run/woodhouse/token")
		runApp(t, nil, func(c *cli.Context) error {
			cfg, err := clientConfig(c)
			if err != nil {
				t.Fatal(err)
			}
			if cfg.ServerAddr != "unix:///run/woodhouse/core.sock" || cfg.ClientID != "rako-env" || cfg.PairTokenFile != "/run/woodhouse/token" {
				t.Errorf("unexpected config %+v", cfg)
			}
			return nil
		})
	})
	t.Run("flag over env", func(t *testing.T) {
		clear(t)
		t.Setenv("WOODHOUSE_CORE_ADDR", "unix:///run/woodhouse/core.sock")
		t.Setenv("WOODHOUSE_CLIENT_ID", "rako-env")
		runApp(t, []string{"--addr", "192.0.2.1:4000", "--id", "flag-id"}, func(c *cli.Context) error {
			cfg, err := clientConfig(c)
			if err != nil {
				t.Fatal(err)
			}
			if cfg.ServerAddr != "192.0.2.1:4000" || cfg.ClientID != "flag-id" {
				t.Errorf("unexpected config %+v", cfg)
			}
			return nil
		})
	})
}
