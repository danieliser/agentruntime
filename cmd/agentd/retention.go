package main

import (
	"flag"
	"fmt"
	"os"
	"strconv"
	"time"

	"github.com/danieliser/agentruntime/pkg/api"
)

func retentionOptions(flags *flag.FlagSet) *api.RetentionConfig {
	config := &api.RetentionConfig{}
	flags.DurationVar(&config.MaxAge, "retention-max-age", 0, "Maximum age of finished sessions (0 disables)")
	flags.Int64Var(&config.MaxBytes, "retention-max-bytes", 0, "Maximum measured bytes of finished sessions (0 disables)")
	flags.DurationVar(&config.Interval, "retention-interval", api.DefaultRetentionInterval, "Interval between session retention checks")
	flags.BoolVar(&config.DryRun, "retention-dry-run", false, "Log retention candidates without removing them")
	return config
}

func configuredRetention(config api.RetentionConfig) (api.RetentionConfig, error) {
	var err error
	for env, duration := range map[string]*time.Duration{
		"AGENTD_RETENTION_MAX_AGE": &config.MaxAge, "AGENTD_RETENTION_INTERVAL": &config.Interval,
	} {
		if raw := os.Getenv(env); raw != "" {
			*duration, err = time.ParseDuration(raw)
			if err != nil {
				return config, fmt.Errorf("%s must be a Go duration", env)
			}
		}
	}
	if raw := os.Getenv("AGENTD_RETENTION_MAX_BYTES"); raw != "" {
		config.MaxBytes, err = strconv.ParseInt(raw, 10, 64)
		if err != nil {
			return config, fmt.Errorf("AGENTD_RETENTION_MAX_BYTES must be an integer")
		}
	}
	if raw := os.Getenv("AGENTD_RETENTION_DRY_RUN"); raw != "" {
		config.DryRun, err = strconv.ParseBool(raw)
		if err != nil {
			return config, fmt.Errorf("AGENTD_RETENTION_DRY_RUN must be a boolean")
		}
	}
	if config.MaxAge < 0 || config.MaxBytes < 0 || config.Interval <= 0 {
		return config, fmt.Errorf("retention limits must be nonnegative and the interval must be positive")
	}
	return config, nil
}
