package common

import (
	"encoding/json"
	"os"

	"github.com/juju/errors"
)

// Config struct
type Config struct {
	CoinName                string `json:"coin_name"`
	CoinShortcut            string `json:"coin_shortcut"`
	CoinLabel               string `json:"coin_label"`
	Network                 string `json:"network"`
	FourByteSignatures      string `json:"fourByteSignatures"`
	FiatRates               string `json:"fiat_rates"`
	FiatRatesParams         string `json:"fiat_rates_params"`
	FiatRatesVsCurrencies   string `json:"fiat_rates_vs_currencies"`
	BlockGolombFilterP      uint8  `json:"block_golomb_filter_p"`
	BlockFilterScripts      string `json:"block_filter_scripts"`
	BlockFilterUseZeroedKey bool   `json:"block_filter_use_zeroed_key"`
}

// GetConfig loads and parses the config file and returns Config struct
func GetConfig(configFile string) (*Config, error) {
	if configFile == "" {
		return nil, errors.New("Missing blockchaincfg configuration parameter")
	}

	configFileContent, err := ReadBlockchainCfg(configFile)
	if err != nil {
		return nil, err
	}

	var cn Config
	err = json.Unmarshal(configFileContent, &cn)
	if err != nil {
		return nil, errors.Annotatef(err, "Error parsing config file ")
	}
	return &cn, nil
}

// blockchainCfgEnvOverrides maps runtime environment variables to the blockchaincfg.json keys
// they replace. Packages bake the backend connection in at build time, but the container
// image ships one generic config per coin, so the operator supplies it at runtime instead.
var blockchainCfgEnvOverrides = []struct {
	env string
	key string
}{
	{"BB_RPC_URL", "rpc_url"},
	{"BB_RPC_URL_WS", "rpc_url_ws"},
	{"BB_RPC_USER", "rpc_user"},
	{"BB_RPC_PASS", "rpc_pass"},
	{"BB_MQ_URL", "message_queue_binding"},
	{"BB_CONSENSUS_URL", "consensusNodeVersion"},
}

// BlockchainCfgEnvOverrides returns the names of the set override variables, so the caller
// can log which config values came from the environment without logging the values.
func BlockchainCfgEnvOverrides() []string {
	var names []string
	for _, o := range blockchainCfgEnvOverrides {
		if os.Getenv(o.env) != "" {
			names = append(names, o.env)
		}
	}
	return names
}

// ReadBlockchainCfg reads blockchaincfg.json and applies the blockchainCfgEnvOverrides
// environment variables. Every reader of the file must use it so all of them see the same values.
func ReadBlockchainCfg(configFile string) ([]byte, error) {
	data, err := os.ReadFile(configFile)
	if err != nil {
		return nil, errors.Errorf("Error reading file %v, %v", configFile, err)
	}
	return applyBlockchainCfgEnvOverrides(data)
}

func applyBlockchainCfgEnvOverrides(data []byte) ([]byte, error) {
	if len(BlockchainCfgEnvOverrides()) == 0 {
		return data, nil
	}
	var cfg map[string]json.RawMessage
	if err := json.Unmarshal(data, &cfg); err != nil {
		return nil, errors.Annotatef(err, "Error parsing config file ")
	}
	for _, o := range blockchainCfgEnvOverrides {
		v := os.Getenv(o.env)
		if v == "" {
			continue
		}
		encoded, err := json.Marshal(v)
		if err != nil {
			return nil, err
		}
		cfg[o.key] = encoded
	}
	return json.Marshal(cfg)
}
