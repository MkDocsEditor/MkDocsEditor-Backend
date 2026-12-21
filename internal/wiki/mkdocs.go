package wiki

import (
	"log"
	"os"

	"gopkg.in/yaml.v3"
)

// readUseDirectoryURLs returns use_directory_urls of mkdocs.yml, true (the default of MkDocs)
// when it is not set or the file cannot be read
func readUseDirectoryURLs(configFile string) bool {
	data, err := os.ReadFile(configFile)
	if err != nil {
		log.Printf("Unable to read use_directory_urls from %s, assuming true: %v", configFile, err)
		return true
	}
	var config struct {
		UseDirectoryURLs *bool `yaml:"use_directory_urls"`
	}
	if err = yaml.Unmarshal(data, &config); err != nil {
		log.Printf("Unable to read use_directory_urls from %s, assuming true: %v", configFile, err)
		return true
	}
	return config.UseDirectoryURLs == nil || *config.UseDirectoryURLs
}

// readExtraCSS returns the extra_css files of mkdocs.yml. Other keys are not decoded, so an
// unexpected form of one of them (theme can be a plain string) does not matter.
func readExtraCSS(configFile string) ([]string, error) {
	data, err := os.ReadFile(configFile)
	if err != nil {
		return nil, err
	}
	var config struct {
		ExtraCSS []string `yaml:"extra_css"`
	}
	if err = yaml.Unmarshal(data, &config); err != nil {
		return nil, err
	}
	return config.ExtraCSS, nil
}
