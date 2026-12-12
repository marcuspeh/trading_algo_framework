package app

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/marcuspeh/trading-framework/calendar/published"
	"github.com/marcuspeh/trading-framework/clients"
	"github.com/marcuspeh/trading-framework/job"
	"github.com/marcuspeh/trading-framework/order"
)

// logFileSize is the size of the log file, in bytes.
func logFileSize(t *testing.T, path string) int64 {
	t.Helper()
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat %s: %v", path, err)
	}
	return fi.Size()
}

// The App closes the log file it opened.
//
// A closed file takes no more writes: a line logged after the run does
// not reach it. A file that was still open would grow.
func TestApp_ClosesTheLogFileItOpened(t *testing.T) {
	path := filepath.Join(t.TempDir(), "run.log")

	a := NewApp(
		WithLogFile(path),
		WithCalendarProvider(published.New()),
		WithBacktest(BacktestConfig{
			Start:        time.Date(2024, 1, 2, 0, 0, 0, 0, time.UTC),
			End:          time.Date(2024, 1, 3, 0, 0, 0, 0, time.UTC),
			StartingCash: 10_000,
			BarSource:    clients.NewStaticBars(nil),
		}),
		WithMarketClient(clients.NewStaticBars(nil)),
		WithUniverseClient(liveFakeUniverse{}),
		WithConfigClient(liveFakeConfig{}),
		WithTearsheetDir(t.TempDir()),
	)
	if err := a.RegisterJob(job.Job{
		Name: "noop", Time: job.Time(16, 0),
		Handler: func(job.Context, time.Time) ([]order.Order, error) { return nil, nil },
	}); err != nil {
		t.Fatal(err)
	}
	if err := a.Run(); err != nil {
		t.Fatalf("run: %v", err)
	}

	before := logFileSize(t, path)
	a.logger.Info("after the run")
	if after := logFileSize(t, path); after != before {
		t.Errorf("the log file was written after the run: %d -> %d bytes", before, after)
	}
}

// A run that failed closes the log file too.
//
// The file the App opened is the App's to release, whether the run
// traded or not.
func TestApp_ClosesTheLogFileAfterAFailedRun(t *testing.T) {
	path := filepath.Join(t.TempDir(), "run.log")

	// No market client, so the run fails to resolve.
	a := NewApp(
		WithLogFile(path),
		WithCalendarProvider(published.New()),
		WithBacktest(BacktestConfig{
			Start:        time.Date(2024, 1, 2, 0, 0, 0, 0, time.UTC),
			End:          time.Date(2024, 1, 3, 0, 0, 0, 0, time.UTC),
			StartingCash: 10_000,
		}),
		WithUniverseClient(liveFakeUniverse{}),
		WithConfigClient(liveFakeConfig{}),
		WithTearsheetDir(t.TempDir()),
	)
	if err := a.Run(); err == nil {
		t.Fatal("expected the run to fail")
	}

	before := logFileSize(t, path)
	a.logger.Info("after the run")
	if after := logFileSize(t, path); after != before {
		t.Errorf("the log file was written after the run: %d -> %d bytes", before, after)
	}
}

// closableLogger is a logger the caller owns, and can close itself.
type closableLogger struct {
	closed bool
}

func (l *closableLogger) Info(string, ...any)  {}
func (l *closableLogger) Warn(string, ...any)  {}
func (l *closableLogger) Error(string, ...any) {}
func (l *closableLogger) Close() error {
	l.closed = true
	return nil
}

// A logger the caller supplied is the caller's to close.
//
// The App closes what it opened, and nothing else: a caller's logger
// outlives the run.
func TestApp_DoesNotCloseACallerSuppliedLogger(t *testing.T) {
	log := &closableLogger{}

	a := NewApp(
		WithLogger(log),
		WithCalendarProvider(published.New()),
		WithBacktest(BacktestConfig{
			Start:        time.Date(2024, 1, 2, 0, 0, 0, 0, time.UTC),
			End:          time.Date(2024, 1, 3, 0, 0, 0, 0, time.UTC),
			StartingCash: 10_000,
			BarSource:    clients.NewStaticBars(nil),
		}),
		WithMarketClient(clients.NewStaticBars(nil)),
		WithUniverseClient(liveFakeUniverse{}),
		WithConfigClient(liveFakeConfig{}),
		WithTearsheetDir(t.TempDir()),
	)
	if err := a.RegisterJob(job.Job{
		Name: "noop", Time: job.Time(16, 0),
		Handler: func(job.Context, time.Time) ([]order.Order, error) { return nil, nil },
	}); err != nil {
		t.Fatal(err)
	}
	if err := a.Run(); err != nil {
		t.Fatalf("run: %v", err)
	}

	if log.closed {
		t.Error("the run closed a logger the caller supplied")
	}
}
