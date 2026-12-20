// Copyright 2026 Blink Labs Software
// SPDX-License-Identifier: Apache-2.0

package webhook

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"strconv"
	"strings"
	"unicode/utf16"

	"github.com/blinklabs-io/adder/event"
	"github.com/blinklabs-io/adder/internal/slackfmt"
	"github.com/blinklabs-io/adder/internal/txfmt"
)

func validateTelegramOptions(skipVerify bool, username, password string) error {
	if skipVerify {
		return errors.New("cannot disable TLS verification for Telegram")
	}
	if username != "" || password != "" {
		return errors.New("basic authentication is unavailable for Telegram")
	}
	return nil
}

// The bot token and chat ID come from the same credential. Keep Telegram
// options such as parse_mode and paid broadcasts out of customer input.
func telegramTarget(raw string) (string, string, error) {
	bad := errors.New("expected a Telegram sendMessage URL with one chat_id")
	u, err := url.Parse(raw)
	if err != nil || u.User != nil || u.Fragment != "" {
		return "", "", bad
	}
	local := u.Scheme == "http" && net.ParseIP(u.Hostname()).IsLoopback()
	if !local && (u.Scheme != "https" || !strings.EqualFold(u.Hostname(), "api.telegram.org") || (u.Port() != "" && u.Port() != "443")) {
		return "", "", bad
	}
	path, ok := strings.CutPrefix(u.Path, "/bot")
	token, end := strings.CutSuffix(path, "/sendMessage")
	args, err := url.ParseQuery(u.RawQuery)
	if !ok || !end || token == "" || strings.Contains(token, "/") || err != nil || len(args) != 1 || len(args["chat_id"]) != 1 || strings.TrimSpace(args.Get("chat_id")) == "" {
		return "", "", bad
	}
	u.RawQuery = ""
	return u.String(), args.Get("chat_id"), nil
}

func telegramText(e event.Event) (string, error) {
	if e.Type == event.TypeTransaction {
		ctx, ok := e.Context.(event.TransactionContext)
		tx, valid := e.Payload.(event.TransactionEvent)
		labels, addresses := e.MatchedFilters()
		if ok && valid && labels != "" {
			if details, err := txfmt.Summarize(ctx, tx, addresses); err == nil {
				title := "Transaction matched"
				if details.BetweenWatched {
					title = "Transfer between watched addresses"
				}
				movement := strings.NewReplacer("*", "", "\x60", "").Replace(details.Movement)
				if movement != "" {
					movement += "\n"
				}
				return fmt.Sprintf("%s · %s\nFilter · %s\n%sTransaction · %s\nBlock · %d   Fee · %s\n%s", title, details.Network, labels, movement, ctx.TransactionHash, ctx.BlockNumber, details.Fee, details.Explorer), nil
			}
		}
	}
	return slackfmt.Text(e)
}

func telegramBody(payload []byte, chat string) ([]byte, error) {
	var message struct {
		Chat string `json:"chat_id"`
		Text string `json:"text"`
	}
	if err := json.Unmarshal(payload, &message); err != nil || message.Text == "" {
		return nil, errors.New("empty Telegram message")
	}
	message.Chat = chat
	// Limit UTF-16 units without cutting a multi-byte character.
	units, cut := 0, 0
	for i, r := range message.Text {
		if units < 4096 {
			cut = i
		}
		units += utf16.RuneLen(r)
		if units > 4096 {
			message.Text = message.Text[:cut] + "…"
			break
		}
	}
	return json.Marshal(message)
}

// TelegramRetryAfter reads the Bot API delay when a 429 lacks Retry-After.
func TelegramRetryAfter(body io.Reader) string {
	var failure struct {
		Parameters struct {
			RetryAfter uint32 `json:"retry_after"`
		} `json:"parameters"`
	}
	if json.NewDecoder(io.LimitReader(body, 8192)).Decode(&failure) != nil || failure.Parameters.RetryAfter == 0 {
		return ""
	}
	return strconv.FormatUint(uint64(failure.Parameters.RetryAfter), 10)
}
