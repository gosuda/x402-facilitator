package main

import (
	"fmt"
	"math"
	"time"

	"github.com/gosuda/x402-facilitator/types"
	"github.com/knadh/koanf/parsers/toml"
	"github.com/knadh/koanf/providers/file"
	"github.com/knadh/koanf/v2"
)

const writeGrace = 45 * time.Second

type Config struct {
	Scheme                types.Scheme `mapstructure:"scheme"`
	Network               string       `mapstructure:"network"`
	Port                  int          `mapstructure:"port"`
	Url                   string       `mapstructure:"url"`
	PrivateKey            string       `mapstructure:"privateKey"`
	MaxRequestBodyBytes   *int64       `mapstructure:"maxRequestBodyBytes"`
	MaxConcurrentRequests *int         `mapstructure:"maxConcurrentRequests"`
	RequestTimeoutSeconds *int64       `mapstructure:"requestTimeoutSeconds"`
}

func LoadConfig(path string) (*Config, error) {
	var k = koanf.New(".")

	if err := k.Load(file.Provider(path), toml.Parser()); err != nil {
		return nil, err
	}
	var config Config
	if err := k.Unmarshal("", &config); err != nil {
		return nil, err
	}
	if config.MaxRequestBodyBytes != nil && *config.MaxRequestBodyBytes <= 0 {
		return nil, fmt.Errorf("maxRequestBodyBytes must be positive, got %d", *config.MaxRequestBodyBytes)
	}
	if config.MaxConcurrentRequests != nil && *config.MaxConcurrentRequests <= 0 {
		return nil, fmt.Errorf("maxConcurrentRequests must be positive, got %d", *config.MaxConcurrentRequests)
	}
	if config.RequestTimeoutSeconds != nil && !(*config.RequestTimeoutSeconds > 0 && *config.RequestTimeoutSeconds <= int64((time.Duration(math.MaxInt64)-writeGrace)/time.Second)) {
		return nil, fmt.Errorf("requestTimeoutSeconds out of range: %d", *config.RequestTimeoutSeconds)
	}
	return &config, nil
}
