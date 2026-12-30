// Copyright 2026 Blink Labs Software
// SPDX-License-Identifier: Apache-2.0

package pipeline

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"

	"github.com/blinklabs-io/adder/event"
	"github.com/blinklabs-io/adder/output/embedded"
	logout "github.com/blinklabs-io/adder/output/log"
	"github.com/blinklabs-io/adder/plugin"
	"github.com/stretchr/testify/require"
)

type confirmingSource struct {
	plugin.Base
	handle plugin.DeliveryHandler
	starts int
}

func (*confirmingSource) Role() plugin.PluginType                       { return plugin.PluginTypeInput }
func (s *confirmingSource) SetDeliveryHandler(h plugin.DeliveryHandler) { s.handle = h }
func (s *confirmingSource) StartContext(ctx context.Context) error {
	s.starts++
	return s.StartRun(ctx, plugin.BaseConfig{}, func(context.Context) error { return nil }, plugin.ShutdownHooks{})
}
func (s *confirmingSource) Stop() error { return s.Shutdown(plugin.ShutdownHooks{}) }

func TestRequiredHandlers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		in := &confirmingSource{}
		p := New()
		p.AddInput(in)
		gate := make(chan struct{})
		failure := errors.New("sink rejected event")
		calls := 0
		p.AddFilteredOutput(embedded.New(embedded.WithCallbackFunc(func(event.Event) error { calls++; return nil })), selectedTx{1})
		p.AddFilteredOutput(embedded.New(embedded.WithContextCallbackFunc(func(ctx context.Context, e event.Event) error {
			<-gate
			return failure
		})), selectedTx{1})
		require.NoError(t, p.Start())
		defer func() { require.NoError(t, p.Stop()) }()
		require.NoError(t, in.handle(t.Context(), event.Event{Type: event.TypeTransaction, Payload: 2}))
		require.Zero(t, calls)
		result := make(chan error, 1)
		go func() { result <- in.handle(t.Context(), event.Event{Type: event.TypeTransaction, Payload: 1}) }()
		synctest.Wait()
		require.Equal(t, 1, calls)
		require.Empty(t, result)
		close(gate)
		require.ErrorIs(t, <-result, failure)
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		require.ErrorIs(t, in.handle(ctx, event.Event{}), context.Canceled)
	})
}

func TestRejectUnconfirmedOutputsBeforeStartup(t *testing.T) {
	for name, out := range map[string]plugin.ManagedPlugin{
		"ordinary channel":  newCollectOutput(1),
		"no callback":       embedded.New(),
		"forwarding":        embedded.New(embedded.WithOutputChan(make(chan event.Event))),
		"suppressed writes": logout.New(logout.WithLevel(slog.LevelError)),
	} {
		t.Run(name, func(t *testing.T) {
			p := New()
			in := &confirmingSource{}
			p.AddInput(in)
			p.AddOutput(out)
			require.ErrorContains(t, p.Start(), "output[0]")
			require.Zero(t, in.starts)
		})
	}
}

func TestConfirmLogResultAcrossRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "events")
	in := &confirmingSource{}
	p := New()
	p.AddInput(in)
	p.AddOutput(logout.New(logout.WithFilePath(path), logout.WithFormat(logout.FormatJSON)))
	for range 2 {
		require.NoError(t, p.Start())
		require.Error(t, in.handle(t.Context(), event.Event{Payload: make(chan bool)}))
		require.NoError(t, in.handle(t.Context(), event.Event{Type: "ok"}))
		require.NoError(t, p.Stop())
	}
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Len(t, bytes.Split(bytes.TrimSpace(data), []byte("\n")), 2)
}

func TestNilRuleCannotConfirmMiss(t *testing.T) {
	p := New()
	in := &confirmingSource{}
	p.AddInput(in)
	p.AddFilteredOutput(logout.New(), nil)
	err := p.Start()
	if err == nil {
		require.NoError(t, p.Stop())
	}
	require.ErrorContains(t, err, "matcher")
	require.Zero(t, in.starts)
}
