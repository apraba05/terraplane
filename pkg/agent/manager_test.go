package agent_test

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/xyzjace/terraplane/config"
	"github.com/xyzjace/terraplane/pkg/agent"
	"github.com/xyzjace/terraplane/pkg/log"
)

type cleanupWorkspaceManager struct {
	called chan time.Duration
	once   sync.Once
}

func (m *cleanupWorkspaceManager) ProvisionWorkspace(context.Context, string, string, string) (string, error) {
	return "", nil
}
func (m *cleanupWorkspaceManager) FetchWorkspace(context.Context, string, string, string) (string, error) {
	return "", nil
}
func (m *cleanupWorkspaceManager) RemoveWorkspace(context.Context, string) error { return nil }
func (m *cleanupWorkspaceManager) CleanupInactiveWorkspaces(_ context.Context, maxAge time.Duration) error {
	m.once.Do(func() { m.called <- maxAge })
	return nil
}

func TestManagerRunsWorkspaceCleanupUntilCancellation(t *testing.T) {
	workspaces := &cleanupWorkspaceManager{called: make(chan time.Duration, 1)}
	cfg := &config.Config{
		AgentID:                       "agent-test",
		SharedAuthToken:               "test-token",
		AgentOrchestratorURL:          "ws://127.0.0.1:1/ws",
		AgentWorkspaceRetentionAge:    48 * time.Hour,
		AgentWorkspaceCleanupInterval: time.Millisecond,
	}
	manager := agent.NewManager(cfg, log.Noop(), workspaces, nil)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- manager.Start(ctx) }()

	select {
	case got := <-workspaces.called:
		require.Equal(t, 48*time.Hour, got)
	case <-time.After(time.Second):
		t.Fatal("workspace cleanup did not run")
	}
	cancel()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(time.Second):
		t.Fatal("agent did not stop after cancellation")
	}
}
