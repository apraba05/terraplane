package orchestrator_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/xyzjace/terraplane/config"
	"github.com/xyzjace/terraplane/pkg/log"
	"github.com/xyzjace/terraplane/pkg/orchestrator"
)

type stubSchema struct {
	err     error
	cleaned chan time.Time
}

func (s stubSchema) RequireCurrentSchema(context.Context) error { return s.err }
func (s stubSchema) DeleteCompletedJobsBefore(_ context.Context, cutoff time.Time) (int64, error) {
	if s.cleaned != nil {
		s.cleaned <- cutoff
	}
	return 1, nil
}

type stubServer struct {
	startErr    error
	shutdownErr error
	started     chan struct{}
	shutdown    chan struct{}
}

func (s *stubServer) Start(ctx context.Context) error {
	if s.started != nil {
		close(s.started)
	}
	if s.startErr != nil {
		return s.startErr
	}
	<-ctx.Done()
	return nil
}

func (s *stubServer) Shutdown(context.Context) error {
	if s.shutdown != nil {
		close(s.shutdown)
	}
	return s.shutdownErr
}

func TestStartMissingAuthToken(t *testing.T) {
	m := orchestrator.NewManager(
		&config.Config{SharedAuthToken: "", ServerShutdownTimer: time.Second},
		log.Noop(),
		&stubServer{},
		stubSchema{},
	)
	err := m.Start(context.Background())
	require.Error(t, err)
	require.Contains(t, err.Error(), "SHARED_AUTH_TOKEN")
}

func TestStartSchemaCheckFailure(t *testing.T) {
	m := orchestrator.NewManager(
		&config.Config{SharedAuthToken: "secret", ServerShutdownTimer: time.Second},
		log.Noop(),
		&stubServer{},
		stubSchema{err: errors.New("migrations pending")},
	)
	err := m.Start(context.Background())
	require.Error(t, err)
	require.Contains(t, err.Error(), "migrations pending")
}

func TestStartRejectsNegativeCleanupConfigurationBeforeSchemaCheck(t *testing.T) {
	m := orchestrator.NewManager(
		&config.Config{
			SharedAuthToken:               "secret",
			ServerShutdownTimer:           time.Second,
			DatabaseCleanupInterval:       -time.Second,
			DatabaseCompletedJobRetention: time.Hour,
		},
		log.Noop(),
		&stubServer{},
		stubSchema{err: errors.New("schema must not be reached")},
	)

	err := m.Start(context.Background())
	require.Error(t, err)
	require.Contains(t, err.Error(), "DATABASE_CLEANUP_INTERVAL")
	require.NotContains(t, err.Error(), "schema must not be reached")
}

func TestStartAndShutdownOnCancel(t *testing.T) {
	started := make(chan struct{})
	shutdown := make(chan struct{})
	srv := &stubServer{started: started, shutdown: shutdown}

	m := orchestrator.NewManager(
		&config.Config{SharedAuthToken: "secret", ServerShutdownTimer: time.Second},
		log.Noop(),
		srv,
		stubSchema{},
	)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- m.Start(ctx) }()

	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for server start")
	}
	cancel()

	select {
	case <-shutdown:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for server shutdown")
	}

	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for Start to return")
	}
}

func TestStartPropagatesServerError(t *testing.T) {
	m := orchestrator.NewManager(
		&config.Config{SharedAuthToken: "secret", ServerShutdownTimer: time.Second},
		log.Noop(),
		&stubServer{startErr: errors.New("bind failed")},
		stubSchema{},
	)

	err := m.Start(context.Background())
	require.Error(t, err)
	require.Contains(t, err.Error(), "bind failed")
}

func TestStartPeriodicallyCleansTerminalJobsUntilCancelled(t *testing.T) {
	cleaned := make(chan time.Time, 1)
	m := orchestrator.NewManager(
		&config.Config{
			SharedAuthToken:               "secret",
			ServerShutdownTimer:           time.Second,
			DatabaseCleanupInterval:       time.Millisecond,
			DatabaseCompletedJobRetention: 24 * time.Hour,
		},
		log.Noop(),
		&stubServer{},
		stubSchema{cleaned: cleaned},
	)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- m.Start(ctx) }()

	select {
	case cutoff := <-cleaned:
		require.WithinDuration(t, time.Now().Add(-24*time.Hour), cutoff, time.Second)
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for database cleanup")
	}
	cancel()
	require.NoError(t, <-done)
}
