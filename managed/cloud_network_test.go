// Copyright 2026 Blink Labs Software
// SPDX-License-Identifier: Apache-2.0

package managed

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestCloudNetworkBinding(t *testing.T) {
	legacy, err := (CloudOptions{}).registration()
	require.NoError(t, err)
	require.Nil(t, legacy)

	for network, magic := range map[string]uint32{"preview": 2, "preprod": 1, "mainnet": 764824073} {
		req, err := (CloudOptions{Network: network}).registration()
		require.NoError(t, err)
		if req == nil {
			t.Fatalf("named network %q produced a bodyless registration", network)
		}
		require.Equal(t, network, req.Network)
		require.Equal(t, magic, req.Magic)
	}
	for _, opt := range []CloudOptions{{Network: "preview", NetworkMagic: 764824073}, {Network: "mainnet", NetworkMagic: 2}, {NetworkMagic: 2}, {Network: "bogus"}} {
		_, err := opt.registration()
		require.Error(t, err)
	}
}

func TestCloudRejectsWrongNetworkBeforeStart(t *testing.T) {
	for _, test := range []struct {
		name                 string
		registration, bundle any
	}{
		{"missing confirmation", nil, "preview"},
		{"wrong registration", "mainnet", "preview"},
		{"numeric registration", 2, "preview"},
		{"wrong bundle", "preview", "mainnet"},
		{"missing bundle network", "preview", nil},
		{"null bundle network", "preview", json.RawMessage("null")},
		{"object bundle network", "preview", struct{}{}},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/worker/v1/register" {
					if r.Header.Get("X-Adder-Shai") != "" {
						t.Error("advertised an unconfigured feed")
					}
					var req cloudRegistration
					if json.NewDecoder(r.Body).Decode(&req) != nil || req.Network != "preview" || req.Magic != 2 {
						t.Error("wrong enrollment request")
					}
					reply := map[string]any{"id": strings.Repeat("a", 32), "token": "assigned", "generation": 1, "lease_ms": 20000}
					if test.registration != nil {
						reply["network"] = test.registration
					}
					_ = json.NewEncoder(w).Encode(reply)
					return
				}
				reply := map[string]any{"manifest": Manifest{Generation: 1}}
				if test.bundle != nil {
					reply["network"] = test.bundle
				}
				_ = json.NewEncoder(w).Encode(reply)
			}))
			defer server.Close()
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			err := RunCloud(ctx, CloudOptions{Network: "preview", APIOrigin: server.URL, EnrollmentToken: strings.Repeat("x", 32)}, Options{}, func(context.Context, *Router) (func() error, error) {
				t.Fatal("started with unverified network")
				return nil, nil
			})
			require.ErrorContains(t, err, "network")
		})
	}
}

func TestCloudMalformedNetworkStopsRunningWorker(t *testing.T) {
	const id = "8acb0ed7a6a6788912345678ccab4291"
	var applied, renewed, malformed atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/worker/v1/register":
			_, _ = w.Write([]byte(`{"id":"` + id + `","token":"assigned","network":"preview","generation":1,"lease_ms":1000}`))
		case "/worker/v1/" + id + "/heartbeat":
			generation := uint64(1)
			if applied.Load() {
				renewed.Store(true)
				generation = 2
			}
			_ = json.NewEncoder(w).Encode(cloudLeaseResponse{Generation: generation, LeaseMS: 1000})
		case "/worker/v1/" + id + "/configuration":
			if renewed.Load() {
				malformed.Store(true)
				_, _ = w.Write([]byte(`{"network":2,"manifest":{"generation":2}}`))
				return
			}
			_, _ = w.Write([]byte(`{"network":"preview","manifest":{"generation":1}}`))
		case "/worker/v1/" + id + "/applied":
			var ack struct{ Generation uint64 }
			if json.NewDecoder(r.Body).Decode(&ack) != nil || ack.Generation != 1 {
				t.Error("unexpected acknowledgment")
			}
			applied.Store(true)
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	var stopped bool
	opt := CloudOptions{Network: "preview", APIOrigin: server.URL, EnrollmentToken: strings.Repeat("x", 32)}
	err := RunCloud(ctx, opt, Options{}, func(ctx context.Context, router *Router) (func() error, error) {
		if err := router.StartContext(ctx); err != nil {
			return nil, err
		}
		return func() error {
			stopped = true
			if ctx.Err() == nil {
				t.Error("worker still active during shutdown")
			}
			return router.Stop()
		}, nil
	})
	require.True(t, malformed.Load())
	require.ErrorIs(t, err, errCloudLeaseEnded)
	require.ErrorContains(t, err, "network")
	require.True(t, stopped)
}

func TestCloudAssignmentDecodeFailures(t *testing.T) {
	for _, test := range []struct {
		body     string
		terminal bool
	}{
		{`{"manifest":"bad","network":"preview"}`, false},
		{`{"network":"preview","unexpected":true}`, false},
		{`{"network":"pre`, false},
		{`{"manifest":"bad","network":2}`, true},
		{`{"manifest":"bad","network":"mainnet"}`, true},
		{`{"manifest":"bad"}`, true},
	} {
		err := decodeCloudAssignment([]byte(test.body), &cloudConfiguration{}, "preview")
		require.Error(t, err)
		if test.terminal {
			require.ErrorIs(t, err, errCloudLeaseEnded)
		} else {
			require.NotErrorIs(t, err, errCloudLeaseEnded)
		}
	}
}
