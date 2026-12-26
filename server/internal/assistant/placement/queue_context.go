package placement

import (
	"context"
	"time"
)

const (
	// ProbeTimeout bounds one pending-placement entry's read-only visibility,
	// recommendation and assignment probes. Each entry gets its own budget so a
	// slow entry cannot consume a shared batch deadline and starve the rest.
	ProbeTimeout = 30 * time.Second
	// WriteTimeout bounds a single diagnostic state write after the entry's
	// probes end. It is short on purpose: persistence must still land when the
	// probe deadline already fired.
	WriteTimeout = 10 * time.Second
	// FailWriteTimeout bounds the terminal queue-timeout failure chain, which
	// records the failed todo, plan, placement audit and receipt in sequence.
	FailWriteTimeout = 30 * time.Second
)

// ProbeContext returns an independent bounded context for one entry's probes.
// It is rooted at the sweep's long-lived context, not at a shared batch deadline,
// so an earlier entry's timeout never cancels a later entry.
func ProbeContext(parent context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(parent, ProbeTimeout)
}

// WriteContext detaches a state write from the probe context's deadline and
// cancellation and applies its own bounded timeout. A probe that ran out of
// time therefore cannot make the queue diagnostic or terminal failure write
// fail with DeadlineExceeded.
func WriteContext(parent context.Context) (context.Context, context.CancelFunc) {
	return writeContext(parent, WriteTimeout)
}

// FailWriteContext detaches the terminal failure chain from the probe context
// and gives it the longer FailWriteTimeout budget.
func FailWriteContext(parent context.Context) (context.Context, context.CancelFunc) {
	return writeContext(parent, FailWriteTimeout)
}

func writeContext(parent context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(parent), timeout)
}

// WithWriteContext runs write under a detached, bounded context and cancels it
// when write returns. It keeps each persistence call independent of the probe
// context that produced the state being recorded.
func WithWriteContext(parent context.Context, write func(context.Context)) {
	ctx, cancel := WriteContext(parent)
	defer cancel()
	write(ctx)
}

// WithFailWriteContext runs the terminal failure chain under the longer,
// detached failure write context.
func WithFailWriteContext(parent context.Context, write func(context.Context)) {
	ctx, cancel := FailWriteContext(parent)
	defer cancel()
	write(ctx)
}

// ClampWake folds a candidate next-wake delay into current: negative delays
// become zero and the earlier of the two wins. It keeps the batch sweep's wake
// bookkeeping in the placement component.
func ClampWake(current, candidate time.Duration) time.Duration {
	if current < 0 {
		current = 0
	}
	if candidate < 0 {
		candidate = 0
	}
	if candidate < current {
		return candidate
	}
	return current
}
