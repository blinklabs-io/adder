// Copyright 2026 Blink Labs Software
// SPDX-License-Identifier: Apache-2.0
package webhook

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"unicode/utf16"

	"github.com/blinklabs-io/adder/event"
	"github.com/stretchr/testify/require"
)

func TestTelegramTarget(t *testing.T) {
	const endpoint = "https://api.telegram.org/botfixture/sendMessage"
	target, chat, err := telegramTarget(endpoint + "?chat_id=%40alerts")
	require.NoError(t, err)
	require.Equal(t, endpoint, target)
	require.Equal(t, "@alerts", chat)
	for _, raw := range []string{endpoint, endpoint + "?chat_id=12&chat_id=34", endpoint + "?chat_id=12&allow_paid_broadcast=true", "https://example.com/botfixture/sendMessage?chat_id=10", "https://api.telegram.org/botfixture/getUpdates?chat_id=10"} {
		_, _, err = telegramTarget(raw)
		require.Error(t, err)
		require.NotContains(t, err.Error(), "fixture")
	}
}

func TestTelegramMessageLimit(t *testing.T) {
	data, err := telegramBody([]byte(`{"text":"`+strings.Repeat("🔥", 3000)+`"}`), "42")
	require.NoError(t, err)
	var body map[string]string
	require.NoError(t, json.Unmarshal(data, &body))
	require.Equal(t, "42", body["chat_id"])
	require.LessOrEqual(t, len(utf16.Encode([]rune(body["text"]))), 4096)
	require.True(t, strings.HasSuffix(body["text"], "…"))
	require.NotContains(t, body["text"], "�")
}

func TestTelegramRequiresProviderConfirmation(t *testing.T) {
	for _, ok := range []bool{true, false} {
		sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": ok, "description": "private provider detail"})
		}))
		t.Cleanup(sink.Close)
		output := New(WithFormat("telegram"), WithUrl(sink.URL+"/botfixture/sendMessage?chat_id=42", false))
		err := output.SendWebhook(&event.Event{Type: event.TypeRollback, Payload: event.RollbackEvent{SlotNumber: 12}})
		if ok {
			require.NoError(t, err)
		} else {
			require.ErrorContains(t, err, "confirmation")
			require.NotContains(t, err.Error(), "fixture")
			require.NotContains(t, err.Error(), "private")
		}
	}
}

func TestTelegramExactLimit(t *testing.T) {
	text := strings.Repeat("🔥", 2048)
	data, err := telegramBody([]byte(`{"text":"`+text+`"}`), "42")
	require.NoError(t, err)
	var result struct{ Text string }
	require.NoError(t, json.Unmarshal(data, &result))
	require.Equal(t, text, result.Text)
}

func TestTelegramStandaloneRetryAfter(t *testing.T) {
	sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"ok":false,"parameters":{"retry_after":120}}`))
	}))
	defer sink.Close()
	output := New(WithFormat("telegram"), WithUrl(sink.URL+"/botfixture/sendMessage?chat_id=42", false))
	for _, client := range []*http.Client{nil, sink.Client()} {
		output.SetHTTPClient(client)
		result := output.sendWebhook(t.Context(), &event.Event{Type: event.TypeRollback, Payload: event.RollbackEvent{SlotNumber: 12}})
		require.Error(t, result.err)
		require.Equal(t, "120", result.retryAfter)
	}
}

func TestTelegramRejectsUnsafeOptions(t *testing.T) {
	sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		t.Error("unsafe Telegram request reached server")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer sink.Close()
	endpoint := sink.URL + "/botfixture/sendMessage?chat_id=42"
	for _, output := range []*WebhookOutput{
		New(WithFormat("telegram"), WithUrl(endpoint, true)),
		New(WithFormat("telegram"), WithUrl(endpoint, false), WithBasicAuth("alice", "secret")),
	} {
		require.Error(t, output.StartContext(t.Context()))
		err := output.SendWebhook(&event.Event{Type: event.TypeRollback, Payload: event.RollbackEvent{SlotNumber: 12}})
		require.Error(t, err)
	}
}

func TestMarketNotificationThresholdUnits(t *testing.T) {
	_, fields := marketNotification(event.MarketAlert{Unit: "percent", Matches: []event.MarketThreshold{
		{Direction: "above", Threshold: "0.5"}, {Direction: "above", Threshold: "1"},
	}})
	require.Equal(t, "above 0.5%, above 1%", fields[1].Value)
}

func TestTelegramInjectedClientKeepsRedirectLocal(t *testing.T) {
	sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/botfixture/sendMessage" {
			t.Error("followed Telegram redirect")
			return
		}
		http.Redirect(w, r, "/elsewhere", http.StatusTemporaryRedirect)
	}))
	defer sink.Close()
	output := New(WithFormat("telegram"), WithUrl(sink.URL+"/botfixture/sendMessage?chat_id=42", false))
	client := sink.Client()
	output.SetHTTPClient(client)
	result := output.sendWebhook(t.Context(), &event.Event{Type: event.TypeRollback, Payload: event.RollbackEvent{SlotNumber: 12}})
	require.Error(t, result.err)
	require.Nil(t, client.CheckRedirect)
}
