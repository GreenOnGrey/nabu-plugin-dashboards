package plugin

import (
	"os"
	"strings"
)

// Config is the environment of the dashboards plugin.
type Config struct {
	DatabaseURL  string
	Addr         string
	Version      string
	CoreURL      string
	PublicAPIURL string
	JWKSURL      string
	WebDir       string
	Secret       string
}

// LoadConfig reads the plugin environment. The installer gives every plugin
// DATABASE_URL; DASHBOARDS_DATABASE_URL stays an accepted explicit alias.
func LoadConfig() Config {
	db := strings.TrimSpace(os.Getenv("DASHBOARDS_DATABASE_URL"))
	if db == "" {
		db = os.Getenv("DATABASE_URL")
	}
	addr := strings.TrimSpace(os.Getenv("HTTP_ADDR"))
	if addr == "" {
		addr = ":8080"
	}
	return Config{
		DatabaseURL:  db,
		Addr:         addr,
		Version:      os.Getenv("PLUGIN_VERSION"),
		CoreURL:      strings.TrimRight(os.Getenv("NABU_CORE_URL"), "/"),
		PublicAPIURL: strings.TrimRight(os.Getenv("NABU_PUBLIC_API_URL"), "/"),
		JWKSURL:      os.Getenv("NABU_JWKS_URL"),
		WebDir:       envOr("WEB_DIR", "/web"),
		Secret:       os.Getenv("PLUGIN_SECRET"),
	}
}

func envOr(k, def string) string {
	if v := strings.TrimSpace(os.Getenv(k)); v != "" {
		return v
	}
	return def
}

func versionOr(v string) string {
	if v == "" {
		return "dev"
	}
	return v
}

// JWKS is the address of the signing keys of nabu-core.
func (c Config) JWKS() string {
	if c.JWKSURL != "" {
		return c.JWKSURL
	}
	base := c.PublicAPIURL
	if base == "" {
		base = c.CoreURL
	}
	if base == "" {
		return ""
	}
	return strings.TrimRight(base, "/") + "/.well-known/jwks.json"
}
