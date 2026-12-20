// Copyright 2025 Blink Labs Software
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package webhook

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/blinklabs-io/adder/event"
	"github.com/blinklabs-io/adder/internal/explorer"
	"github.com/blinklabs-io/adder/internal/logging"
	"github.com/blinklabs-io/adder/internal/slackfmt"
	"github.com/blinklabs-io/adder/internal/txfmt"
	"github.com/blinklabs-io/adder/internal/version"
	"github.com/blinklabs-io/adder/plugin"
	"github.com/blinklabs-io/adder/state"
)

const (
	// Default retry configuration
	defaultMaxRetries     = 3
	defaultInitialBackoff = 1 * time.Second
	defaultMaxBackoff     = 30 * time.Second
	defaultBackoffFactor  = 2.0
)

type WebhookOutput struct {
	plugin.Base
	format          string
	url             string
	username        string
	password        string
	skipVerify      bool
	maxRetries      int
	initialBackoff  time.Duration
	maxBackoff      time.Duration
	backoffFactor   float64
	metricsObserver plugin.DeliveryMetricsObserver
	httpClient      *http.Client
	processed       func()
	statePath       string
	maxPending      int
	queue           *state.SqliteStore
	queueID         string
	drainErr        error
}

func New(options ...WebhookOptionFunc) *WebhookOutput {
	w := &WebhookOutput{
		format:         "adder",
		url:            "http://localhost:3000",
		skipVerify:     false,
		maxRetries:     defaultMaxRetries,
		initialBackoff: defaultInitialBackoff,
		maxBackoff:     defaultMaxBackoff,
		backoffFactor:  defaultBackoffFactor,
		maxPending:     1024,
	}
	for _, option := range options {
		option(w)
	}
	return w
}

// Role identifies this plugin as a pipeline output.
func (w *WebhookOutput) Role() plugin.PluginType { return plugin.PluginTypeOutput }

// Start the webhook output
func (w *WebhookOutput) Start() error {
	return w.StartContext(context.Background())
}

// StartContext starts the plugin with ctx governing setup and run operations.
// Call Stop to wait for workers and release resources, including after cancellation.
func (w *WebhookOutput) StartContext(ctx context.Context) error {
	return w.StartRun(ctx,
		plugin.BaseConfig{HasInput: true, DrainOnStop: w.statePath != ""},
		w.start,
		plugin.ShutdownHooks{AfterWait: w.closeQueue},
	)
}

func (w *WebhookOutput) start(ctx context.Context) error {
	if w.format == "telegram" {
		if err := validateTelegramOptions(w.skipVerify, w.username, w.password); err != nil {
			return err
		}
		if _, _, err := telegramTarget(w.url); err != nil {
			return err
		}
	}
	logger := logging.GetLogger()
	logger.Info("starting webhook server")
	if w.statePath != "" {
		if err := w.openQueue(); err != nil {
			return err
		}
		if err := w.replay(ctx); err != nil {
			return fmt.Errorf("replay pending webhooks: %w", err)
		}
		w.Go(func() { w.runDurable(ctx) })
		return nil
	}
	doneChan, eventChan := w.Done(), w.Input()
	w.Go(func() {
		for {
			select {
			case <-ctx.Done():
				return
			case <-doneChan:
				return
			case evt, ok := <-eventChan:
				// Channel has been closed, which means we're shutting down
				if !ok {
					return
				}
				w.processEvent(ctx, doneChan, evt, logger)
			}
		}
	})
	return nil
}

func (w *WebhookOutput) processEvent(ctx context.Context, doneChan <-chan struct{}, evt event.Event, logger plugin.Logger) {
	if w.processed != nil {
		defer w.processed()
	}
	payload := evt.Payload
	if payload == nil {
		w.reportError(
			logger,
			fmt.Errorf(
				"received event with nil payload (type %q)",
				evt.Type,
			),
		)
		return
	}
	context := evt.Context
	switch evt.Type {
	case event.TypePriceThreshold, event.TypePriceSpread:
		if _, ok := payload.(event.MarketAlert); !ok {
			w.reportError(logger, unexpectedPayloadErr(evt.Type, payload))
			return
		}
	case event.TypeBlock:
		if context == nil {
			w.reportError(
				logger,
				fmt.Errorf(
					"received %q event with nil context",
					evt.Type,
				),
			)
			return
		}
		if _, ok := payload.(event.BlockEvent); !ok {
			w.reportError(
				logger,
				unexpectedPayloadErr(evt.Type, payload),
			)
			return
		}
		if _, ok := context.(event.BlockContext); !ok {
			w.reportError(
				logger,
				unexpectedContextErr(evt.Type, context),
			)
			return
		}
	case event.TypeRollback:
		if _, ok := payload.(event.RollbackEvent); !ok {
			w.reportError(
				logger,
				unexpectedPayloadErr(evt.Type, payload),
			)
			return
		}
	case event.TypeTransaction:
		if _, ok := payload.(event.TransactionEvent); !ok {
			w.reportError(
				logger,
				unexpectedPayloadErr(evt.Type, payload),
			)
			return
		}
		if _, ok := context.(event.TransactionContext); !ok {
			w.reportError(
				logger,
				unexpectedContextErr(evt.Type, context),
			)
			return
		}
	case event.TypeGovernance:
		if _, ok := payload.(event.GovernanceEvent); !ok {
			w.reportError(
				logger,
				unexpectedPayloadErr(evt.Type, payload),
			)
			return
		}
		if _, ok := context.(event.GovernanceContext); !ok {
			w.reportError(
				logger,
				unexpectedContextErr(evt.Type, context),
			)
			return
		}
	default:
		w.reportError(
			logger,
			fmt.Errorf("received unknown event type %q", evt.Type),
		)
		return
	}
	// Send webhook with retry logic and exponential backoff
	_ = w.sendWebhookWithRetry(ctx, doneChan, &evt)
}

// reportError surfaces an error on the plugin error channel without
// blocking. If no consumer is ready, the error is logged instead.
func (w *WebhookOutput) reportError(logger plugin.Logger, err error) {
	w.recordOutcome("terminal")
	logger.Error(err.Error())
	if !w.TrySendError(err) {
		logger.Warn("could not send error to error channel (full)")
	}
}

// unexpectedPayloadErr builds an error describing a payload whose dynamic
// type does not match the one expected for the given event type.
func unexpectedPayloadErr(eventType string, payload any) error {
	return fmt.Errorf(
		"unexpected payload type %T for event %q",
		payload,
		eventType,
	)
}

// unexpectedContextErr builds an error describing a context whose dynamic
// type does not match the one expected for the given event type.
func unexpectedContextErr(eventType string, context any) error {
	return fmt.Errorf(
		"unexpected context type %T for event %q",
		context,
		eventType,
	)
}

func basicAuth(username, password string) string {
	auth := username + ":" + password
	return "Basic " + base64.StdEncoding.EncodeToString([]byte(auth))
}

func formatWebhook(e *event.Event, format string) ([]byte, error) {
	var data []byte
	var err error
	switch format {
	case "slack", "telegram":
		if e.Type == event.TypePriceThreshold || e.Type == event.TypePriceSpread {
			alert, ok := e.Payload.(event.MarketAlert)
			if !ok {
				return nil, unexpectedPayloadErr(e.Type, e.Payload)
			}
			title, fields := marketNotification(alert)
			var text strings.Builder
			text.WriteString(title)
			for _, field := range fields {
				fmt.Fprintf(&text, "\n%s: %s", field.Name, field.Value)
			}
			return json.Marshal(map[string]string{"text": text.String()})
		}
		render := slackfmt.Text
		if format == "telegram" {
			render = telegramText
		}
		text, err := render(*e)
		if err != nil {
			return nil, err
		}
		return json.Marshal(map[string]string{"text": text})
	case "discord":
		var dwe DiscordWebhookEvent
		var dme DiscordMessageEmbed
		dmes := make([]*DiscordMessageEmbed, 0, 1)
		var dmefs []*DiscordMessageEmbedField
		switch e.Type {
		case event.TypeBlock:
			be, ok := e.Payload.(event.BlockEvent)
			if !ok {
				return nil, unexpectedPayloadErr(e.Type, e.Payload)
			}
			bc, ok := e.Context.(event.BlockContext)
			if !ok {
				return nil, unexpectedContextErr(e.Type, e.Context)
			}
			dme.Title = "New Cardano Block"
			dmefs = append(dmefs, &DiscordMessageEmbedField{
				Name:  "Block Number",
				Value: strconv.FormatUint(bc.BlockNumber, 10),
			})
			dmefs = append(dmefs, &DiscordMessageEmbedField{
				Name:  "Slot Number",
				Value: strconv.FormatUint(bc.SlotNumber, 10),
			})
			dmefs = append(dmefs, &DiscordMessageEmbedField{
				Name:  "Block Hash",
				Value: be.BlockHash,
			})
			if be.IssuerVkey != "" {
				dmefs = append(dmefs, &DiscordMessageEmbedField{
					Name:  "Issuer Vkey",
					Value: be.IssuerVkey,
				})
			}
			baseURL := getBaseURL(bc.NetworkMagic)
			dme.URL = fmt.Sprintf("%s/block/%s", baseURL, be.BlockHash)
		case event.TypeRollback:
			be, ok := e.Payload.(event.RollbackEvent)
			if !ok {
				return nil, unexpectedPayloadErr(e.Type, e.Payload)
			}
			dme.Title = "Cardano Rollback"
			dmefs = append(dmefs, &DiscordMessageEmbedField{
				Name:  "Slot Number",
				Value: strconv.FormatUint(be.SlotNumber, 10),
			})
			if be.BlockHash != "" {
				dmefs = append(dmefs, &DiscordMessageEmbedField{
					Name:  "Block Hash",
					Value: be.BlockHash,
				})
			}
		case event.TypeTransaction:
			te, ok := e.Payload.(event.TransactionEvent)
			if !ok {
				return nil, unexpectedPayloadErr(e.Type, e.Payload)
			}
			tc, ok := e.Context.(event.TransactionContext)
			if !ok {
				return nil, unexpectedContextErr(e.Type, e.Context)
			}
			if labels, watched := e.MatchedFilters(); labels != "" {
				details, err := txfmt.Summarize(tc, te, watched)
				if err == nil {
					return managedDiscordTransaction(tc, te, labels, details)
				}
				// Custom networks and synthetic IDs keep the original embed.
			}
			dme.Title = "New Cardano Transaction"
			dmefs = append(dmefs, &DiscordMessageEmbedField{
				Name:  "Block Number",
				Value: strconv.FormatUint(tc.BlockNumber, 10),
			})
			dmefs = append(dmefs, &DiscordMessageEmbedField{
				Name:  "Slot Number",
				Value: strconv.FormatUint(tc.SlotNumber, 10),
			})
			dmefs = append(dmefs, &DiscordMessageEmbedField{
				Name:  "Inputs",
				Value: strconv.Itoa(len(te.Inputs)),
			})
			dmefs = append(dmefs, &DiscordMessageEmbedField{
				Name:  "Outputs",
				Value: strconv.Itoa(len(te.Outputs)),
			})
			dmefs = append(dmefs, &DiscordMessageEmbedField{
				Name:  "Fee",
				Value: strconv.FormatUint(te.Fee, 10),
			})
			dmefs = append(dmefs, &DiscordMessageEmbedField{
				Name:  "Transaction Hash",
				Value: tc.TransactionHash,
			})
			baseURL := getBaseURL(tc.NetworkMagic)
			dme.URL = fmt.Sprintf("%s/tx/%s", baseURL, tc.TransactionHash)
		case event.TypeGovernance:
			ge, ok := e.Payload.(event.GovernanceEvent)
			if !ok {
				return nil, unexpectedPayloadErr(e.Type, e.Payload)
			}
			gc, ok := e.Context.(event.GovernanceContext)
			if !ok {
				return nil, unexpectedContextErr(e.Type, e.Context)
			}
			dme.Title = "Cardano Governance Event"
			dmefs = append(dmefs, &DiscordMessageEmbedField{
				Name:  "Block Number",
				Value: strconv.FormatUint(gc.BlockNumber, 10),
			})
			dmefs = append(dmefs, &DiscordMessageEmbedField{
				Name:  "Slot Number",
				Value: strconv.FormatUint(gc.SlotNumber, 10),
			})
			dmefs = append(dmefs, &DiscordMessageEmbedField{
				Name:  "Proposals",
				Value: strconv.Itoa(len(ge.ProposalProcedures)),
			})
			dmefs = append(dmefs, &DiscordMessageEmbedField{
				Name:  "Votes",
				Value: strconv.Itoa(len(ge.VotingProcedures)),
			})
			dmefs = append(dmefs, &DiscordMessageEmbedField{
				Name:  "Transaction Hash",
				Value: gc.TransactionHash,
			})
			baseURL := getBaseURL(gc.NetworkMagic)
			dme.URL = fmt.Sprintf("%s/tx/%s", baseURL, gc.TransactionHash)
		case event.TypePriceThreshold, event.TypePriceSpread:
			alert, ok := e.Payload.(event.MarketAlert)
			if !ok {
				return nil, unexpectedPayloadErr(e.Type, e.Payload)
			}
			dme.Title, dmefs = marketNotification(alert)
		default:
			dwe.Content = fmt.Sprintf("%v", e.Payload)
		}
		dme.Fields = dmefs
		dmes = append(dmes, &dme)
		dwe.Embeds = dmes

		data, err = json.Marshal(dwe)
		if err != nil {
			return nil, fmt.Errorf("failed to marshal webhook payload: %w", err)
		}
	default:
		data, err = json.Marshal(e)
		if err != nil {
			return nil, fmt.Errorf("failed to marshal webhook payload: %w", err)
		}
	}
	return data, nil
}

func managedDiscordTransaction(ctx event.TransactionContext, tx event.TransactionEvent, labels string, details txfmt.Summary) ([]byte, error) {
	type embed struct {
		DiscordMessageEmbed
		Description string `json:"description,omitempty"`
	}
	// Keep user-supplied labels within one literal code span.
	label := "\x60" + strings.ReplaceAll(labels, "\x60", "′") + "\x60"
	msg := embed{
		DiscordMessageEmbed: DiscordMessageEmbed{
			URL:   details.Explorer,
			Title: "New Cardano Transaction",
			Fields: []*DiscordMessageEmbedField{
				{Name: "Filter", Value: label},
				{Name: "Network", Value: details.Network},
			},
		},
		Description: strings.ReplaceAll(details.Movement, "*", "**"),
	}
	if details.BetweenWatched {
		msg.Title = "Transfer between watched addresses"
		msg.Description += "\nThe only cost was the **" + details.Fee + "** network fee."
	} else {
		msg.Fields = append(msg.Fields,
			&DiscordMessageEmbedField{Name: "Fee", Value: details.Fee},
			&DiscordMessageEmbedField{Name: "Inputs", Value: strconv.Itoa(len(tx.Inputs))},
			&DiscordMessageEmbedField{Name: "Outputs", Value: strconv.Itoa(len(tx.Outputs))},
			&DiscordMessageEmbedField{Name: "Block Number", Value: strconv.FormatUint(ctx.BlockNumber, 10)},
			&DiscordMessageEmbedField{Name: "Slot Number", Value: strconv.FormatUint(ctx.SlotNumber, 10)},
			&DiscordMessageEmbedField{Name: "Transaction Hash", Value: ctx.TransactionHash},
		)
	}
	return json.Marshal(map[string][]embed{"embeds": {msg}})
}

// FormatDiscord formats an event as a Discord message using the existing webhook layout.
func FormatDiscord(e *event.Event) ([]byte, error) {
	return formatWebhook(e, "discord")
}

type DiscordWebhookEvent struct {
	Content string                 `json:"content,omitempty"`
	Embeds  []*DiscordMessageEmbed `json:"embeds,omitempty"`
}

type DiscordMessageEmbed struct {
	URL    string                      `json:"url,omitempty"`
	Title  string                      `json:"title,omitempty"`
	Fields []*DiscordMessageEmbedField `json:"fields,omitempty"`
}

type DiscordMessageEmbedField struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

func getBaseURL(networkMagic uint32) string {
	return explorer.BaseURL(networkMagic)
}

func sanitizeURL(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return "invalid-url"
	}
	// Strip user info, path, raw query, and fragment to avoid credential/token leaks
	u.User = nil
	u.Path = ""
	u.RawPath = ""
	u.RawQuery = ""
	u.Fragment = ""
	return u.String()
}

// log returns the plugin logger, or the global logger if unset.
func (w *WebhookOutput) log() plugin.Logger {
	if logger := w.Logger(); logger != nil {
		return logger
	}
	return logging.GetLoggerForComponent("output.webhook")
}

func (w *WebhookOutput) SendWebhook(e *event.Event) error {
	result := w.sendWebhook(context.Background(), e)
	if result.err == nil {
		w.recordOutcome("success")
	} else {
		w.recordOutcome("terminal")
	}
	return result.err
}

// SetDeliveryMetrics connects this output to its owning pipeline's aggregate metrics.
// Call before Start or SendWebhook.
func (w *WebhookOutput) SetDeliveryMetrics(
	observer plugin.DeliveryMetricsObserver,
) {
	w.metricsObserver = observer
}

func (w *WebhookOutput) recordOutcome(outcome string) {
	if w.metricsObserver != nil {
		w.metricsObserver.RecordWebhookOutcome(outcome)
	}
}

type deliveryAttempt struct {
	err        error
	retryable  bool
	retryAfter string
}

var errRedirectDropsBody = errors.New("webhook redirect discarded POST body")

func (w *WebhookOutput) sendWebhook(
	ctx context.Context,
	e *event.Event,
) deliveryAttempt {
	data, err := formatWebhook(e, w.format)
	if err != nil {
		return deliveryAttempt{err: err}
	}
	return w.sendWebhookData(ctx, e.Type, data, "")
}

func (w *WebhookOutput) sendWebhookData(ctx context.Context, eventType string, data []byte, deliveryID string) deliveryAttempt {
	logger := w.log()
	logger.Info("sending event", "type", eventType, "url", sanitizeURL(w.url))
	parsedURL, err := url.Parse(w.url)
	if err != nil ||
		(parsedURL.Scheme != "http" && parsedURL.Scheme != "https") ||
		parsedURL.Host == "" {
		return deliveryAttempt{err: errors.New("invalid webhook URL")}
	}
	target := w.url
	if w.format == "telegram" {
		var chat string
		if err := validateTelegramOptions(w.skipVerify, w.username, w.password); err != nil {
			return deliveryAttempt{err: err}
		}
		target, chat, err = telegramTarget(target)
		if err != nil {
			return deliveryAttempt{err: err}
		}
		data, err = telegramBody(data, chat)
		if err != nil {
			return deliveryAttempt{err: err}
		}
	}
	// Setup request
	if w.httpClient == nil {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
	}
	req, err := http.NewRequestWithContext(
		ctx,
		http.MethodPost,
		target,
		bytes.NewReader(data),
	)
	if err != nil {
		return deliveryAttempt{err: err}
	}
	req.Header.Add("Content-Type", "application/json")
	if deliveryID != "" {
		req.Header.Set("X-Adder-Delivery-ID", deliveryID)
	}
	req.Header.Add(
		"User-Agent",
		"Adder/"+version.GetVersionString(),
	)

	// Setup authorization
	if w.username != "" && w.password != "" {
		req.Header.Add("Authorization", basicAuth(w.username, w.password))
	}
	// Setup custom transport to allow self-signed SSL
	// #nosec G402
	customTransport := &http.Transport{
		TLSClientConfig: &tls.Config{InsecureSkipVerify: w.skipVerify},
	}
	// Copy connection-pool tuning from the default transport when it is the
	// expected concrete type, rather than asserting unconditionally (which
	// would panic if DefaultTransport were replaced).
	if defaultTransport, ok := http.DefaultTransport.(*http.Transport); ok {
		customTransport.Proxy = defaultTransport.Proxy
		customTransport.DialContext = defaultTransport.DialContext
		customTransport.MaxIdleConns = defaultTransport.MaxIdleConns
		customTransport.IdleConnTimeout = defaultTransport.IdleConnTimeout
		customTransport.ExpectContinueTimeout = defaultTransport.ExpectContinueTimeout
		customTransport.TLSHandshakeTimeout = defaultTransport.TLSHandshakeTimeout
	}
	// Preserve the HTTP client's existing redirect behavior, including its
	// default limit of 10 redirects and POST-to-GET conversion for 301/302/303.
	client := &http.Client{Transport: customTransport}
	if w.statePath != "" {
		client.CheckRedirect = func(next *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return errors.New("webhook exceeded 10 redirects")
			}
			if next.Method != http.MethodPost || next.Body == nil {
				return errRedirectDropsBody
			}
			return nil
		}
	}
	defer customTransport.CloseIdleConnections()
	if w.httpClient != nil {
		client = w.httpClient
	}
	if w.format == "telegram" {
		// Keep the token and alert on the configured endpoint even with an injected client.
		if tr, ok := client.Transport.(*http.Transport); ok && tr.TLSClientConfig != nil && tr.TLSClientConfig.InsecureSkipVerify {
			return deliveryAttempt{err: errors.New("cannot disable TLS verification for Telegram")}
		}
		restricted := *client
		restricted.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
		client = &restricted
	}
	// Send payload
	// #nosec G704 -- Webhook URL is user-configured and intentionally allowed.
	started := time.Now()
	resp, err := client.Do(req)
	statusClass := "network"
	if resp != nil {
		statusClass = httpStatusClass(resp.StatusCode)
	}
	defer func() {
		elapsed := time.Since(started)
		if w.metricsObserver != nil {
			w.metricsObserver.RecordWebhookAttempt(statusClass, elapsed)
		}
	}()
	if err != nil {
		retry := !permanentTransportError(err) && !errors.Is(err, errRedirectDropsBody)
		if w.format == "telegram" {
			err = errors.New("failed to send Telegram request")
		}
		return deliveryAttempt{err: err, retryable: retry}
	}
	if resp == nil {
		return deliveryAttempt{
			err: fmt.Errorf(
				"failed to send payload to %s",
				sanitizeURL(w.url),
			),
			retryable: true,
		}
	}
	defer resp.Body.Close()

	// Telegram confirms delivery in the Bot API envelope. Never include the
	// provider's response or token-bearing path in an error.
	body := &io.LimitedReader{R: resp.Body, N: 1 << 20}
	retryAfter := resp.Header.Get("Retry-After")
	if w.format == "telegram" && resp.StatusCode == http.StatusTooManyRequests && retryAfter == "" {
		retryAfter = TelegramRetryAfter(body)
	}
	if w.format == "telegram" && resp.StatusCode >= 200 && resp.StatusCode < 300 {
		var result struct {
			OK bool `json:"ok"`
		}
		if err := json.NewDecoder(body).Decode(&result); err != nil || !result.OK {
			return deliveryAttempt{err: errors.New("missing Telegram sendMessage confirmation")}
		}
	}
	_, _ = io.Copy(io.Discard, body)
	responseSize := (1 << 20) - body.N

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		status := resp.StatusCode
		return deliveryAttempt{
			err: fmt.Errorf("server returned status: %d", status),
			retryable: status == http.StatusRequestTimeout ||
				status == http.StatusTooManyRequests ||
				status >= 500,
			retryAfter: retryAfter,
		}
	}

	logger.Info(
		"sent webhook",
		"url",
		sanitizeURL(w.url),
		"payload_size",
		len(data),
		"response_bytes_read",
		responseSize,
		"status",
		resp.StatusCode,
	)

	logger.Debug(
		"sent webhook diagnostics",
		"url",
		sanitizeURL(w.url),
		"payload_size",
		len(data),
		"response_bytes_read",
		responseSize,
		"status",
		resp.StatusCode,
	)
	return deliveryAttempt{}
}

func permanentTransportError(err error) bool {
	var authority x509.UnknownAuthorityError
	var certificate x509.CertificateInvalidError
	var hostname x509.HostnameError
	var roots x509.SystemRootsError
	var recordHeader tls.RecordHeaderError
	return errors.As(err, &authority) || errors.As(err, &certificate) ||
		errors.As(
			err,
			&hostname,
		) || errors.As(err, &roots) || errors.As(err, &recordHeader)
}

func retryAfterDelay(
	value string,
	now time.Time,
	bound time.Duration,
) (time.Duration, bool, bool) {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0, false, false
	}
	if seconds, err := strconv.ParseInt(value, 10, 64); err == nil &&
		seconds >= 0 {
		if seconds > int64(bound/time.Second) {
			return 0, true, true
		}
		return time.Duration(seconds) * time.Second, true, false
	} else if errors.Is(err, strconv.ErrRange) && strings.Trim(value, "0123456789") == "" {
		return 0, true, true
	}
	if date, err := http.ParseTime(value); err == nil {
		delay := date.Sub(now)
		if delay < 0 {
			return 0, false, false
		}
		return delay, true, delay > bound
	}
	return 0, false, false
}

// sendWebhookWithRetry wraps SendWebhook with retry logic and exponential backoff
func (w *WebhookOutput) sendWebhookWithRetry(
	ctx context.Context,
	doneChan <-chan struct{},
	e *event.Event,
) error {
	return w.sendWithRetry(ctx, doneChan, e.Type, func(ctx context.Context) deliveryAttempt {
		return w.sendWebhook(ctx, e)
	})
}

func (w *WebhookOutput) sendWithRetry(
	ctx context.Context,
	doneChan <-chan struct{},
	eventType string,
	send func(context.Context) deliveryAttempt,
) error {
	logger := w.log()
	backoff := w.initialBackoff

	logger.Debug(
		"starting webhook delivery with retry",
		"url",
		sanitizeURL(w.url),
		"max_retries",
		w.maxRetries,
	)

	for attempt := 0; attempt <= w.maxRetries; attempt++ {
		result := send(ctx)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if result.err == nil {
			w.recordOutcome("success")
			if attempt > 0 {
				logger.Info(
					"webhook delivery succeeded",
					"retries",
					attempt,
					"url",
					sanitizeURL(w.url),
					"event_type",
					eventType,
				)
			}
			return nil
		}
		terminalOutcome := !result.retryable
		delay := min(backoff, w.maxBackoff)
		if !terminalOutcome && attempt < w.maxRetries {
			if requested, valid, exceeds := retryAfterDelay(result.retryAfter, time.Now(), w.maxBackoff); exceeds {
				terminalOutcome = true
			} else if valid {
				delay = max(delay, requested)
			}
		}
		if terminalOutcome || attempt == w.maxRetries {
			outcome := "exhausted"
			if terminalOutcome {
				outcome = "terminal"
			}
			w.recordOutcome(outcome)
			logger.Error(
				"webhook delivery failed, giving up",
				"attempts",
				attempt+1,
				"url",
				sanitizeURL(w.url),
				"event_type",
				eventType,
				"error",
				result.err,
			)
			deliveryErr := fmt.Errorf(
				"webhook delivery to %s failed after %d attempts: %w",
				sanitizeURL(w.url),
				attempt+1,
				result.err,
			)
			if w.statePath == "" && !w.TrySendError(deliveryErr) {
				logger.Warn("could not send error to error channel (full)")
			}
			return deliveryErr
		}
		logger.Warn(
			"webhook delivery failed, retrying",
			"attempt",
			attempt+1,
			"max_retries",
			w.maxRetries,
			"delay",
			delay,
			"url",
			sanitizeURL(w.url),
			"event_type",
			eventType,
			"error",
			result.err,
		)
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-doneChan:
			timer.Stop()
			return context.Canceled
		case <-timer.C:
		}
		backoff = min(
			time.Duration(float64(backoff)*w.backoffFactor),
			w.maxBackoff,
		)
	}
	return nil
}

// Stop the webhook output
func (w *WebhookOutput) Stop() error {
	return w.Shutdown(plugin.ShutdownHooks{AfterWait: w.closeQueue})
}

var _ plugin.ManagedPlugin = (*WebhookOutput)(nil)

// SetHTTPClient supplies an instance-owned HTTP policy. Call before Start.
// The client must enforce request deadlines and any required destination and
// redirect restrictions, including response body reads. An injected transport
// may wait for a provider quota before starting its request deadline.
func (w *WebhookOutput) SetHTTPClient(client *http.Client) { w.httpClient = client }

// SetProcessingObserver observes completion of each supported event's processing.
// It does not acknowledge external delivery. Configure before Start; the callback
// must not block, mutate the plugin, or call Stop.
func (w *WebhookOutput) SetProcessingObserver(observer func()) { w.processed = observer }
