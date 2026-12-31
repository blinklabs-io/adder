// Copyright 2026 Blink Labs Software
// SPDX-License-Identifier: Apache-2.0

//go:build localintegration && !windows

package integration

import (
	"bytes"
	"fmt"
	"strings"
	"syscall"
	"testing"

	"github.com/blinklabs-io/gouroboros/ledger"
	"github.com/stretchr/testify/require"
	cardanopb "github.com/utxorpc/go-codegen/utxorpc/v1beta/cardano"
)

func TestNamedOutputDiagnostics(t *testing.T) {
	const config = `diagnostic_level: %s
outputs:
  - name: events
    plugin: log
    options: {format: json, level: debug}
`
	for _, level := range []string{"warn", "error"} {
		t.Run(level, func(t *testing.T) {
			f := &fixture{release: make(chan struct{})}
			p := launchAdder(t, f, settings{yaml: fmt.Sprintf(config, level)},
				"--input-utxorpc-intersect-point", "100."+strings.Repeat("01", 32))
			p.healthy(t)
			close(f.release)
			want := []string{"input.block", "input.transaction", "input.governance", "input.rollback"}
			p.waitOutput(t, "stdout.log", len(want))
			p.signalAndWait(t, syscall.SIGTERM)
			checkJSON(t, p.read(t, "stdout.log"), want)
			diagnostics := p.read(t, "stderr.log")
			if level == "warn" {
				require.Contains(t, diagnostics, "intersect-point is set, overriding intersect-tip to false")
				require.NotContains(t, diagnostics, "started utxorpc input")
			} else {
				require.Empty(t, diagnostics)
			}
		})
	}
}

var walletAddresses = []string{
	"addr_test1qz2fxv2umyhttkxyxp8x0dlpdt3k6cwng5pxj3jhsydzer3jcu5d8ps7zex2k2xt3uqxgjqnnj83ws8lhrn648jjxtwq2ytjqp",
	"addr_test1wq5yehcpw4e3r32rltrww40e6ezdckr9v9l0ehptsxeynlg630pts",
}

func walletFixture(t *testing.T) *fixture {
	t.Helper()
	f := &fixture{release: make(chan struct{})}
	for i, address := range walletAddresses {
		decoded, err := ledger.NewAddress(address)
		require.NoError(t, err)
		raw, err := decoded.Bytes()
		require.NoError(t, err)
		f.transactions = append(f.transactions, &cardanopb.Tx{
			Hash:    bytes.Repeat([]byte{byte(i + 1)}, 32),
			Outputs: []*cardanopb.TxOutput{{Address: raw, Coin: &cardanopb.BigInt{BigInt: &cardanopb.BigInt_Int{Int: 2000000}}}},
		})
	}
	return f
}

func TestNamedOutputIntegration(t *testing.T) {
	f := walletFixture(t)
	var config strings.Builder
	config.WriteString("outputs:\n")
	for i, address := range walletAddresses {
		fmt.Fprintf(&config, `  - name: wallet-%d
    plugin: log
    options: {path: wallet-%d.log}
    filters:
      - type: input.transaction
        addresses: [%s]
`, i, i, address)
	}
	p := launchAdder(t, f, settings{yaml: config.String()})
	p.healthy(t)
	close(f.release)
	for i := range 2 {
		p.waitOutput(t, fmt.Sprintf("wallet-%d.log", i), 1)
	}
	p.stop(t, syscall.SIGTERM)
	require.Equal(t, int32(1), f.attempts.Load())
	for i := range 2 {
		got := p.read(t, fmt.Sprintf("wallet-%d.log", i))
		require.Equal(t, 1, strings.Count(got, "\n"))
		require.Contains(t, got, "tx="+strings.Repeat(fmt.Sprintf("%02x", i+1), 32))
	}
}
