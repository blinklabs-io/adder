// Copyright 2026 Blink Labs Software
// SPDX-License-Identifier: Apache-2.0

package pipeline

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/blinklabs-io/adder/event"
	"github.com/blinklabs-io/adder/plugin"
)

// Channel-based filters and outputs cannot distinguish a slow delivery
// from a miss or confirm that the handler actually processed the event.
func (p *Pipeline) configureAcknowledgements() (bool, error) {
	for _, input := range p.inputs {
		source, ok := input.(plugin.AcknowledgingInput)
		if !ok {
			continue
		}
		if len(p.inputs) != 1 || len(p.filters) > 0 || len(p.outputs) == 0 {
			return false, errors.New("acknowledgement requires one source, per-output rules and at least one confirming output")
		}
		handlers := make([]plugin.DeliveryHandler, len(p.outputs))
		for i, out := range p.outputs {
			confirmed, ok := out.(plugin.ConfirmingOutput)
			if !ok {
				return false, fmt.Errorf("output[%d] cannot confirm delivery", i)
			}
			handler, err := confirmed.DeliveryHandler()
			if err != nil {
				return false, fmt.Errorf("output[%d]: %w", i, err)
			}
			if handler == nil {
				return false, fmt.Errorf("output[%d] has no delivery handler", i)
			}
			handlers[i] = handler
		}
		source.SetDeliveryHandler(func(ctx context.Context, e event.Event) error {
			e = e.WithPipelineIngressTime(time.Now())
			p.metrics.received.Inc()
			for i, handle := range handlers {
				if err := ctx.Err(); err != nil {
					return err
				}
				if !p.outputRules[i].Match(e) {
					continue
				}
				// A match may finish after the source canceled delivery.
				if err := ctx.Err(); err != nil {
					return err
				}
				if err := handle(ctx, e); err != nil {
					return fmt.Errorf("output[%d]: %w", i, err)
				}
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			p.processed(e)
			return nil
		})
		return true, nil
	}
	return false, nil
}
