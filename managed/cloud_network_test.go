// Copyright 2026 Blink Labs Software
// SPDX-License-Identifier: Apache-2.0

package managed

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestCloudNetworkBinding(t *testing.T) {
	for network, magic := range map[string]uint32{"preview": 2, "mainnet": 764824073} {
		req, err := (CloudOptions{Network: network}).registration()
		require.NoError(t, err)
		require.Equal(t, network, req.Network)
		require.Equal(t, magic, req.Magic)
	}
	for _, opt := range []CloudOptions{{Network: "preview", NetworkMagic: 764824073}, {Network: "mainnet", NetworkMagic: 2}, {NetworkMagic: 2}, {Network: "bogus"}} {
		_, err := opt.registration()
		require.Error(t, err)
	}
}

func TestCloudRejectsWrongNetworkBeforeStart(t *testing.T) {
	for _, test := range []struct{ name, registration, bundle string }{
		{"missing confirmation", "", "preview"}, {"wrong registration", "mainnet", "preview"}, {"wrong bundle", "preview", "mainnet"}, {"missing bundle network", "preview", ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/worker/v1/register" {
					var req cloudRegistration
					if json.NewDecoder(r.Body).Decode(&req) != nil || req.Network != "preview" || req.Magic != 2 {
						t.Error("wrong enrollment request")
					}
					_ = json.NewEncoder(w).Encode(cloudLeaseResponse{ID: strings.Repeat("a", 32), Token: "assigned", Generation: 1, LeaseMS: 20000, Network: test.registration})
					return
				}
				_ = json.NewEncoder(w).Encode(cloudConfiguration{Network: test.bundle, Manifest: Manifest{Generation: 1}})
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
