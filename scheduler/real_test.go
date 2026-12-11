package scheduler_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/marcuspeh/trading-framework/job"
	"github.com/marcuspeh/trading-framework/order"
	"github.com/marcuspeh/trading-framework/scheduler"
)

// A job must not run when the before-job hook fails. The hook is what
// refreshes the state the job reads - in live trading the portfolio
// from the broker - so a job that runs after a failed hook would trade
// on stale positions and cash.
func TestReal_FailedBeforeHookSkipsTheJob(t *testing.T) {
	slot, clk := currentMinuteClock(t)
	s := scheduler.NewReal(clk, nil)

	var mu sync.Mutex
	ranJob := false
	ordersSeen := 0

	if err := s.Register(job.Job{
		Name: "j", Time: job.FixedTime(slot.Hour(), slot.Minute()),
		Handler: func(job.Context, time.Time) ([]order.Order, error) {
			mu.Lock()
			ranJob = true
			mu.Unlock()
			return []order.Order{{Symbol: "AAPL", Quantity: 1}}, nil
		},
	}); err != nil {
		t.Fatal(err)
	}

	hooked := make(chan struct{})
	s.SetBeforeJob(func(context.Context, scheduler.JobContext, job.Job, time.Time) error {
		close(hooked)
		return errors.New("reconcile failed")
	})

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- s.Run(ctx, &stubContext{}, func(_ context.Context, _ scheduler.JobContext, _ job.Job, _ time.Time, orders []order.Order) error {
			mu.Lock()
			ordersSeen += len(orders)
			mu.Unlock()
			return nil
		})
	}()

	select {
	case <-hooked:
	case <-time.After(10 * time.Second):
		cancel()
		t.Fatal("the before-job hook never ran")
	}
	cancel()
	<-done

	mu.Lock()
	defer mu.Unlock()
	if ranJob {
		t.Fatal("the job ran even though the before-job hook failed")
	}
	if ordersSeen != 0 {
		t.Fatalf("orders=%d want 0", ordersSeen)
	}
}
