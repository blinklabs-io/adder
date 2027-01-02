// Copyright 2026 Blink Labs Software
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"os"
	"os/signal"
	"syscall"

	"github.com/blinklabs-io/adder/internal/config"
	"github.com/blinklabs-io/adder/internal/logging"
	"github.com/blinklabs-io/adder/managed"
	"github.com/blinklabs-io/adder/pipeline"
	"github.com/blinklabs-io/adder/plugin"
)

func runCloudManaged(resolved *plugin.Configuration) error {
	if cfg.Output != config.DefaultOutputPlugin {
		return errors.New("cloud mode requires the default output because assignments select destinations")
	}
	if managedOptions.ConfigDir != "" || managedOptions.CredentialsDir != "" || managedTokenFile != "" {
		return errors.New("cloud mode supplies its own configuration and credentials")
	}
	if err := validateManagedInput(resolved); err != nil {
		return err
	}
	input, err := resolved.New(plugin.PluginTypeInput, "chainsync")
	if err != nil {
		return err
	}
	source, err := resolved.Options(plugin.PluginTypeInput, "chainsync")
	if err != nil {
		return err
	}
	opt := managed.CloudOptions{
		APIOrigin:       cloudAPIOrigin,
		EnrollmentToken: os.Getenv("ADDER_CLOUD_WORKER_TOKEN"),
		Network:         source.String("network"),
		NetworkMagic:    source.Uint("network-magic"),
	}
	if opt.Network == "" {
		return errors.New("cloud workers require a named ChainSync network")
	}
	options := managedOptions
	options.Logger = logging.GetLoggerForComponent("managed.router")
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	return managed.RunCloud(ctx, opt, options, func(ctx context.Context, router *managed.Router) (func() error, error) {
		pipe := pipeline.New()
		pipe.AddInput(input)
		pipe.AddOutput(router)
		if err := pipe.StartContext(ctx); err != nil {
			return nil, err
		}
		go func() {
			for range pipe.ErrorChan() {
				options.Logger.Warn("source diagnostic", "action", "source_error")
			}
		}()
		go func() {
			select {
			case <-ctx.Done():
			case <-pipe.Failed():
				cancel(pipe.Failure())
			}
		}()
		return pipe.Stop, nil
	})
}
