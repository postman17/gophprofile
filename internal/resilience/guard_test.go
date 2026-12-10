package resilience

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/postman17/gophprofile/internal/models"
	"github.com/postman17/gophprofile/internal/testutil"
	"github.com/sony/gobreaker/v2"
)

func TestCircuitTripsRejectsAndRecovers(t *testing.T) {
	g := NewGuard("test-recovery", Options{Failures: 2, OpenTimeout: 5 * time.Millisecond, CallTimeout: time.Second})
	calls := 0
	fail := func(context.Context) (int, error) { calls++; return 0, errors.New("offline") }
	for i := 0; i < 2; i++ {
		if _, err := Call(context.Background(), g, fail); !errors.Is(err, models.ErrDependencyUnavailable) {
			t.Fatal(err)
		}
	}
	if _, err := Call(context.Background(), g, fail); !errors.Is(err, models.ErrDependencyUnavailable) {
		t.Fatal(err)
	}
	if calls != 2 {
		t.Fatalf("open circuit called dependency %d times", calls)
	}
	time.Sleep(10 * time.Millisecond)
	_, finish, err := g.Begin(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Call(context.Background(), g, fail); !errors.Is(err, models.ErrDependencyUnavailable) {
		t.Fatal("half-open admitted concurrent probe")
	}
	finish(nil)
	value, err := Call(context.Background(), g, func(context.Context) (int, error) { return 42, nil })
	if err != nil || value != 42 {
		t.Fatalf("recovery failed: %d %v", value, err)
	}
}

func TestBusinessErrorsDoNotTripCircuit(t *testing.T) {
	g := NewGuard("test-business", Options{Failures: 1})
	for _, expected := range []error{models.ErrNotFound, models.ErrForbidden, models.ErrInvalidInput, context.Canceled} {
		_, err := Call(context.Background(), g, func(context.Context) (int, error) { return 0, expected })
		if !errors.Is(err, expected) || errors.Is(err, models.ErrDependencyUnavailable) {
			t.Fatalf("business error changed: %v", err)
		}
	}
	if _, err := Call(context.Background(), g, func(context.Context) (int, error) { return 1, nil }); err != nil {
		t.Fatal("business errors opened the circuit")
	}
}

func TestDependencyCallHasDeadline(t *testing.T) {
	g := NewGuard("test-deadline", Options{Failures: 1, CallTimeout: 5 * time.Millisecond})
	_, err := Call(context.Background(), g, func(ctx context.Context) (int, error) { <-ctx.Done(); return 0, ctx.Err() })
	if !errors.Is(err, context.DeadlineExceeded) || !errors.Is(err, models.ErrDependencyUnavailable) {
		t.Fatalf("deadline not classified: %v", err)
	}
}

type contextStorage struct {
	*testutil.Storage
	ctx context.Context
}

func (s *contextStorage) Get(ctx context.Context, _ string) (io.ReadCloser, string, error) {
	s.ctx = ctx
	return io.NopCloser(strings.NewReader("image")), "image/png", nil
}
func TestS3BodyContextSurvivesGetUntilReadOrClose(t *testing.T) {
	source := &contextStorage{Storage: testutil.NewStorage()}
	storage := ProtectStorage(source, Options{CallTimeout: time.Second})
	body, _, err := storage.Get(context.Background(), "key")
	if err != nil {
		t.Fatal(err)
	}
	if source.ctx.Err() != nil {
		t.Fatal("Get canceled the streaming body context")
	}
	data, err := io.ReadAll(body)
	if err != nil || string(data) != "image" {
		t.Fatalf("stream failed: %s %v", data, err)
	}
	if err := body.Close(); err != nil {
		t.Fatal(err)
	}
	if !errors.Is(source.ctx.Err(), context.Canceled) {
		t.Fatal("body context not released")
	}
}

func TestS3HalfOpenSlotExpiresWithoutBodyReadOrClose(t *testing.T) {
	source := &contextStorage{Storage: testutil.NewStorage()}
	storage := ProtectStorage(source, Options{Failures: 1, OpenTimeout: 50 * time.Millisecond, CallTimeout: 100 * time.Millisecond})
	g := storage.guard
	_, err := Call(context.Background(), g, func(context.Context) (int, error) { return 0, errors.New("S3 offline") })
	if !errors.Is(err, models.ErrDependencyUnavailable) {
		t.Fatal(err)
	}
	waitForGuard(t, func() bool { return g.breaker.State() == gobreaker.StateHalfOpen })
	body, _, err := storage.Get(context.Background(), "stalled-body")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = body.Close() }()
	// Simulate a download stuck writing to a slow client: do not Read or Close.
	select {
	case <-source.ctx.Done():
	case <-time.After(time.Second):
		t.Fatal("stream deadline did not expire")
	}
	if !errors.Is(source.ctx.Err(), context.DeadlineExceeded) {
		t.Fatal(source.ctx.Err())
	}
	// Opening a new generation clears counts. With the old implementation this
	// remains 1 forever because no Read/Close reports the half-open outcome.
	waitForGuard(t, func() bool { return g.breaker.Counts().Requests == 0 })
	waitForGuard(t, func() bool { return g.breaker.State() == gobreaker.StateHalfOpen })
	nextBody, _, err := storage.Get(context.Background(), "recovery-probe")
	if err != nil {
		t.Fatalf("expired body still holds the half-open slot: %v", err)
	}
	defer func() { _ = nextBody.Close() }()
	if err := body.Close(); err != nil {
		t.Fatal(err)
	}
	counts := g.breaker.Counts()
	if counts.Requests != 1 || counts.TotalSuccesses != 0 || counts.TotalFailures != 0 {
		t.Fatalf("late Close changed the new probe outcome: %+v", counts)
	}
	if err := nextBody.Close(); err != nil {
		t.Fatal(err)
	}
	if g.breaker.State() != gobreaker.StateClosed {
		t.Fatal("successful new probe did not close the circuit")
	}
}

func TestGuardLateCompletionDoesNotOverwriteDeadlineFailure(t *testing.T) {
	g := NewGuard("test-late-finish", Options{Failures: 1, OpenTimeout: time.Second, CallTimeout: 5 * time.Millisecond})
	ctx, finish, err := g.Begin(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	<-ctx.Done()
	// A successful Close can race the cancellation callback after the deadline.
	finish(nil)
	if g.breaker.State() != gobreaker.StateOpen {
		t.Fatal("late success overwrote the deadline failure")
	}
}

func waitForGuard(t *testing.T, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for !condition() {
		if time.Now().After(deadline) {
			t.Fatal("circuit breaker did not reach the expected state")
		}
		time.Sleep(time.Millisecond)
	}
}
