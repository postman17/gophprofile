// Package resilience protects dependency calls without retrying side effects.
package resilience

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sync"
	"time"

	"github.com/postman17/gophprofile/internal/models"
	"github.com/postman17/gophprofile/internal/observability"
	"github.com/sony/gobreaker/v2"
)

type Options struct {
	Failures    uint64
	OpenTimeout time.Duration
	CallTimeout time.Duration
}

type Guard struct {
	name    string
	timeout time.Duration
	breaker *gobreaker.TwoStepCircuitBreaker[any]
}

func NewGuard(name string, options Options) *Guard {
	if options.Failures == 0 {
		options.Failures = 5
	}
	if options.OpenTimeout <= 0 {
		options.OpenTimeout = 30 * time.Second
	}
	if options.CallTimeout <= 0 {
		options.CallTimeout = 10 * time.Second
	}
	observability.BreakerState.WithLabelValues(name).Set(0)
	return &Guard{name: name, timeout: options.CallTimeout, breaker: gobreaker.NewTwoStepCircuitBreaker[any](gobreaker.Settings{
		Name: name, MaxRequests: 1, Timeout: options.OpenTimeout,
		ReadyToTrip: func(counts gobreaker.Counts) bool { return uint64(counts.ConsecutiveFailures) >= options.Failures },
		OnStateChange: func(_ string, from, to gobreaker.State) {
			observability.BreakerState.WithLabelValues(name).Set(float64(to))
			slog.Warn("dependency circuit changed", "dependency", name, "from", from.String(), "to", to.String())
		},
	})}
}

// Begin supports streaming calls: callers finish after the body is read or
// closed. Cancellation also completes the call, so a stalled caller cannot
// hold a half-open slot indefinitely after its deadline.
func (g *Guard) Begin(ctx context.Context) (context.Context, func(error), error) {
	if err := ctx.Err(); err != nil {
		return ctx, func(error) {}, err
	}
	if g == nil {
		return ctx, func(error) {}, nil
	}
	done, err := g.breaker.Allow()
	if err != nil {
		observability.BreakerRejected.WithLabelValues(g.name).Inc()
		return ctx, func(error) {}, fmt.Errorf("%w: %s: %w", models.ErrDependencyUnavailable, g.name, err)
	}
	ctx, cancel := context.WithTimeout(ctx, g.timeout)
	var once sync.Once
	complete := func(err error) {
		once.Do(func() { done(!isFailure(err)); cancel() })
	}
	stopCompletion := context.AfterFunc(ctx, func() { complete(ctx.Err()) })
	return ctx, func(err error) {
		stopCompletion()
		// Prefer expiration even if EOF/Close races the cancellation callback.
		if ctxErr := ctx.Err(); ctxErr != nil {
			err = ctxErr
		}
		complete(err)
	}, nil
}

func isFailure(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) {
		return false
	}
	for _, expected := range []error{models.ErrNotFound, models.ErrForbidden, models.ErrInvalidInput, models.ErrMissingUserID, models.ErrInvalidFormat, models.ErrFileTooLarge, models.ErrNotReady, models.ErrInvalidSize, models.ErrUnsupportedFormat} {
		if errors.Is(err, expected) {
			return false
		}
	}
	// SQL input/constraint errors are not evidence of database unavailability.
	var sqlError interface{ SQLState() string }
	if errors.As(err, &sqlError) {
		code := sqlError.SQLState()
		if len(code) >= 2 && (code[:2] == "22" || code[:2] == "23" || code[:2] == "42") {
			return false
		}
	}
	return true
}

func (g *Guard) Unavailable(err error) error {
	if err == nil || !isFailure(err) || errors.Is(err, models.ErrDependencyUnavailable) {
		return err
	}
	name := "dependency"
	if g != nil {
		name = g.name
	}
	return fmt.Errorf("%w: %s: %w", models.ErrDependencyUnavailable, name, err)
}

func Call[T any](ctx context.Context, g *Guard, call func(context.Context) (T, error)) (T, error) {
	ctx, finish, err := g.Begin(ctx)
	if err != nil {
		var zero T
		return zero, err
	}
	// Release a half-open slot even if the dependency panics; recovery remains
	// the responsibility of the HTTP/worker boundary.
	completed := false
	defer func() {
		if !completed {
			finish(errors.New("dependency panicked"))
		}
	}()
	result, err := call(ctx)
	finish(err)
	completed = true
	return result, g.Unavailable(err)
}

func callError(ctx context.Context, g *Guard, call func(context.Context) error) error {
	_, err := Call(ctx, g, func(ctx context.Context) (struct{}, error) { return struct{}{}, call(ctx) })
	return err
}

type guardedReader struct {
	io.ReadCloser
	finish func(error)
	guard  *Guard
}

func (r *guardedReader) Read(p []byte) (int, error) {
	n, err := r.ReadCloser.Read(p)
	if errors.Is(err, io.EOF) {
		r.finish(nil)
	} else if err != nil {
		r.finish(err)
		err = r.guard.Unavailable(err)
	}
	return n, err
}
func (r *guardedReader) Close() error {
	err := r.ReadCloser.Close()
	r.finish(err)
	return r.guard.Unavailable(err)
}
