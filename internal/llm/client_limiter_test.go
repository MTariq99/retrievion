package llm

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/time/rate"
)

func TestWaitForRequestSlot_CancelledWaiterReturnsPromptly(t *testing.T) {
	c := &Client{limiter: rate.NewLimiter(rate.Every(time.Hour), 1)}
	require.NoError(t, c.waitForRequestSlot(context.Background())) // consumes the burst token

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	start := time.Now()
	err := c.waitForRequestSlot(ctx)
	require.Error(t, err)
	require.Less(t, time.Since(start), time.Second)
}

func TestWaitForRequestSlot_BurstThenThrottle(t *testing.T) {
	c := &Client{limiter: newLimiter(60, 2)} // 1 token/s, burst 2
	start := time.Now()
	for i := 0; i < 2; i++ {
		require.NoError(t, c.waitForRequestSlot(context.Background()))
	}
	require.Less(t, time.Since(start), 200*time.Millisecond)
}
