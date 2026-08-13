package workspace_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"

	"github.com/xyzjace/terraplane/config"
	"github.com/xyzjace/terraplane/internal/process"
	"github.com/xyzjace/terraplane/pkg/agent/workspace"
	"github.com/xyzjace/terraplane/pkg/log"
)

type fakeRunner struct {
	calls []process.Command
	fn    func(cmd process.Command) (process.Result, error)
}

func (f *fakeRunner) Run(_ context.Context, cmd process.Command) (process.Result, error) {
	f.calls = append(f.calls, cmd)
	if f.fn != nil {
		return f.fn(cmd)
	}
	if cmd.Name == "ssh-keyscan" {
		return process.Result{ExitCode: 0, Stdout: "github.com ssh-rsa AAAA\n"}, nil
	}
	return process.Result{ExitCode: 0}, nil
}

func successfulCloneRunner(t *testing.T) *fakeRunner {
	t.Helper()
	return &fakeRunner{fn: func(cmd process.Command) (process.Result, error) {
		if cmd.Name == "ssh-keyscan" {
			return process.Result{ExitCode: 0, Stdout: "github.com ssh-rsa AAAA\n"}, nil
		}
		if cmd.Name == "git" && len(cmd.Args) > 0 && cmd.Args[0] == "checkout" {
			require.NoError(t, os.WriteFile(filepath.Join(cmd.Dir, "terraplane.yaml"), []byte("stacks: []\n"), 0o644))
			require.NoError(t, os.MkdirAll(filepath.Join(cmd.Dir, ".git"), 0o755))
		}
		return process.Result{ExitCode: 0}, nil
	}}
}

type WorkspaceSuite struct {
	suite.Suite
	workDir string
	sshKey  string
}

func TestWorkspaceSuite(t *testing.T) {
	suite.Run(t, new(WorkspaceSuite))
}

func (s *WorkspaceSuite) SetupTest() {
	s.workDir = s.T().TempDir()
	s.sshKey = filepath.Join(s.T().TempDir(), "id_ed25519")
	require.NoError(s.T(), os.WriteFile(s.sshKey, []byte("fake-key"), 0o600))
}

func (s *WorkspaceSuite) cfg() *config.Config {
	return &config.Config{
		AgentSCMSSHKeyPath: s.sshKey,
		AgentWorkDir:       s.workDir,
	}
}

func (s *WorkspaceSuite) TestProvisionMissingSSHKeyConfig() {
	m := workspace.NewManagerWith(&config.Config{AgentWorkDir: s.workDir}, log.Noop(), &fakeRunner{})
	_, err := m.ProvisionWorkspace(context.Background(), "acme/infra", "abc", "stg")
	require.Error(s.T(), err)
	require.Contains(s.T(), err.Error(), "AGENT_SCM_SSH_KEY_PATH")
}

func (s *WorkspaceSuite) TestProvisionMissingSSHKeyFile() {
	m := workspace.NewManagerWith(&config.Config{
		AgentSCMSSHKeyPath: filepath.Join(s.T().TempDir(), "missing"),
		AgentWorkDir:       s.workDir,
	}, log.Noop(), &fakeRunner{})
	_, err := m.ProvisionWorkspace(context.Background(), "acme/infra", "abc", "stg")
	require.Error(s.T(), err)
	require.Contains(s.T(), err.Error(), "SSH key not found")
}

func (s *WorkspaceSuite) TestProvisionMissingWorkDir() {
	m := workspace.NewManagerWith(&config.Config{AgentSCMSSHKeyPath: s.sshKey}, log.Noop(), &fakeRunner{})
	_, err := m.ProvisionWorkspace(context.Background(), "acme/infra", "abc", "stg")
	require.Error(s.T(), err)
	require.Contains(s.T(), err.Error(), "AGENT_WORK_DIR")
}

func (s *WorkspaceSuite) TestProvisionClonesAndReturnsPath() {
	runner := successfulCloneRunner(s.T())
	m := workspace.NewManagerWith(s.cfg(), log.Noop(), runner)

	path, err := m.ProvisionWorkspace(context.Background(), "acme/infra", "abc123", "stg")
	require.NoError(s.T(), err)
	require.DirExists(s.T(), path)
	require.FileExists(s.T(), filepath.Join(path, "terraplane.yaml"))
	require.DirExists(s.T(), filepath.Join(path, ".git"))

	var gitCmds []string
	for _, c := range runner.calls {
		if c.Name == "git" {
			gitCmds = append(gitCmds, strings.Join(c.Args, " "))
			require.NotEmpty(s.T(), c.Env)
			require.True(s.T(), strings.HasPrefix(c.Env[0], "GIT_SSH_COMMAND="))
			require.Contains(s.T(), c.Env[0], s.sshKey)
		}
	}
	require.Equal(s.T(), []string{
		"init",
		"remote add origin git@github.com:acme/infra.git",
		"fetch --depth 1 origin abc123",
		"checkout abc123",
	}, gitCmds)
}

func (s *WorkspaceSuite) TestProvisionReusesReadyWorkspace() {
	runner := successfulCloneRunner(s.T())
	m := workspace.NewManagerWith(s.cfg(), log.Noop(), runner)

	path, err := m.ProvisionWorkspace(context.Background(), "acme/infra", "abc123", "stg")
	require.NoError(s.T(), err)
	callsAfterFirst := len(runner.calls)

	path2, err := m.ProvisionWorkspace(context.Background(), "acme/infra", "abc123", "stg")
	require.NoError(s.T(), err)
	require.Equal(s.T(), path, path2)
	require.Equal(s.T(), callsAfterFirst, len(runner.calls), "ready workspace must not re-clone")
}

func (s *WorkspaceSuite) TestProvisionReplacesIncompleteWorkspace() {
	dirName := "terraplane-workspace-acme-infra-abc123-stg"
	incomplete := filepath.Join(s.workDir, dirName)
	require.NoError(s.T(), os.MkdirAll(incomplete, 0o755))
	// Missing .git / terraplane.yaml → not ready.

	runner := successfulCloneRunner(s.T())
	m := workspace.NewManagerWith(s.cfg(), log.Noop(), runner)
	path, err := m.ProvisionWorkspace(context.Background(), "acme/infra", "abc123", "stg")
	require.NoError(s.T(), err)
	require.Equal(s.T(), incomplete, path)
	require.FileExists(s.T(), filepath.Join(path, "terraplane.yaml"))
}

func (s *WorkspaceSuite) TestProvisionPrunesStaleRevisions() {
	stale := filepath.Join(s.workDir, "terraplane-workspace-acme-infra-oldrev-stg")
	require.NoError(s.T(), os.MkdirAll(stale, 0o755))
	require.NoError(s.T(), os.WriteFile(filepath.Join(stale, "terraplane.yaml"), []byte("stacks: []\n"), 0o644))
	require.NoError(s.T(), os.MkdirAll(filepath.Join(stale, ".git"), 0o755))

	otherStack := filepath.Join(s.workDir, "terraplane-workspace-acme-infra-abc123-prod")
	require.NoError(s.T(), os.MkdirAll(otherStack, 0o755))

	m := workspace.NewManagerWith(s.cfg(), log.Noop(), successfulCloneRunner(s.T()))
	_, err := m.ProvisionWorkspace(context.Background(), "acme/infra", "abc123", "stg")
	require.NoError(s.T(), err)

	require.NoDirExists(s.T(), stale)
	require.DirExists(s.T(), otherStack, "workspaces for other stacks must be kept")
}

func (s *WorkspaceSuite) TestProvisionCleansUpOnCloneFailure() {
	runner := &fakeRunner{fn: func(cmd process.Command) (process.Result, error) {
		if cmd.Name == "ssh-keyscan" {
			return process.Result{ExitCode: 0, Stdout: "github.com ssh-rsa AAAA\n"}, nil
		}
		if cmd.Name == "git" && len(cmd.Args) > 0 && cmd.Args[0] == "fetch" {
			return process.Result{ExitCode: 1, Stderr: "fetch failed"}, nil
		}
		return process.Result{ExitCode: 0}, nil
	}}
	m := workspace.NewManagerWith(s.cfg(), log.Noop(), runner)

	_, err := m.ProvisionWorkspace(context.Background(), "acme/infra", "abc123", "stg")
	require.Error(s.T(), err)
	require.Contains(s.T(), err.Error(), "failed to clone")

	entries, err := os.ReadDir(s.workDir)
	require.NoError(s.T(), err)
	require.Empty(s.T(), entries, "failed provision must remove the incomplete workspace")
}

func (s *WorkspaceSuite) TestFetchWorkspace() {
	runner := successfulCloneRunner(s.T())
	m := workspace.NewManagerWith(s.cfg(), log.Noop(), runner)
	path, err := m.ProvisionWorkspace(context.Background(), "acme/infra", "abc123", "stg")
	require.NoError(s.T(), err)

	got, err := m.FetchWorkspace(context.Background(), "acme/infra", "abc123", "stg")
	require.NoError(s.T(), err)
	require.Equal(s.T(), path, got)
}

func (s *WorkspaceSuite) TestFetchWorkspaceNotReady() {
	dirName := "terraplane-workspace-acme-infra-abc123-stg"
	require.NoError(s.T(), os.MkdirAll(filepath.Join(s.workDir, dirName), 0o755))

	m := workspace.NewManagerWith(s.cfg(), log.Noop(), &fakeRunner{})
	_, err := m.FetchWorkspace(context.Background(), "acme/infra", "abc123", "stg")
	require.Error(s.T(), err)
	require.Contains(s.T(), err.Error(), "not ready")
}

func (s *WorkspaceSuite) TestFetchWorkspaceMissingWorkDir() {
	m := workspace.NewManagerWith(&config.Config{}, log.Noop(), &fakeRunner{})
	_, err := m.FetchWorkspace(context.Background(), "acme/infra", "abc", "stg")
	require.Error(s.T(), err)
	require.Contains(s.T(), err.Error(), "AGENT_WORK_DIR")
}

func (s *WorkspaceSuite) TestRemoveWorkspace() {
	m := workspace.NewManagerWith(s.cfg(), log.Noop(), &fakeRunner{})
	require.NoError(s.T(), m.RemoveWorkspace(context.Background(), ""))

	dir := filepath.Join(s.workDir, "to-remove")
	require.NoError(s.T(), os.MkdirAll(dir, 0o755))
	require.NoError(s.T(), m.RemoveWorkspace(context.Background(), dir))
	require.NoDirExists(s.T(), dir)
}

func (s *WorkspaceSuite) TestCleanupInactiveWorkspacesRejectsNonPositiveRetention() {
	m := workspace.NewManagerWith(s.cfg(), log.Noop(), &fakeRunner{})
	for _, maxAge := range []time.Duration{0, -time.Hour} {
		err := m.CleanupInactiveWorkspaces(context.Background(), maxAge)
		require.ErrorContains(s.T(), err, "retention age must be positive")
	}
}

func (s *WorkspaceSuite) TestCleanupInactiveWorkspacesRemovesOnlyOldManagedDirectories() {
	now := time.Now()
	old := now.Add(-48 * time.Hour)
	newer := now.Add(-time.Hour)
	oldWorkspace := filepath.Join(s.workDir, "terraplane-workspace-acme-infra-old-stg")
	newWorkspace := filepath.Join(s.workDir, "terraplane-workspace-acme-infra-new-stg")
	unrelated := filepath.Join(s.workDir, "unrelated-old-directory")
	for _, path := range []string{oldWorkspace, newWorkspace, unrelated} {
		require.NoError(s.T(), os.MkdirAll(path, 0o755))
	}
	require.NoError(s.T(), os.Chtimes(oldWorkspace, old, old))
	require.NoError(s.T(), os.Chtimes(newWorkspace, newer, newer))
	require.NoError(s.T(), os.Chtimes(unrelated, old, old))

	outside := filepath.Join(s.T().TempDir(), "outside")
	require.NoError(s.T(), os.MkdirAll(outside, 0o755))
	symlink := filepath.Join(s.workDir, "terraplane-workspace-symlink-old-stg")
	require.NoError(s.T(), os.Symlink(outside, symlink))

	m := workspace.NewManagerWith(s.cfg(), log.Noop(), &fakeRunner{})
	require.NoError(s.T(), m.CleanupInactiveWorkspaces(context.Background(), 24*time.Hour))

	require.NoDirExists(s.T(), oldWorkspace)
	require.DirExists(s.T(), newWorkspace)
	require.DirExists(s.T(), unrelated)
	require.DirExists(s.T(), outside)
	_, err := os.Lstat(symlink)
	require.NoError(s.T(), err, "managed-name symlinks must not be followed or removed")
}

func (s *WorkspaceSuite) TestSSHKeyscanFailure() {
	runner := &fakeRunner{fn: func(cmd process.Command) (process.Result, error) {
		if cmd.Name == "ssh-keyscan" {
			return process.Result{ExitCode: 1, Stderr: "no keys"}, nil
		}
		return process.Result{ExitCode: 0}, nil
	}}
	m := workspace.NewManagerWith(s.cfg(), log.Noop(), runner)
	_, err := m.ProvisionWorkspace(context.Background(), "acme/infra", "abc", "stg")
	require.Error(s.T(), err)
	require.Contains(s.T(), err.Error(), "ssh-keyscan")
}
