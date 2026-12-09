// Copyright 2026 hello-keith. Licensed under Apache-2.0. See LICENSE.

package cli

import (
	"errors"
	"strings"

	"github.com/spf13/cobra"
)

type requestHeaderFlags struct {
	correlationID  string
	idempotencyKey string
	requestID      string
}

func (h *requestHeaderFlags) register(cmd *cobra.Command) {
	cmd.Flags().StringVar(&h.correlationID, "correlation-id", "", "Optional client-generated identifier for tracing a series of related requests.")
	cmd.Flags().StringVar(&h.idempotencyKey, "idempotency-key", "", "Optional client-generated key for an idempotent request.")
	cmd.Flags().StringVar(&h.requestID, "request-id", "", "Optional client-generated identifier for tracing one request.")
}

func (h *requestHeaderFlags) headers(cmd *cobra.Command) (map[string]string, error) {
	flags := cmd.Flags()
	correlation := flags.Changed("correlation-id")
	idempotency := flags.Changed("idempotency-key")
	request := flags.Changed("request-id")
	if !correlation && !idempotency && !request {
		return nil, nil
	}
	headers := make(map[string]string, 3)
	if idempotency {
		key := strings.TrimSpace(h.idempotencyKey)
		if key == "" {
			return nil, usageErr(errors.New("--idempotency-key must not be blank"))
		}
		headers["Idempotency-Key"] = key
	}
	if correlation {
		headers["Correlation-Id"] = h.correlationID
	}
	if request {
		headers["Request-Id"] = h.requestID
	}
	return headers, nil
}
