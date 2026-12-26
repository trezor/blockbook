package build

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

const (
	repoConfigsDir   = "../../configs"
	repoTemplatesDir = "../templates"
)

func TestRenderDockerCoinConfigBitcoin(t *testing.T) {
	t.Setenv(buildEnvVar, buildEnvProd)
	config, err := LoadConfig(repoConfigsDir, "bitcoin")
	if err != nil {
		t.Fatal(err)
	}
	dc, err := RenderDockerCoinConfig(config, repoTemplatesDir)
	if err != nil {
		t.Fatal(err)
	}
	if dc == nil {
		t.Fatal("bitcoin has a Blockbook section and must render")
	}
	want := []string{"-internal=:9030", "-public=:9130"}
	want = append(want, strings.Fields(config.Blockbook.AdditionalParams)...)
	if !reflect.DeepEqual(dc.Args, want) {
		t.Fatalf("args = %v, want %v", dc.Args, want)
	}
	var cfg map[string]any
	if err := json.Unmarshal(dc.BlockchainCfg, &cfg); err != nil {
		t.Fatalf("rendered blockchaincfg.json is not valid JSON: %v", err)
	}
	if cfg["coin_name"] != "Bitcoin" || cfg["rpc_url"] != "http://127.0.0.1:8030" {
		t.Fatalf("unexpected rendered config: coin_name=%v rpc_url=%v", cfg["coin_name"], cfg["rpc_url"])
	}
}

func TestRenderDockerCoinConfigSkipsBackendOnlyCoin(t *testing.T) {
	t.Setenv(buildEnvVar, buildEnvProd)
	config, err := LoadConfig(repoConfigsDir, "ethereum_consensus")
	if err != nil {
		t.Fatal(err)
	}
	dc, err := RenderDockerCoinConfig(config, repoTemplatesDir)
	if err != nil {
		t.Fatal(err)
	}
	if dc != nil {
		t.Fatalf("backend-only coin rendered as %+v", dc)
	}
}

func TestWriteDockerCoinConfigsRendersEveryBlockbookCoin(t *testing.T) {
	t.Setenv(buildEnvVar, buildEnvProd)
	out := t.TempDir()
	n, err := WriteDockerCoinConfigs(repoConfigsDir, repoTemplatesDir, out)
	if err != nil {
		t.Fatal(err)
	}
	index, err := os.ReadFile(filepath.Join(out, "coins.tsv"))
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(index)), "\n")
	if n == 0 || len(lines) != n {
		t.Fatalf("rendered %d coins, index has %d lines", n, len(lines))
	}
	for _, line := range lines {
		alias := strings.Split(line, "\t")[0]
		data, err := os.ReadFile(filepath.Join(out, alias, "blockchaincfg.json"))
		if err != nil {
			t.Fatal(err)
		}
		if !json.Valid(data) {
			t.Errorf("%s: invalid blockchaincfg.json", alias)
		}
		if _, err := os.Stat(filepath.Join(out, alias, "args")); err != nil {
			t.Errorf("%s: %v", alias, err)
		}
	}
}

func TestWriteDockerCoinConfigsRefusesBuildVars(t *testing.T) {
	t.Setenv(buildEnvVar, buildEnvProd)
	t.Setenv(prodRPCURLHTTPPrefix+"bitcoin", "http://private-backend:8030")
	if _, err := WriteDockerCoinConfigs(repoConfigsDir, repoTemplatesDir, t.TempDir()); err == nil {
		t.Fatal("expected refusal while a build variable is set")
	}
}
