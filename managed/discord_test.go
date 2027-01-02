// Copyright 2026 Blink Labs Software
// SPDX-License-Identifier: Apache-2.0

package managed

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/blinklabs-io/adder/event"
	"github.com/blinklabs-io/adder/filter/cardano"
	"github.com/blinklabs-io/adder/output/webhook"
	"github.com/blinklabs-io/gouroboros/ledger"
	"github.com/blinklabs-io/gouroboros/ledger/shelley"
	mockledger "github.com/blinklabs-io/ouroboros-mock/ledger"
	"github.com/stretchr/testify/require"
)

func TestManagedDiscordTransaction(t *testing.T) {
	b := newAcceptanceBundle(t)
	got := make(chan []byte, 2)
	sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil || r.Method != http.MethodPost || r.Header.Get("Content-Type") != "application/json" || r.URL.Query().Get("wait") != "true" {
			t.Error("expected a Discord JSON POST with wait=true")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		got <- body
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"local-receipt"}`))
	}))
	defer sink.Close()
	const address = "addr_test1qz2fxv2umyhttkxyxp8x0dlpdt3k6cwng5pxj3jhsydzer3jcu5d8ps7zex2k2xt3uqxgjqnnj83ws8lhrn648jjxtwq2ytjqp"
	c := localCustomer("alice")
	d := b.webhook(t, c.ID, "notifications", sink.URL+"/discord?wait=true", 1)
	d.Options["format"] = "discord"
	d.IntervalMS = 2000
	c.Filters = []Rule{
		{ID: "wallet", Name: "Preview replay", EventType: event.TypeTransaction, Criteria: cardano.Criteria{Addresses: []string{address}}, Destination: "all"},
		{ID: "other", Name: "No match", EventType: event.TypeBlock, Destination: "all"},
	}
	c.Destinations = []Destination{d}
	b.publish(t, 1, c)
	r := b.start(t, nil)
	out := func(amount uint64) ledger.TransactionOutput {
		t.Helper()
		o, err := mockledger.NewTransactionOutputBuilder().WithAddress(address).WithLovelace(amount).Build()
		require.NoError(t, err)
		return o
	}
	input, err := shelley.NewShelleyTransactionInput(strings.Repeat("b", 64), 1)
	require.NoError(t, err)
	hash := strings.Repeat("a", 64)
	ctx := event.TransactionContext{TransactionHash: hash, NetworkMagic: 2, BlockNumber: 912, SlotNumber: 5162}
	tx := event.TransactionEvent{Fee: 200000, Inputs: []ledger.TransactionInput{input}, ResolvedInputs: []ledger.TransactionOutput{out(10000000)}, Outputs: []ledger.TransactionOutput{out(2000000), out(7800000)}}
	r.dispatch(event.Event{Type: event.TypeTransaction, Context: ctx, Payload: tx})
	select {
	case raw := <-got:
		var msg struct {
			Embeds []struct {
				URL, Description string
				Fields           []webhook.DiscordMessageEmbedField
			}
		}
		require.NoError(t, json.Unmarshal(raw, &msg))
		require.Len(t, msg.Embeds, 1)
		embed := msg.Embeds[0]
		fields := map[string]string{}
		for _, field := range embed.Fields {
			fields[field.Name] = field.Value
		}
		require.Equal(t, hash, fields["Transaction Hash"])
		require.Equal(t, "912", fields["Block Number"])
		require.Equal(t, "1", fields["Inputs"])
		require.Equal(t, "2", fields["Outputs"])
		require.Equal(t, "0.2 tADA", fields["Fee"])
		require.Equal(t, "Preview", fields["Network"])
		require.Contains(t, fields["Filter"], "Preview replay")
		require.NotContains(t, string(raw), "No match")
		require.Contains(t, embed.Description, "Self-transfer · net −0.2 tADA")
		require.Contains(t, embed.Description, "2 tADA")
		require.Contains(t, embed.URL, "preview.cardanoscan.io/transaction/"+hash)
	case <-time.After(5 * time.Second):
		t.Fatal("no Discord POST received")
	}
}

func TestManagedChainMessages(t *testing.T) {
	hash := strings.Repeat("a", 64)
	for _, tc := range []struct {
		name                       string
		evt                        event.Event
		title, field, value, slack string
	}{
		{"block", event.Event{Type: event.TypeBlock, Context: event.BlockContext{NetworkMagic: 2, BlockNumber: 913, SlotNumber: 5163}, Payload: event.BlockEvent{BlockHash: hash, TransactionCount: 3}}, "New Cardano Block", "Block Number", "913", "Transactions: 3"},
		{"transaction", event.Event{Type: event.TypeTransaction, Context: event.TransactionContext{NetworkMagic: 2, TransactionHash: hash, BlockNumber: 912}, Payload: event.TransactionEvent{Fee: 200000}}, "New Cardano Transaction", "Fee", "0.2 tADA", "0.2 tADA"},
		{"governance", event.Event{Type: event.TypeGovernance, Context: event.GovernanceContext{NetworkMagic: 2, TransactionHash: hash, BlockNumber: 914}, Payload: event.GovernanceEvent{VotingProcedures: []event.VotingProcedureData{{}}}}, "Cardano Governance Event", "Votes", "1", "votes: 1"},
		{"rollback", event.Event{Type: event.TypeRollback, Payload: event.RollbackEvent{BlockHash: hash, SlotNumber: 5161}}, "Cardano Rollback", "Slot Number", "5161", "rollback to slot 5161"},
		{"origin", event.Event{Type: event.TypeRollback, Payload: event.RollbackEvent{}}, "Cardano Rollback", "Slot Number", "0", "rollback to slot 0"},
	} {
		for _, format := range []string{"discord", "slack", "telegram", "adder"} {
			t.Run(tc.name+"/"+format, func(t *testing.T) {
				b := newAcceptanceBundle(t)
				got := make(chan []byte, 2)
				sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					raw, err := io.ReadAll(r.Body)
					if err != nil || r.Method != "POST" || r.Header.Get("Content-Type") != "application/json" {
						t.Error("expected a JSON POST")
						w.WriteHeader(400)
						return
					}
					if format == "telegram" {
						var message struct {
							Chat string `json:"chat_id"`
						}
						if json.Unmarshal(raw, &message) != nil || message.Chat != "-321" || r.URL.Path != "/botfixture/sendMessage" || r.URL.RawQuery != "" {
							t.Error("wrong Telegram request")
						}
					}
					got <- raw
					if format == "telegram" {
						_, _ = w.Write([]byte(`{"ok":true}`))
						return
					}
					_, _ = w.Write([]byte("ok"))
				}))
				defer sink.Close()
				c := localCustomer("alice")
				target := sink.URL
				if format == "telegram" {
					target += "/botfixture/sendMessage?chat_id=-321"
				}
				d := b.webhook(t, c.ID, "channel", target, 1)
				d.Options["format"] = format
				d.IntervalMS = 2000
				c.Filters = []Rule{{ID: "test", EventType: tc.evt.Type, Destination: "all"}}
				c.Destinations = []Destination{d}
				b.publish(t, 1, c)
				router := b.start(t, nil)
				router.dispatch(tc.evt)
				select {
				case raw := <-got:
					switch format {
					case "discord":
						var msg webhook.DiscordWebhookEvent
						require.NoError(t, json.Unmarshal(raw, &msg))
						require.Len(t, msg.Embeds, 1)
						require.Equal(t, tc.title, msg.Embeds[0].Title)
						fields := map[string]string{}
						for _, f := range msg.Embeds[0].Fields {
							require.NotEmpty(t, strings.TrimSpace(f.Value), "empty Discord field %s", f.Name)
							fields[f.Name] = f.Value
						}
						require.Equal(t, tc.value, fields[tc.field])
					case "slack", "telegram":
						var msg struct{ Text string }
						require.NoError(t, json.Unmarshal(raw, &msg))
						require.Contains(t, msg.Text, tc.slack)
						require.NotContains(t, msg.Text, ", )")
						if tc.name == "origin" {
							require.NotContains(t, msg.Text, "Hash:")
						}
					case "adder":
						expected, err := json.Marshal(tc.evt)
						require.NoError(t, err)
						require.JSONEq(t, string(expected), string(raw))
					}
				case <-time.After(5 * time.Second):
					t.Fatal("missing webhook POST")
				}
			})
		}
	}
}
