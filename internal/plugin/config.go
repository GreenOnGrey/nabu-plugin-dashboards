package plugin

// Config is the environment of the dashboards plugin.
type Config struct {
	DatabaseURL string
	Addr        string
	Version     string
	CoreURL     string
}
