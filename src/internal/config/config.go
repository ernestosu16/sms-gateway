package config

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"log"
	"os"
	"strings"
	"time"

	"github.com/spf13/viper"
)

// minJWTSecretLength is the shortest JWT signing secret serve accepts. RFC 7518
// section 3.2 requires HS256 keys of at least 256 bits.
const minJWTSecretLength = 32

// Config holds all application configuration.
type Config struct {
	DBDriver   string `mapstructure:"db_driver"`
	DBDSN      string `mapstructure:"db_dsn"`
	DevicePath string `mapstructure:"device_path"`
	BaudRate   int    `mapstructure:"baud_rate"`
	Host       string `mapstructure:"host"`
	Port       int    `mapstructure:"port"`
	DevMode    bool   `mapstructure:"dev_mode"`
	JWTSecret  string `mapstructure:"jwt_secret"`
	// QueueMaxAge is how long an outbound SMS waits in the queue for an
	// unavailable modem before it is marked failed. Zero waits forever.
	QueueMaxAge time.Duration `mapstructure:"queue_max_age"`
	// ConfigFile is the path the config file is read from, if it exists.
	ConfigFile string `mapstructure:"config_file"`
}

// EnvFile renders the settings in effect as a config file, so a gateway
// configured only through flags or environment variables can be backed up.
func (c *Config) EnvFile() []byte {
	var b strings.Builder
	fmt.Fprintf(&b, "DB_DRIVER=%s\n", c.DBDriver)
	fmt.Fprintf(&b, "DB_DSN=%s\n", c.DBDSN)
	fmt.Fprintf(&b, "DEVICE_PATH=%s\n", c.DevicePath)
	fmt.Fprintf(&b, "BAUD_RATE=%d\n", c.BaudRate)
	fmt.Fprintf(&b, "HOST=%s\n", c.Host)
	fmt.Fprintf(&b, "PORT=%d\n", c.Port)
	fmt.Fprintf(&b, "JWT_SECRET=%s\n", c.JWTSecret)
	fmt.Fprintf(&b, "QUEUE_MAX_AGE=%s\n", c.QueueMaxAge)
	if c.DevMode {
		b.WriteString("DEV_MODE=true\n")
	}
	return []byte(b.String())
}

// Load reads configuration from the global viper instance (which has CLI flags bound)
// and environment variables, then returns a Config.
func Load() (*Config, error) {
	viper.SetDefault("db_driver", "sqlite")
	viper.SetDefault("db_dsn", "/opt/sms-gateway/sms-gateway.db")
	viper.SetDefault("device_path", "")
	viper.SetDefault("baud_rate", 9600)
	viper.SetDefault("host", "127.0.0.1")
	viper.SetDefault("port", 5174)
	viper.SetDefault("dev_mode", false)
	viper.SetDefault("jwt_secret", "")
	viper.SetDefault("queue_max_age", 24*time.Hour)
	viper.SetDefault("config_file", "/opt/sms-gateway/sms-gateway.conf")

	viper.SetEnvKeyReplacer(strings.NewReplacer(".", "_"))
	viper.AutomaticEnv()

	configFile := viper.GetString("config_file")
	if configFile != "" {
		if _, err := os.Stat(configFile); err == nil {
			viper.SetConfigFile(configFile)
			viper.SetConfigType("env")
			if err := viper.ReadInConfig(); err != nil {
				return nil, err
			}
		}
	}

	cfg := &Config{}
	if err := viper.Unmarshal(cfg); err != nil {
		return nil, err
	}

	return cfg, nil
}

// RequireJWTSecret ensures JWTSecret is safe to sign tokens with.
//
// Anyone who knows the secret can mint an admin token, so a missing or short
// secret is refused rather than replaced by a well-known default. Dev mode only
// drives a mock modem, so when no secret is set it gets a random one that lasts
// until the process exits.
func (c *Config) RequireJWTSecret() error {
	if c.JWTSecret == "" && c.DevMode {
		b := make([]byte, minJWTSecretLength)
		if _, err := rand.Read(b); err != nil {
			return fmt.Errorf("generating dev JWT secret: %w", err)
		}
		c.JWTSecret = hex.EncodeToString(b)
		log.Println("No JWT secret set; using a random one for this dev session (logins end on restart)")
		return nil
	}

	if len(c.JWTSecret) < minJWTSecretLength {
		return fmt.Errorf("JWT secret (JWT_SECRET or --jwt-secret) must be at least %d characters; generate one with: openssl rand -base64 32", minJWTSecretLength)
	}
	return nil
}
