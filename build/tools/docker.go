package build

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"text/template"
)

// DockerCoinConfig is everything the container image needs to start Blockbook for one coin:
// the rendered blockchaincfg.json and the command-line arguments the systemd unit would pass.
type DockerCoinConfig struct {
	Alias         string
	Name          string
	InternalPort  int
	PublicPort    int
	BlockchainCfg []byte
	Args          []string
}

// BuildVarsInEnv returns the set build-time variables that LoadConfig would bake into a config.
// The image generator refuses to run with any of them, so private backend URLs or peers from a
// CI environment cannot end up in a published image.
func BuildVarsInEnv() []string {
	var found []string
	for _, env := range os.Environ() {
		key, _, _ := strings.Cut(env, "=")
		for _, prefix := range rpcEnvPrefixes() {
			if strings.HasPrefix(key, prefix) {
				found = append(found, key)
				break
			}
		}
	}
	sort.Strings(found)
	return found
}

// RenderDockerCoinConfig renders the image config of one coin. It returns nil for configs
// without a Blockbook section, such as standalone consensus-layer backends.
func RenderDockerCoinConfig(config *Config, templateDir string) (*DockerCoinConfig, error) {
	if isEmpty(config, "blockbook") {
		return nil, nil
	}

	t, err := template.Must(config.ParseTemplate().Clone()).ParseFiles(filepath.Join(templateDir, "blockbook", "blockchaincfg.json"))
	if err != nil {
		return nil, err
	}
	var cfg bytes.Buffer
	if err := t.ExecuteTemplate(&cfg, "main", config); err != nil {
		return nil, fmt.Errorf("%s: blockchaincfg.json: %w", config.Coin.Alias, err)
	}

	internal, err := renderConfigTemplate(config, "Blockbook.InternalBindingTemplate")
	if err != nil {
		return nil, fmt.Errorf("%s: internal binding: %w", config.Coin.Alias, err)
	}
	public, err := renderConfigTemplate(config, "Blockbook.PublicBindingTemplate")
	if err != nil {
		return nil, fmt.Errorf("%s: public binding: %w", config.Coin.Alias, err)
	}
	args := []string{"-internal=" + internal, "-public=" + public}
	if config.Blockbook.ExplorerURL != "" {
		args = append(args, "-explorer="+config.Blockbook.ExplorerURL)
	}
	// The systemd unit word-splits additional_params the same way.
	args = append(args, strings.Fields(config.Blockbook.AdditionalParams)...)

	return &DockerCoinConfig{
		Alias:         config.Coin.Alias,
		Name:          config.Coin.Name,
		InternalPort:  config.Ports.BlockbookInternal,
		PublicPort:    config.Ports.BlockbookPublic,
		BlockchainCfg: cfg.Bytes(),
		Args:          args,
	}, nil
}

// WriteDockerCoinConfigs renders every coin under configsDir into outputDir as
// <alias>/blockchaincfg.json and <alias>/args (one argument per line), plus a coins.tsv index
// of alias, coin name, public port and internal port.
func WriteDockerCoinConfigs(configsDir, templateDir, outputDir string) (int, error) {
	if vars := BuildVarsInEnv(); len(vars) > 0 {
		return 0, fmt.Errorf("refusing to render image configs with build variables set: %s", strings.Join(vars, ", "))
	}
	entries, err := os.ReadDir(filepath.Join(configsDir, "coins"))
	if err != nil {
		return 0, err
	}
	if err := os.MkdirAll(outputDir, 0o755); err != nil {
		return 0, err
	}

	var index strings.Builder
	n := 0
	for _, entry := range entries {
		coin, ok := strings.CutSuffix(entry.Name(), ".json")
		if !ok || entry.IsDir() {
			continue
		}
		config, err := LoadConfig(configsDir, coin)
		if err != nil {
			return 0, fmt.Errorf("%s: %w", coin, err)
		}
		dc, err := RenderDockerCoinConfig(config, templateDir)
		if err != nil {
			return 0, err
		}
		if dc == nil {
			continue
		}
		dir := filepath.Join(outputDir, dc.Alias)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return 0, err
		}
		if err := os.WriteFile(filepath.Join(dir, "blockchaincfg.json"), dc.BlockchainCfg, 0o644); err != nil {
			return 0, err
		}
		if err := os.WriteFile(filepath.Join(dir, "args"), []byte(strings.Join(dc.Args, "\n")+"\n"), 0o644); err != nil {
			return 0, err
		}
		fmt.Fprintf(&index, "%s\t%s\t%d\t%d\n", dc.Alias, dc.Name, dc.PublicPort, dc.InternalPort)
		n++
	}
	if err := os.WriteFile(filepath.Join(outputDir, "coins.tsv"), []byte(index.String()), 0o644); err != nil {
		return 0, err
	}
	return n, nil
}
