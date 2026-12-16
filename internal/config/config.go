package config

import (
	"fmt"
	"os"
	"reflect"

	"github.com/mtariq99/retrievion/models"
	"github.com/spf13/viper"
)

var Cfg models.Config

func bindEnvs(t reflect.Type) {
	for i := 0; i < t.NumField(); i++ {
		field := t.Field(i)
		ft := field.Type

		if ft.Kind() == reflect.Struct {
			bindEnvs(ft)
			continue
		}

		tag := field.Tag.Get("mapstructure")
		if tag == "" || tag == ",squash" {
			continue
		}

		_ = viper.BindEnv(tag)
	}
}

func Load() (*models.Config, error) {
	wd, _ := os.Getwd()
	fmt.Println("Working directory:", wd)

	env := os.Getenv("ENV")

	var configFile string
	switch env {
	case "prod":
		configFile = ".env.prod"
	case "staging":
		configFile = ".env.staging"
	default:
		configFile = ".env"
	}

	viper.SetConfigFile(configFile)
	viper.SetConfigType("env")
	viper.AutomaticEnv()

	bindEnvs(reflect.TypeOf(models.Config{}))

	if err := viper.ReadInConfig(); err != nil {
		fmt.Printf("No config file found (%s), using environment variables only\n", configFile)
	} else {
		fmt.Println("Using config file:", viper.ConfigFileUsed())
	}

	if err := viper.Unmarshal(&Cfg); err != nil {
		return nil, fmt.Errorf("failed to unmarshal config: %w", err)
	}

	// Defaults.
	if Cfg.Server.Port == "" {
		Cfg.Server.Port = "8080"
	}

	if Cfg.Server.AllowedOrigins == "" {
		Cfg.Server.AllowedOrigins = "http://localhost:3000"
	}

	if Cfg.Database.MaxOpenConns == 0 {
		Cfg.Database.MaxOpenConns = 50
	}

	if Cfg.Database.MaxIdleConns == 0 {
		Cfg.Database.MaxIdleConns = 10
	}

	if Cfg.Database.MigrationPath == "" {
		Cfg.Database.MigrationPath = "migrations"
	}

	if Cfg.LLM.MaxContextTokens == 0 {
		Cfg.LLM.MaxContextTokens = 8000
	}
	if Cfg.LLM.RequestsPerMinute == 0 {
		Cfg.LLM.RequestsPerMinute = 5 // matches today's ~4.6/min; raise to your API tier's quota
	}
	if Cfg.LLM.RequestBurst == 0 {
		Cfg.LLM.RequestBurst = 2 // lets one chat's rewrite + answer go back-to-back
	}
	// LLM pricing defaults (USD per 1M tokens). Verify against current Gemini pricing.
	if !viper.IsSet("LLM_INPUT_PRICE_PER_MILLION") {
		Cfg.LLM.InputPricePerMillion = 0.30
	}
	if !viper.IsSet("LLM_OUTPUT_PRICE_PER_MILLION") {
		Cfg.LLM.OutputPricePerMillion = 2.50
	}
	if Cfg.LLM.TokenizerModel == "" {
		Cfg.LLM.TokenizerModel = "gemini-2.5-flash"
	}

	if Cfg.Database.URL == "" && Cfg.Database.DSN == "" {
		return nil, fmt.Errorf(
			"DATABASE_URL or DATABASE_DSN is required but not set",
		)
	}

	return &Cfg, nil
}
