package config

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/spf13/viper"
)

// EnvFile must load back into the same settings. Every field is
// required to be set here, so a new setting left out of it fails this test.
func TestEnvFileRoundTrip(t *testing.T) {
	base := Config{
		DBDriver:    "postgres",
		DBDSN:       "postgres://user:pass@db:5432/sms?sslmode=disable",
		DevicePath:  "/dev/ttyUSB2",
		BaudRate:    115200,
		Host:        "0.0.0.0",
		Port:        8080,
		DevMode:     true,
		JWTSecret:   "0123456789abcdef0123456789abcdef+/==",
		QueueMaxAge: 90 * time.Minute,
		ConfigFile:  filepath.Join(t.TempDir(), "sms-gateway.conf"),
	}
	v := reflect.ValueOf(base)
	for i := 0; i < v.NumField(); i++ {
		if v.Field(i).IsZero() {
			t.Fatalf("set %s in this test", v.Type().Field(i).Name)
		}
	}

	waitForever := base
	waitForever.QueueMaxAge = 0

	for name, want := range map[string]Config{
		"all settings":        base,
		"queue waits forever": waitForever,
	} {
		t.Run(name, func(t *testing.T) {
			// Environment variables take precedence over the config file.
			for i := 0; i < v.NumField(); i++ {
				key := v.Type().Field(i).Tag.Get("mapstructure")
				t.Setenv(strings.ToUpper(key), "")
			}

			// The path is where the file lives, not one of its settings.
			if err := os.WriteFile(want.ConfigFile, want.EnvFile(), 0o600); err != nil {
				t.Fatal(err)
			}
			viper.Reset()
			t.Cleanup(viper.Reset)
			viper.Set("config_file", want.ConfigFile)

			got, err := Load()
			if err != nil {
				t.Fatalf("loading generated config: %v", err)
			}
			if *got != want {
				t.Errorf("got %+v, want %+v", *got, want)
			}
		})
	}
}
