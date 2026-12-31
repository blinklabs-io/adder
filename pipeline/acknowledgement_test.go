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
	"sync"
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
			if e.Payload != 1 {
				return errors.New("handler received an unmatched event")
			}
			<-gate
			return failure
		})), selectedTx{1})
		require.NoError(t, p.Start())
		defer func() { require.NoError(t, p.Stop()) }()
		release := sync.OnceFunc(func() { close(gate) })
		defer release()
		require.NoError(t, in.handle(t.Context(), event.Event{Type: event.TypeTransaction, Payload: 2}))
		require.Zero(t, calls)
		result := make(chan error, 1)
		go func() { result <- in.handle(t.Context(), event.Event{Type: event.TypeTransaction, Payload: 1}) }()
		synctest.Wait()
		require.Equal(t, 1, calls)
		require.Empty(t, result)
		release()
		require.ErrorIs(t, <-result, failure)
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		require.ErrorIs(t, in.handle(ctx, event.Event{}), context.Canceled)
	})
}

type cancelOnMatch struct{ cancel context.CancelFunc }

func (m cancelOnMatch) Match(event.Event) bool {
	m.cancel()
	return true
}

func TestRequiredCancellationDuringMatch(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	in := &confirmingSource{}
	p := New()
	p.AddInput(in)
	calls := 0
	p.AddFilteredOutput(embedded.New(embedded.WithCallbackFunc(func(event.Event) error {
		calls++
		return nil
	})), cancelOnMatch{cancel})
	require.NoError(t, p.Start())
	defer func() { require.NoError(t, p.Stop()) }()

	err := in.handle(ctx, event.Event{Type: event.TypeTransaction})
	require.ErrorIs(t, err, context.Canceled)
	require.Zero(t, calls)
}

func TestRequiredIndependentRules(t *testing.T) {
	in := &confirmingSource{}
	p := New()
	p.AddInput(in)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var calls []string
	p.AddFilteredOutput(embedded.New(embedded.WithCallbackFunc(func(e event.Event) error {
		require.Equal(t, 1, e.Payload)
		calls = append(calls, "first")
		return nil
	})), selectedTx{1})
	p.AddFilteredOutput(embedded.New(embedded.WithContextCallbackFunc(func(callCtx context.Context, e event.Event) error {
		require.Equal(t, 2, e.Payload)
		calls = append(calls, "second")
		cancel()
		require.ErrorIs(t, callCtx.Err(), context.Canceled)
		return nil
	})), selectedTx{2})
	require.NoError(t, p.Start())
	defer func() { require.NoError(t, p.Stop()) }()

	require.NoError(t, in.handle(ctx, event.Event{Type: event.TypeTransaction, Payload: 1}))
	require.Equal(t, []string{"first"}, calls)
	err := in.handle(ctx, event.Event{Type: event.TypeTransaction, Payload: 2})
	require.Equal(t, []string{"first", "second"}, calls)
	require.ErrorIs(t, err, context.Canceled)
}

func TestRequiredTopology(t *testing.T) {
	for name, configure := range map[string]func(*Pipeline){
		"no outputs": func(*Pipeline) {},
		"shared filter": func(p *Pipeline) {
			p.AddFilter(newPassFilter())
			p.AddOutput(logout.New())
		},
		"mixed sources": func(p *Pipeline) {
			p.AddInput(&fakeInput{})
			p.AddOutput(logout.New())
		},
	} {
		t.Run(name, func(t *testing.T) {
			in := &confirmingSource{}
			p := New()
			p.AddInput(in)
			configure(p)
			err := p.Start()
			if err == nil {
				require.NoError(t, p.Stop())
			}
			require.ErrorContains(t, err, "acknowledgement requires")
			require.Zero(t, in.starts)
		})
	}
}

type nilConfirmingOutput struct{ *collectOutput }

func (*nilConfirmingOutput) DeliveryHandler() (plugin.DeliveryHandler, error) { return nil, nil }

func TestRejectUnconfirmedOutputsBeforeStartup(t *testing.T) {
	for name, out := range map[string]plugin.ManagedPlugin{
		"ordinary channel":  newCollectOutput(1),
		"nil handler":       &nilConfirmingOutput{newCollectOutput(1)},
		"no callback":       embedded.New(),
		"forwarding":        embedded.New(embedded.WithOutputChan(make(chan event.Event))),
		"suppressed writes": logout.New(logout.WithLevel(slog.LevelError)),
	} {
		t.Run(name, func(t *testing.T) {
			p := New()
			in := &confirmingSource{}
			p.AddInput(in)
			p.AddOutput(out)
			err := p.Start()
			if err == nil {
				require.NoError(t, p.Stop())
			}
			require.ErrorContains(t, err, "output[0]")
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
	for _, kind := range []string{"first", "second"} {
		require.NoError(t, p.Start())
		require.Error(t, in.handle(t.Context(), event.Event{Payload: make(chan bool)}))
		require.NoError(t, in.handle(t.Context(), event.Event{Type: kind}))
		require.NoError(t, p.Stop())
	}
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	lines := bytes.Split(bytes.TrimSpace(data), []byte("\n"))
	require.Len(t, lines, 2)
	require.JSONEq(t, `{"timestamp":"0001-01-01T00:00:00Z","type":"first","payload":null}`, string(lines[0]))
	require.JSONEq(t, `{"timestamp":"0001-01-01T00:00:00Z","type":"second","payload":null}`, string(lines[1]))
}

func TestConfirmLogWriteFailure(t *testing.T) {
	for _, format := range []string{logout.FormatJSON, logout.FormatText} {
		t.Run(format, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "events")
			require.NoError(t, os.WriteFile(path, nil, 0o600))
			sink := logout.New(logout.WithFormat(format))
			sink.SetFileOpener(func() (*os.File, error) { return os.Open(path) })
			in := &confirmingSource{}
			p := New()
			p.AddInput(in)
			p.AddOutput(sink)
			require.NoError(t, p.Start())
			defer func() { require.NoError(t, p.Stop()) }()

			err := in.handle(t.Context(), event.Event{Type: "ok"})
			var writeErr *os.PathError
			require.ErrorAs(t, err, &writeErr)
			require.Equal(t, "write", writeErr.Op)
		})
	}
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
