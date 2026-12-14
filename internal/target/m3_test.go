package target

import (
	"bytes"
	"testing"

	"go.yaml.in/yaml/v3"
)

// A data directory with " #" must stay whole in the config; unquoted, YAML
// reads the rest as a comment and m3dbnode writes outside its directory.
func TestM3ConfigQuotesPaths(t *testing.T) {
	dir := "/tmp/run #2/promql-compat-m3-1"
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
		{cfg.DB.Filesystem.FilePathPrefix, dir + "/db"},
		{d.Services[0].Service.CacheDir, dir + "/kv"},
		{d.SeedNodes.RootDir, dir + "/etcd"},
	} {
		if c[0] != c[1] {
			t.Errorf("got %q, want %q", c[0], c[1])
		}
	}
}
