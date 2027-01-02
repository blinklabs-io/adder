// Copyright 2026 Blink Labs Software
// SPDX-License-Identifier: Apache-2.0

package managed

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/blinklabs-io/adder/event"
	"github.com/blinklabs-io/adder/filter/cardano"
	"github.com/blinklabs-io/gouroboros/ledger"
	"github.com/blinklabs-io/gouroboros/ledger/common"
	"github.com/blinklabs-io/gouroboros/ledger/shelley"
	mockledger "github.com/blinklabs-io/ouroboros-mock/ledger"
	"github.com/stretchr/testify/require"
)

func TestWatchedTransferOneNotificationPerDestination(t *testing.T) {
	for _, overflow := range []bool{false, true} {
		name := "two_filters"
		if overflow {
			name = "recipient_after_label_limit"
		}
		t.Run(name, func(t *testing.T) { testTransfer(t, overflow) })
	}
}

func testTransfer(t *testing.T, overflow bool) {
	type receipt struct{ format, text string }
	posts := make(chan receipt, 8)
	sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Text   string
			Embeds []struct {
				Title, Description, URL string
				Fields                  []struct{ Name, Value string }
			}
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
			return
		}
		if r.Method != http.MethodPost || r.Header.Get("Authorization") != "" {
			t.Error("unexpected webhook request")
		}
		if r.URL.Path == "/discord" && len(body.Embeds) == 1 {
			body.Text = body.Embeds[0].Title + " " + body.Embeds[0].Description + " " + body.Embeds[0].URL
			for _, field := range body.Embeds[0].Fields {
				body.Text += " " + field.Value
			}
		} else if r.URL.Path != "/slack" || len(body.Embeds) != 0 || body.Text == "" {
			t.Error("unexpected webhook payload")
		}
		select {
		case posts <- receipt{r.URL.Path, body.Text}:
		default:
			t.Error("excess webhook deliveries")
		}
		if r.URL.Path == "/discord" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"local"}`))
		} else {
			_, _ = w.Write([]byte("ok"))
		}
	}))
	t.Cleanup(sink.Close)
	a, err := common.NewAddressFromParts(6, 0, make([]byte, 28), nil)
	require.NoError(t, err)
	z, err := common.NewAddressFromParts(6, 0, []byte(strings.Repeat("z", 28)), nil)
	require.NoError(t, err)
	c := localCustomer("alice")
	c.Filters = []Rule{
		{ID: "sender", Name: "First", EventType: event.TypeTransaction, Criteria: cardano.Criteria{Addresses: []string{a.String()}}, Destination: "all"},
		{ID: "recipient", Name: "Second", EventType: event.TypeTransaction, Criteria: cardano.Criteria{Addresses: []string{strings.ToUpper(z.String())}}, Destination: "all"},
	}
	if overflow {
		// The recipient is covered by the sixth match, beyond the five displayed names.
		for _, id := range []string{"a", "b", "c", "d"} {
			c.Filters = append([]Rule{{ID: id, EventType: event.TypeTransaction, Destination: "all"}}, c.Filters...)
		}
	}
	r, reports, stop := startTransferWorker(t, c, sink)
	output := func(address string, amount uint64) ledger.TransactionOutput {
		t.Helper()
		out, err := mockledger.NewTransactionOutputBuilder().WithAddress(address).WithLovelace(amount).Build()
		require.NoError(t, err)
		return out
	}
	in, err := shelley.NewShelleyTransactionInput(strings.Repeat("a", 64), 1)
	require.NoError(t, err)
	tx := event.TransactionEvent{Inputs: []ledger.TransactionInput{in}, ResolvedInputs: []ledger.TransactionOutput{output(a.String(), 10_000_000)}, Outputs: []ledger.TransactionOutput{output(a.String(), 7_800_000), output(z.String(), 2_000_000)}, Fee: 200_000}
	ctx := event.TransactionContext{NetworkMagic: 2, BlockNumber: 912, TransactionHash: strings.Repeat("b", 64)}
	evt := event.New(event.TypeTransaction, time.Now(), ctx, tx)
	expected, err := json.Marshal(evt)
	require.NoError(t, err)
	r.dispatch(evt)
	seen := map[string]int{}
	for range 2 {
		select {
		case post := <-posts:
			seen[post.format]++
			require.Contains(t, post.text, "Transfer between watched addresses")
			require.Contains(t, post.text, "2 tADA")
			require.Contains(t, post.text, "7.8 tADA went back to the sender")
			require.Equal(t, 1, strings.Count(post.text, "0.2 tADA"))
			require.NotContains(t, post.text, "Output 0")
			require.Contains(t, post.text, "Preview")
			require.Contains(t, post.text, "https://preview.cardanoscan.io/transaction/"+ctx.TransactionHash)
			if overflow {
				require.Contains(t, post.text, "First, +1 more")
			} else {
				require.Contains(t, post.text, "First, Second")
			}
		case <-time.After(6 * time.Second):
			t.Fatal("missing transfer notification")
		}
	}
	pending := map[string]bool{}
	for _, rule := range c.Filters {
		pending[rule.ID] = true
	}
	deadline := time.After(5 * time.Second)
	for len(pending) > 0 {
		select {
		case match := <-reports:
			require.Equal(t, c.ID, match.Account)
			require.True(t, pending[match.Rule], "unexpected or duplicate Local match %s", match.Rule)
			require.Equal(t, c.Revision, match.Revision)
			require.JSONEq(t, string(expected), string(match.Event))
			delete(pending, match.Rule)
		case <-deadline:
			t.Fatalf("missing Local matches: %v", pending)
		}
	}
	stop()
	require.Empty(t, reports)
	require.Equal(t, map[string]int{"/slack": 1, "/discord": 1}, seen)
	require.Empty(t, posts)
	require.EqualValues(t, len(c.Filters), r.Status().Counters.Matched)
	require.EqualValues(t, 2, r.Status().Counters.SubmittedToPlugin)
}

func startTransferWorker(t *testing.T, c Customer, sink *httptest.Server) (*Router, <-chan localMatch, func()) {
	t.Helper()
	const id = "0123456789abcdef0123456789abcdef"
	const base = "/worker/v1/" + id
	credentials := map[string]credential{}
	c.Destinations = nil
	for _, format := range []string{"slack", "discord"} {
		file := format + ".json"
		credentials[file] = credential{CustomerID: c.ID, Version: 1, Value: sink.URL + "/" + format}
		c.Destinations = append(c.Destinations, Destination{
			ID: format, Plugin: "webhook", Options: map[string]string{"format": format},
			Credentials: map[string]CredentialRef{"url": {File: file, Version: 1}},
			LimitGroup:  sink.Listener.Addr().String(), IntervalMS: 2000,
		})
	}
	reports := make(chan localMatch, len(c.Filters)+1)
	applied := make(chan bool, 1)
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/worker/v1/register":
			if r.Header.Get("X-Adder-Local-Tests") != "1" {
				t.Error("missing Local test capability")
			}
			w.Header().Set("X-Adder-Local-Matches", "1")
			_ = json.NewEncoder(w).Encode(cloudLeaseResponse{Network: "preview", ID: id, Token: "assigned", Generation: 1, LeaseMS: 20000})
		case base + "/configuration":
			if r.Header.Get("X-Adder-Filter-Names") != "1" {
				t.Error("worker did not request names")
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"network": "preview", "manifest": Manifest{Generation: 1, Customers: []CustomerRef{{ID: c.ID, Revision: c.Revision, File: "user.json"}}},
				"customers": map[string]Customer{"user.json": c}, "credentials": credentials,
			})
		case base + "/applied":
			var ack struct {
				Rejected   bool
				Generation uint64
			}
			err := json.NewDecoder(r.Body).Decode(&ack)
			select {
			case applied <- err == nil && !ack.Rejected && ack.Generation == 1:
			default:
				t.Error("duplicate acknowledgement")
			}
		case base + "/matches":
			var m localMatch
			if err := json.NewDecoder(r.Body).Decode(&m); err != nil {
				t.Error(err)
				return
			}
			select {
			case reports <- m:
			default:
				t.Error("extra Local report")
			}
		case base + "/heartbeat":
			_ = json.NewEncoder(w).Encode(cloudLeaseResponse{Generation: 1, LeaseMS: 20000})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(api.Close)
	ctx, cancel := context.WithCancel(t.Context())
	ready := make(chan *Router, 1)
	stopped := make(chan error, 1)
	go func() {
		stopped <- RunCloud(ctx, CloudOptions{APIOrigin: api.URL, Network: "preview", NetworkMagic: 2, EnrollmentToken: "synthetic-preview-enrollment-only"},
			Options{AllowLocalTargets: true, AllowedHosts: []string{"127.0.0.1"}},
			func(ctx context.Context, r *Router) (func() error, error) {
				if err := r.StartContext(ctx); err != nil {
					return nil, err
				}
				ready <- r
				return r.Stop, nil
			})
	}()
	stop := sync.OnceFunc(func() {
		cancel()
		select {
		case err := <-stopped:
			require.NoError(t, err)
		case <-time.After(3 * time.Second):
			t.Error("worker did not stop")
		}
	})
	t.Cleanup(stop)
	select {
	case ok := <-applied:
		require.True(t, ok, "Preview rejected the Slack and Discord assignment")
	case <-time.After(5 * time.Second):
		t.Fatal("no assignment acknowledgement")
	}
	return <-ready, reports, stop
}
