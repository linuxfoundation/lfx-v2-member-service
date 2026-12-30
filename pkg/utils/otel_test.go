// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package utils

import (
	"context"
	"testing"
)

// The SDK merges its default resource, tagged with its own semconv schema, with
// ours; a mismatch after an SDK upgrade stops every run mode at startup.
func TestSetupOTelSDK(t *testing.T) {
	for _, key := range []string{"OTEL_TRACES_EXPORTER", "OTEL_METRICS_EXPORTER", "OTEL_LOGS_EXPORTER"} {
		t.Setenv(key, "none")
	}

	shutdown, err := SetupOTelSDK(context.Background())
	if err != nil {
		t.Fatalf("setup: %v", err)
	}
	if err := shutdown(context.Background()); err != nil {
		t.Fatalf("shutdown: %v", err)
	}
}
