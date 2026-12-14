package target

import (
	"bytes"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

// A data directory with " #" must stay whole in the config; unquoted, YAML
// reads the rest as a comment and m3dbnode writes outside its directory.
// "$" must reach M3 as "$$", which its env expansion turns back into "$".
func TestM3ConfigQuotesPaths(t *testing.T) {
	dir := "/tmp/run #2/${HOME}/promql-compat-m3-1"
	escaped := strings.ReplaceAll(dir, "$", "$$")
	var b bytes.Buffer
	if err := m3Config.Execute(&b, m3ConfigData{Dir: dir, ports: make([]int, 9)}); err != nil {
		t.Fatal(err)
	}
	var cfg struct {
		DB struct {
			Filesystem struct {
				FilePathPrefix string `yaml:"filePathPrefix"`
			} `yaml:"filesystem"`
			Discovery struct {
				Config struct {
					Services []struct {
						Service struct {
							CacheDir string `yaml:"cacheDir"`
						} `yaml:"service"`
					} `yaml:"services"`
					SeedNodes struct {
						RootDir string `yaml:"rootDir"`
					} `yaml:"seedNodes"`
				} `yaml:"config"`
			} `yaml:"discovery"`
		} `yaml:"db"`
	}
	if err := yaml.Unmarshal(b.Bytes(), &cfg); err != nil {
		t.Fatal(err)
	}
	d := cfg.DB.Discovery.Config
	for _, c := range [][2]string{
		{cfg.DB.Filesystem.FilePathPrefix, escaped + "/db"},
		{d.Services[0].Service.CacheDir, escaped + "/kv"},
		{d.SeedNodes.RootDir, escaped + "/etcd"},
	} {
		if c[0] != c[1] {
			t.Errorf("got %q, want %q", c[0], c[1])
		}
	}
}
