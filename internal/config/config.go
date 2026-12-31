// Copyright 2025 Blink Labs Software
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package config

import (
	"errors"
	"fmt"
	"maps"
	"os"

	"github.com/blinklabs-io/adder/internal/logging"
	"github.com/blinklabs-io/adder/plugin"
	"github.com/kelseyhightower/envconfig"
	"github.com/spf13/pflag"
	"gopkg.in/yaml.v2"
)

// ByronGenesisConfig holds Byron era genesis parameters
type ByronGenesisConfig struct {
	EndSlot            *uint64 `yaml:"end_slot"              envconfig:"BYRON_GENESIS_END_SLOT"`
	EpochLength        uint64  `yaml:"epoch_length"          envconfig:"BYRON_GENESIS_EPOCH_LENGTH"`
	ByronSlotsPerEpoch uint64  `yaml:"byron_slots_per_epoch" envconfig:"BYRON_GENESIS_BYRON_SLOTS_PER_EPOCH"`
}

// ShelleyGenesisConfig holds Shelley era genesis parameters
type ShelleyGenesisConfig struct {
	EpochLength uint64 `yaml:"epoch_length" envconfig:"SHELLEY_GENESIS_EPOCH_LENGTH"`
}

const (
	DefaultInputPlugin  = "chainsync"
	DefaultOutputPlugin = "log"
)

// NamedOutput is a standalone output instance. Its options belong only to
// that instance, including when several instances use the same plugin.
type NamedOutput struct {
	Name    string         `yaml:"name"`
	Plugin  string         `yaml:"plugin"`
	Options map[string]any `yaml:"options"`
	Filters []OutputFilter `yaml:"filters"`
}

// OutputFilter selects a single event family and optional Cardano criteria.
type OutputFilter struct {
	Type              string   `yaml:"type"`
	Addresses         []string `yaml:"addresses"`
	Policies          []string `yaml:"policies"`
	AssetFingerprints []string `yaml:"asset-fingerprints"`
	PoolIDs           []string `yaml:"pool-ids"`
	DRepIDs           []string `yaml:"drep-ids"`
}

type Config struct {
	Outputs           []NamedOutput                        `yaml:"outputs,omitempty" ignored:"true"`
	DiagnosticLevel   string                               `yaml:"diagnostic_level,omitempty" ignored:"true"`
	ByronGenesis      ByronGenesisConfig                   `yaml:"byron_genesis"       envconfig:"BYRON_GENESIS"`
	Plugin            map[string]map[string]map[string]any `yaml:"plugins"                                             ignored:"true"`
	ConfigFile        string                               `yaml:"-"                                                   ignored:"true"`
	Input             string                               `yaml:"input"               envconfig:"INPUT"`
	Output            string                               `yaml:"output"              envconfig:"OUTPUT"`
	KupoUrl           string                               `yaml:"kupo_url"            envconfig:"KUPO_URL"`
	Api               ApiConfig                            `yaml:"api"                 envconfig:"API"`
	Debug             DebugConfig                          `yaml:"debug"               envconfig:"DEBUG"`
	ShelleyGenesis    ShelleyGenesisConfig                 `yaml:"shelley_genesis"     envconfig:"SHELLEY_GENESIS"`
	ShelleyTransEpoch int32                                `yaml:"shelley_trans_epoch" envconfig:"SHELLEY_TRANS_EPOCH"`
	Version           bool                                 `yaml:"-"                                                   ignored:"true"`
}

type ApiConfig struct {
	ListenAddress string          `yaml:"address" envconfig:"API_ADDRESS"`
	ListenPort    uint            `yaml:"port"    envconfig:"API_PORT"`
	Events        ApiEventsConfig `yaml:"events"  envconfig:"API_EVENTS"`
}

type ApiEventsConfig struct {
	BufferSize uint `yaml:"buffer-size" envconfig:"API_EVENTS_BUFFER_SIZE"`
}

type DebugConfig struct {
	ListenAddress string `yaml:"address" envconfig:"DEBUG_ADDRESS"`
	ListenPort    uint   `yaml:"port"    envconfig:"DEBUG_PORT"`
}

type legacyLoggingConfig struct {
	Level any `yaml:"level"`
}

// New returns independent application defaults.
func New() *Config {
	return &Config{
		Api: ApiConfig{
			ListenAddress: "0.0.0.0",
			ListenPort:    8080,
			Events: ApiEventsConfig{
				BufferSize: 100,
			},
		},
		Debug: DebugConfig{
			ListenAddress: "localhost",
			ListenPort:    0,
		},
		Input:             DefaultInputPlugin,
		Output:            DefaultOutputPlugin,
		KupoUrl:           "",
		ShelleyTransEpoch: 208,
		ByronGenesis: ByronGenesisConfig{
			EpochLength:        21600,
			ByronSlotsPerEpoch: 21600,
			EndSlot:            func() *uint64 { v := uint64(4492799); return &v }(),
		},
		ShelleyGenesis: ShelleyGenesisConfig{
			EpochLength: 432000,
		},
	}
}

var globalConfig = New()

// Load replaces c with freshly resolved defaults, YAML, and environment values.
// A failed load leaves c unchanged. Load is not concurrent with readers of c.
func (c *Config) Load(configFile string) error {
	return c.LoadWithFlags(configFile, nil)
}

// LoadWithFlags applies defaults < YAML < environment < explicit CLI flags.
// Flag storage is independent of c, so the same FlagSet can be reused on reload.
func (c *Config) LoadWithFlags(configFile string, fs *pflag.FlagSet) error {
	next := New()
	next.ConfigFile = configFile
	byronSlotsSet := false
	if configFile != "" {
		buf, err := os.ReadFile(configFile)
		if err != nil {
			return fmt.Errorf("error reading config file: %w", err)
		}
		var fields struct {
			Byron struct {
				Slots *uint64 `yaml:"byron_slots_per_epoch"`
			} `yaml:"byron_genesis"`
		}
		if err := yaml.Unmarshal(buf, &fields); err == nil {
			byronSlotsSet = fields.Byron.Slots != nil
		}
		if err := unmarshalConfigYAML(buf, next); err != nil {
			return fmt.Errorf("error parsing config file: %w", err)
		}
	}
	if next.Outputs != nil {
		if _, ok := os.LookupEnv("OUTPUT"); ok || (fs != nil && fs.Changed("output")) ||
			plugin.HasOverrides(plugin.PluginTypeOutput, fs) || plugin.HasOverrides(plugin.PluginTypeFilter, fs) {
			return errors.New("outputs conflicts with explicit output or filter settings")
		}
	}
	if err := envconfig.Process("", next); err != nil {
		var parse *envconfig.ParseError
		if errors.As(err, &parse) {
			return fmt.Errorf(
				"error processing environment %s as %s: %w",
				parse.KeyName,
				parse.TypeName,
				err,
			)
		}
		return fmt.Errorf("error processing environment: %w", err)
	}
	if fs != nil {
		for name, dest := range map[string]*string{
			"config": &next.ConfigFile, "input": &next.Input, "output": &next.Output,
			"api-address":   &next.Api.ListenAddress,
			"debug-address": &next.Debug.ListenAddress,
		} {
			if fs.Changed(name) {
				value, err := fs.GetString(name)
				if err != nil {
					return err
				}
				*dest = value
			}
		}
		for name, dest := range map[string]*uint{"api-port": &next.Api.ListenPort, "debug-port": &next.Debug.ListenPort} {
			if fs.Changed(name) {
				value, err := fs.GetUint(name)
				if err != nil {
					return err
				}
				*dest = value
			}
		}
		if fs.Changed("version") {
			value, err := fs.GetBool("version")
			if err != nil {
				return err
			}
			next.Version = value
		}
	}
	if _, ok := os.LookupEnv("BYRON_GENESIS_BYRON_SLOTS_PER_EPOCH"); ok {
		byronSlotsSet = true
	}
	if !byronSlotsSet {
		next.ByronGenesis.ByronSlotsPerEpoch = next.ByronGenesis.EpochLength
	}
	if next.ShelleyTransEpoch < 0 {
		return errors.New("shelley_trans_epoch must be nonnegative")
	}
	if next.Api.ListenPort > 65535 || next.Debug.ListenPort > 65535 {
		return errors.New("API and debug ports must be between 0 and 65535")
	}
	*c = *next
	return nil
}

func unmarshalConfigYAML(data []byte, cfg *Config) error {
	// A plain map, unlike yaml.MapSlice, keeps keys contributed by a
	// "<<" merge, so an explicit or merged null logging key is still seen.
	var fields map[any]any
	if err := yaml.Unmarshal(data, &fields); err != nil {
		return err
	}
	_, legacyPresent := fields["logging"]

	type yamlConfig Config
	decoded := struct {
		Current yamlConfig           `yaml:",inline"`
		Legacy  *legacyLoggingConfig `yaml:"logging"`
	}{
		Current: yamlConfig(*cfg),
	}
	if err := yaml.UnmarshalStrict(data, &decoded); err != nil {
		return err
	}
	*cfg = Config(decoded.Current)
	if _, specified := fields["outputs"]; specified {
		if len(cfg.Outputs) == 0 {
			return errors.New("outputs must contain at least one named output")
		}
		if err := validateSelectors(fields["outputs"]); err != nil {
			return err
		}
		if _, single := fields["output"]; single || legacyPresent || len(cfg.Plugin["output"]) > 0 || len(cfg.Plugin["filter"]) > 0 {
			return errors.New("outputs conflicts with output, logging, plugins.output or plugins.filter")
		}
	}
	if _, specified := fields["diagnostic_level"]; specified {
		if cfg.Outputs == nil {
			return errors.New("diagnostic_level requires outputs")
		}
		if _, err := logging.ParseLevel(cfg.DiagnosticLevel); err != nil {
			return fmt.Errorf("diagnostic_level: %w", err)
		}
	}
	if !legacyPresent {
		return nil
	}
	if decoded.Legacy == nil {
		return errors.New("legacy logging must contain a level")
	}
	level, ok := decoded.Legacy.Level.(string)
	if !ok {
		return errors.New("legacy logging.level must be a string")
	}
	if _, err := logging.ParseLevel(level); err != nil {
		return fmt.Errorf("legacy logging.level: %w", err)
	}
	if cfg.Plugin["output"]["log"] != nil {
		if _, exists := cfg.Plugin["output"]["log"]["level"]; exists {
			return nil
		}
	}
	if cfg.Plugin == nil {
		cfg.Plugin = make(map[string]map[string]map[string]any)
	}
	if cfg.Plugin["output"] == nil {
		cfg.Plugin["output"] = make(map[string]map[string]any)
	}
	if cfg.Plugin["output"]["log"] == nil {
		cfg.Plugin["output"]["log"] = make(map[string]any)
	}
	cfg.Plugin["output"]["log"]["level"] = level
	return nil
}

// YAML null and an omitted slice both decode to nil. Reject an explicit
// empty selector rather than silently broadening an output's subscription.
func validateSelectors(raw any) error {
	outputs, _ := raw.([]any)
	for i, entry := range outputs {
		out, _ := entry.(map[any]any)
		value, specified := out["filters"]
		if !specified {
			continue
		}
		rules, _ := value.([]any)
		if len(rules) == 0 {
			return fmt.Errorf("outputs[%d]: filters must be a nonempty list", i)
		}
		for j, item := range rules {
			rule, _ := item.(map[any]any)
			for key, criterion := range rule {
				if key == "type" {
					continue
				}
				values, _ := criterion.([]any)
				if len(values) == 0 {
					return fmt.Errorf("outputs[%d].filters[%d]: %v must be a nonempty list", i, j, key)
				}
			}
		}
	}
	return nil
}

// BindFlags registers independent CLI storage initialized from standard defaults.
func (c *Config) BindFlags(fs *pflag.FlagSet) error {
	c = New()
	fs.StringVar(&c.ConfigFile, "config", "", "path to config file to load")
	fs.BoolVar(&c.Version, "version", false, "show version and exit")
	fs.StringVar(
		&c.Input,
		"input",
		DefaultInputPlugin,
		"input plugin to use, 'list' to show available",
	)
	fs.StringVar(
		&c.Output,
		"output",
		DefaultOutputPlugin,
		"output plugin to use, 'list' to show available",
	)
	fs.StringVar(
		&c.Api.ListenAddress,
		"api-address",
		c.Api.ListenAddress,
		"API listen address",
	)
	fs.UintVar(
		&c.Api.ListenPort,
		"api-port",
		c.Api.ListenPort,
		"API listen port",
	)
	fs.StringVar(
		&c.Debug.ListenAddress,
		"debug-address",
		c.Debug.ListenAddress,
		"debug listener address",
	)
	fs.UintVar(
		&c.Debug.ListenPort,
		"debug-port",
		c.Debug.ListenPort,
		"debug listener port (0 to disable)",
	)
	return plugin.PopulateCmdlineOptions(fs)
}

// GetConfig returns the global config instance
func GetConfig() *Config {
	return globalConfig
}

// ResolvePlugins snapshots plugin configuration. The top-level Kupo URL supplies
// a fallback only when an input's YAML does not explicitly provide kupo-url.
func (c *Config) ResolvePlugins(
	fs *pflag.FlagSet,
) (*plugin.Configuration, error) {
	data := make(map[string]map[string]map[string]any, len(c.Plugin))
	for kind, entries := range c.Plugin {
		data[kind] = make(map[string]map[string]any, len(entries))
		for name, values := range entries {
			data[kind][name] = maps.Clone(values)
		}
	}
	if data["input"] == nil {
		data["input"] = make(map[string]map[string]any)
	}
	for _, entry := range plugin.GetPlugins(plugin.PluginTypeInput) {
		if !entryHasOption(entry, "kupo-url") {
			continue
		}
		if data["input"][entry.Name] == nil {
			data["input"][entry.Name] = make(map[string]any)
		}
		if _, set := data["input"][entry.Name]["kupo-url"]; !set {
			data["input"][entry.Name]["kupo-url"] = c.KupoUrl
		}
	}
	return plugin.ResolveConfig(data, fs, nil)
}

func entryHasOption(entry plugin.PluginEntry, name string) bool {
	for _, option := range entry.Options {
		if option.Name == name {
			return true
		}
	}
	return false
}
