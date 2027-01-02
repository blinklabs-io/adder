// Copyright 2026 Blink Labs Software
// SPDX-License-Identifier: Apache-2.0

package chainsync

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
)

func fetchInputJSON(ctx context.Context, client *http.Client, endpoint string, result any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return err
	}
	// #nosec G704 -- only operator configuration and a ledger transaction hash form this URL.
	res, err := client.Do(req)
	if err != nil {
		// url.Error includes the configured endpoint, which can contain private paths.
		var requestErr *url.Error
		if errors.As(err, &requestErr) {
			err = requestErr.Err
		}
		return fmt.Errorf("transaction input lookup failed: %w", err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("input lookup HTTP %d", res.StatusCode)
	}
	const limit = 4 << 20
	data, err := io.ReadAll(io.LimitReader(res.Body, limit+1))
	if err != nil {
		return fmt.Errorf("read input response: %w", err)
	}
	if len(data) > limit {
		return errors.New("invalid input response size")
	}
	if err := json.Unmarshal(data, result); err != nil {
		return fmt.Errorf("decode input response: %w", err)
	}
	return nil
}
