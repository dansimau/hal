package hal

import (
	"os"
	"path/filepath"
	"time"

	"gopkg.in/yaml.v3"
)

const configFilename = "hal.yaml"

type Config struct {
	HomeAssistant     HomeAssistantConfig `yaml:"homeAssistant"`
	Location          LocationConfig      `yaml:"location"`
	DatabasePath      string              `yaml:"databasePath"`
	ReconnectInterval time.Duration       `yaml:"reconnectInterval"`

	// PingInterval is how often to send a heartbeat ping to Home Assistant to
	// keep the connection active. Defaults to 30s if unset.
	PingInterval time.Duration `yaml:"pingInterval"`

	// ReadTimeout is how long to wait for any data from Home Assistant before
	// treating the connection as stale and reconnecting. Should be larger than
	// PingInterval. Defaults to 60s if unset.
	ReadTimeout time.Duration `yaml:"readTimeout"`
}

type HomeAssistantConfig struct {
	Host   string `yaml:"host"`
	Token  string `yaml:"token"`
	UserID string `yaml:"userId"`

	// InsecureSkipVerify disables TLS certificate verification when Host uses
	// https:// or wss://. Only use this for a self-signed certificate on a
	// trusted network: it leaves the connection open to interception.
	InsecureSkipVerify bool `yaml:"insecureSkipVerify"`
}

type LocationConfig struct {
	Latitude  float64 `yaml:"lat"`
	Longitude float64 `yaml:"lng"`
}

func LoadConfig() (*Config, error) {
	configPath, err := searchParentsForFileFromCwd(configFilename)
	if err != nil {
		return nil, err
	}

	yamlBytes, err := os.ReadFile(configPath)
	if err != nil {
		return nil, err
	}

	config := Config{}

	err = yaml.Unmarshal(yamlBytes, &config)
	if err != nil {
		return nil, err
	}

	return &config, nil
}

func searchParentsForFile(filename, searchPath string) (path string, err error) {
	for _, path := range getParents(searchPath) {
		f := filepath.Join(path, filename)
		if fileExists(f) {
			return f, nil
		}
	}

	return "", nil
}

func searchParentsForFileFromCwd(filename string) (path string, err error) {
	wd, err := os.Getwd()
	if err != nil {
		return "", err
	}

	return searchParentsForFile(filename, wd)
}

func getParents(basePath string) (paths []string) {
	root := basePath

	for root != "/" {
		paths = append(paths, root)
		root = filepath.Dir(root)
	}

	paths = append(paths, "/")

	return paths
}

func fileExists(path string) bool {
	_, err := os.Stat(path)

	return !os.IsNotExist(err)
}
