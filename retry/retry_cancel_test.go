// Copyright IBM Corp. 2013, 2026
// SPDX-License-Identifier: MPL-2.0

package retry

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestRetry_cancelDuringDelay(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	fail := errors.New("fail")
	calls := 0
	start := time.Now()
	err := Config{
		RetryDelay: func() time.Duration { return 10 * time.Second },
	}.Run(ctx, func(context.Context) error {
		calls++
		if calls == 1 {
			time.AfterFunc(50*time.Millisecond, cancel)
		}
		return fail
	})

	if !errors.Is(err, fail) {
		t.Fatalf("unexpected error: %v", err)
	}
	if calls != 1 {
		t.Errorf("expected 1 call, got %d", calls)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Errorf("Run did not return when the context was canceled: took %s", elapsed)
	}
}
