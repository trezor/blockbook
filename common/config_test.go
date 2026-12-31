//go:build unittest

package common

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

const testBlockchainCfg = `{"coin_name":"Bitcoin","rpc_url":"http://127.0.0.1:8030","rpc_url_ws":"","rpc_user":"rpc","rpc_pass":"rpc","message_queue_binding":"tcp://127.0.0.1:38330","parse":true}`

func clearBlockchainCfgEnv(t *testing.T) {
	t.Helper()
	for _, o := range blockchainCfgEnvOverrides {
		t.Setenv(o.env, "")
	}
}

func TestReadBlockchainCfgWithoutOverridesKeepsFileBytes(t *testing.T) {
	clearBlockchainCfgEnv(t)
	path := filepath.Join(t.TempDir(), "blockchaincfg.json")
	if err := os.WriteFile(path, []byte(testBlockchainCfg), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := ReadBlockchainCfg(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != testBlockchainCfg {
		t.Fatalf("config changed without overrides: %s", got)
	}
	if names := BlockchainCfgEnvOverrides(); len(names) != 0 {
		t.Fatalf("unexpected overrides %v", names)
	}
}

func TestReadBlockchainCfgAppliesOverrides(t *testing.T) {
	clearBlockchainCfgEnv(t)
	t.Setenv("BB_RPC_URL", "http://bitcoind:8030")
	t.Setenv("BB_RPC_PASS", `p"a\ss`)
	t.Setenv("BB_MQ_URL", "tcp://bitcoind:38330")
	path := filepath.Join(t.TempDir(), "blockchaincfg.json")
	if err := os.WriteFile(path, []byte(testBlockchainCfg), 0o600); err != nil {
		t.Fatal(err)
	}
	data, err := ReadBlockchainCfg(path)
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{
		"coin_name":             "Bitcoin",
		"rpc_url":               "http://bitcoind:8030",
		"rpc_url_ws":            "",
		"rpc_user":              "rpc",
		"rpc_pass":              `p"a\ss`,
		"message_queue_binding": "tcp://bitcoind:38330",
		"parse":                 true,
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	if names := BlockchainCfgEnvOverrides(); !reflect.DeepEqual(names, []string{"BB_RPC_URL", "BB_RPC_PASS", "BB_MQ_URL"}) {
		t.Fatalf("unexpected override names %v", names)
	}

	cfg, err := GetConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.CoinName != "Bitcoin" {
		t.Fatalf("GetConfig coin name %q", cfg.CoinName)
	}
}

func TestReadBlockchainCfgRejectsNonObjectWithOverrides(t *testing.T) {
	clearBlockchainCfgEnv(t)
	t.Setenv("BB_RPC_URL", "http://bitcoind:8030")
	path := filepath.Join(t.TempDir(), "blockchaincfg.json")
	if err := os.WriteFile(path, []byte(`[1,2]`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadBlockchainCfg(path); err == nil {
		t.Fatal("expected error for non-object config")
	}
}
