package configuration

import (
	"fmt"
	"log"
	"os"
	"path/filepath"

	"github.com/spf13/viper"
)

// default name of the MkDocs configuration file inside the project folder
const mkdocsConfigFileDefaultName = "mkdocs.yml"

// DefaultMetricsPort is the port of the metrics server
const DefaultMetricsPort = 9413

// DefaultStateDirName is the name of the state folder inside the project folder
const DefaultStateDirName = ".mkdocseditor"

// Defaults of mkdocs.history
const (
	DefaultWarnOperations      = 500_000
	DefaultCompactIntervalDays = 30
	DefaultArchiveDays         = 183
)

type Configuration struct {
	Server ServerConfiguration `yaml:"server"`
	MkDocs MkDocsConfiguration `yaml:"mkdocs"`
	Git    GitConfiguration    `yaml:"git"`
}

var CurrentConfig Configuration

// obsoleteKeys are keys that the backend no longer reads. A configuration file that still has
// one loads as before; the backend only logs a warning.
var obsoleteKeys = []struct{ key, reason string }{
	{"server.wikiUrl", "there is no published MkDocs site anymore"},
}

// InitConfig reads the configuration file into CurrentConfig
func InitConfig(cfgFile string) error {
	viper.SetConfigName("mkdocsrest")

	if cfgFile != "" {
		// Use config file from the flag.
		viper.SetConfigFile(cfgFile)
	} else {
		home, err := os.UserHomeDir()
		if err != nil {
			return fmt.Errorf("unable to detect the home directory: %w", err)
		}

		viper.AddConfigPath(".")
		viper.AddConfigPath(home)
		viper.AddConfigPath(filepath.Join(home, ".mkdocsrest"))
		viper.AddConfigPath("/etc/mkdocsrest/")
	}

	viper.AutomaticEnv() // read in environment variables that match

	if err := viper.ReadInConfig(); err != nil {
		return fmt.Errorf("unable to read the configuration file: %w", err)
	}
	if err := viper.Unmarshal(&CurrentConfig); err != nil {
		return fmt.Errorf("unable to decode the configuration file: %w", err)
	}
	for _, key := range ObsoleteKeysInUse() {
		log.Printf("WARNING: the configuration key %s is obsolete and ignored, delete it", key)
	}

	setDefaultValues()
	return nil
}

// ObsoleteKeysInUse returns the obsolete keys that the configuration file read last still has,
// each with the reason it is gone
func ObsoleteKeysInUse() []string {
	var keys []string
	for _, k := range obsoleteKeys {
		if viper.IsSet(k.key) {
			keys = append(keys, k.key+" ("+k.reason+")")
		}
	}
	return keys
}

func setDefaultValues() {
	CurrentConfig.Git.setDefaults()
	if CurrentConfig.Server.Metrics.Host == "" {
		CurrentConfig.Server.Metrics.Host = CurrentConfig.Server.Host
	}
	if CurrentConfig.Server.Metrics.Port == 0 {
		CurrentConfig.Server.Metrics.Port = DefaultMetricsPort
	}
	if CurrentConfig.MkDocs.DocsPath == "" {
		CurrentConfig.MkDocs.DocsPath = filepath.Join(CurrentConfig.MkDocs.ProjectPath, "docs")
	}
	if CurrentConfig.MkDocs.StateDir == "" {
		CurrentConfig.MkDocs.StateDir = filepath.Join(CurrentConfig.MkDocs.ProjectPath, DefaultStateDirName)
	}
	if CurrentConfig.MkDocs.History.WarnOperations == 0 {
		CurrentConfig.MkDocs.History.WarnOperations = DefaultWarnOperations
	}
	if CurrentConfig.MkDocs.History.CompactIntervalDays == 0 {
		CurrentConfig.MkDocs.History.CompactIntervalDays = DefaultCompactIntervalDays
	}
	if CurrentConfig.MkDocs.History.ArchiveDays == 0 {
		CurrentConfig.MkDocs.History.ArchiveDays = DefaultArchiveDays
	}
	if CurrentConfig.MkDocs.ConfigFile == "" {
		CurrentConfig.MkDocs.ConfigFile = filepath.Join(CurrentConfig.MkDocs.ProjectPath, mkdocsConfigFileDefaultName)
	}
}
