package workspace

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"unicode"

	"github.com/xyzjace/terraplane/config"
	"github.com/xyzjace/terraplane/internal/process"
	"github.com/xyzjace/terraplane/pkg/log"
)

type Manager interface {
	ProvisionWorkspace(ctx context.Context, repo string, cloneURL string, revision string, stack string) (string, error)
	FetchWorkspace(ctx context.Context, repo string, revision string, stack string) (string, error)
	RemoveWorkspace(ctx context.Context, path string) error
}

//go:generate mockgen -source=manager.go -destination=mock_workspace/mock_manager.go -package=mock_workspace

type manager struct {
	logger     log.Logger
	sshKeyPath string
	workDir    string
	runner     process.Runner
}

func NewManager(cfg *config.Config, logger log.Logger) Manager {
	return NewManagerWith(cfg, logger, process.OSRunner{})
}

// NewManagerWith is like NewManager but allows injecting a Command Runner (useful in tests).
func NewManagerWith(cfg *config.Config, logger log.Logger, runner process.Runner) Manager {
	if runner == nil {
		runner = process.OSRunner{}
	}
	return &manager{
		logger:     logger,
		sshKeyPath: cfg.AgentSCMSSHKeyPath,
		workDir:    cfg.AgentWorkDir,
		runner:     runner,
	}
}

func (m *manager) ProvisionWorkspace(ctx context.Context, repo string, cloneURL string, revision string, stack string) (string, error) {
	cloneTarget, err := parseSSHCloneURL(cloneURL)
	if err != nil {
		return "", err
	}
	if m.sshKeyPath == "" {
		return "", fmt.Errorf("AGENT_SCM_SSH_KEY_PATH is not configured; SSH is required to clone private repositories")
	}
	if _, err := os.Stat(m.sshKeyPath); err != nil {
		return "", fmt.Errorf("SSH key not found at %q: %w", m.sshKeyPath, err)
	}

	if m.workDir == "" {
		return "", fmt.Errorf("AGENT_WORK_DIR is not configured; a work directory is required to provision workspaces")
	}
	if err := os.MkdirAll(m.workDir, 0o755); err != nil {
		return "", fmt.Errorf("failed to create work directory %q: %w", m.workDir, err)
	}

	// os.Root confines every filesystem operation below to m.workDir. Any repo,
	// revision, or stack value that would otherwise escape the work directory
	// (path separators, "..", symlinks) fails safely instead of touching the
	// host filesystem, so no manual path sanitization is required.
	root, err := os.OpenRoot(m.workDir)
	if err != nil {
		return "", fmt.Errorf("failed to open work directory %q: %w", m.workDir, err)
	}
	defer func() { _ = root.Close() }()

	dirName := workspaceDirName(repo, revision, stack)
	repoDirPath := filepath.Join(m.workDir, dirName)

	if info, err := root.Stat(dirName); err == nil {
		if info.IsDir() && workspaceReady(repoDirPath) {
			m.logger.Info(
				"Using existing workspace",
				"repo", repo,
				"revision", revision,
				"stack", stack,
				"path", repoDirPath,
			)
			return repoDirPath, nil
		}

		m.logger.Info(
			"Removing incomplete workspace",
			"repo", repo,
			"revision", revision,
			"stack", stack,
			"path", repoDirPath,
		)
		if err := root.RemoveAll(dirName); err != nil {
			return "", fmt.Errorf("failed to remove incomplete workspace %q: %w", repoDirPath, err)
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return "", fmt.Errorf("failed to stat workspace directory %q: %w", repoDirPath, err)
	}

	m.pruneStaleWorkspaces(root, repo, stack, dirName)

	if err := root.Mkdir(dirName, 0o755); err != nil {
		return "", fmt.Errorf("failed to create workspace directory %q: %w", repoDirPath, err)
	}

	ok := false
	defer func() {
		if !ok {
			_ = root.RemoveAll(dirName)
		}
	}()

	ok, err = m.cloneRepo(ctx, repo, cloneTarget, revision, repoDirPath)
	if err != nil {
		return "", fmt.Errorf("failed to clone repository %s at revision %s: %w", repo, revision, err)
	}

	return repoDirPath, nil
}

func (m *manager) FetchWorkspace(ctx context.Context, repo string, revision string, stack string) (string, error) {
	if m.workDir == "" {
		return "", fmt.Errorf("AGENT_WORK_DIR is not configured; a work directory is required to fetch workspaces")
	}

	root, err := os.OpenRoot(m.workDir)
	if err != nil {
		return "", fmt.Errorf("failed to open work directory %q: %w", m.workDir, err)
	}
	defer func() { _ = root.Close() }()

	dirName := workspaceDirName(repo, revision, stack)
	repoDirPath := filepath.Join(m.workDir, dirName)

	info, err := root.Stat(dirName)
	if err != nil {
		return "", fmt.Errorf("failed to stat workspace directory %q: %w", repoDirPath, err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("workspace path %q is not a directory", repoDirPath)
	}
	if !workspaceReady(repoDirPath) {
		return "", fmt.Errorf("workspace %q is not ready", repoDirPath)
	}

	return repoDirPath, nil
}

func (m *manager) cloneRepo(ctx context.Context, repo string, target sshCloneTarget, revision string, repoDirPath string) (bool, error) {
	knownHostsPath := filepath.Join(repoDirPath, "known_hosts")
	if err := m.scanHostKeys(ctx, target.host, target.port, knownHostsPath); err != nil {
		return false, err
	}

	gitSSH := fmt.Sprintf(
		"ssh -i %s -o IdentitiesOnly=yes -o StrictHostKeyChecking=yes -o UserKnownHostsFile=%s",
		m.sshKeyPath,
		knownHostsPath,
	)

	if err := m.runGit(ctx, repoDirPath, gitSSH, "init"); err != nil {
		return false, fmt.Errorf("failed to initialize git repository: %w", err)
	}
	if err := m.runGit(ctx, repoDirPath, gitSSH, "remote", "add", "origin", target.raw); err != nil {
		return false, fmt.Errorf("failed to add git remote: %w", err)
	}
	if err := m.runGit(ctx, repoDirPath, gitSSH, "fetch", "--depth", "1", "origin", revision); err != nil {
		return false, fmt.Errorf("failed to fetch revision %s from %s: %w", revision, repo, err)
	}
	if err := m.runGit(ctx, repoDirPath, gitSSH, "checkout", revision); err != nil {
		return false, fmt.Errorf("failed to checkout revision %s: %w", revision, err)
	}

	return true, nil
}

func (m *manager) scanHostKeys(ctx context.Context, host, port, path string) error {
	args := []string{host}
	if port != "" {
		args = []string{"-p", port, host}
	}
	result, err := m.runner.Run(ctx, process.Command{
		Name: "ssh-keyscan",
		Args: args,
	})
	if err != nil {
		return fmt.Errorf("failed to run ssh-keyscan for %s: %w", host, err)
	}
	if result.ExitCode != 0 {
		return fmt.Errorf("ssh-keyscan for %s failed with exit code %d: %s", host, result.ExitCode, process.Output(result))
	}
	if strings.TrimSpace(result.Stdout) == "" {
		return fmt.Errorf("ssh-keyscan for %s returned no host keys", host)
	}
	if err := os.WriteFile(path, []byte(result.Stdout), 0o600); err != nil {
		return fmt.Errorf("failed to write known hosts file %q: %w", path, err)
	}
	return nil
}

func (m *manager) runGit(ctx context.Context, dir, gitSSH string, args ...string) error {
	result, err := m.runner.Run(ctx, process.Command{
		Name: "git",
		Args: args,
		Dir:  dir,
		Env:  []string{"GIT_SSH_COMMAND=" + gitSSH},
	})
	if err != nil {
		return err
	}
	if result.ExitCode != 0 {
		return fmt.Errorf("git %s exited with code %d: %s", strings.Join(args, " "), result.ExitCode, process.Output(result))
	}
	return nil
}

func workspaceReady(dir string) bool {
	if _, err := os.Stat(filepath.Join(dir, "terraplane.yaml")); err != nil {
		return false
	}
	if _, err := os.Stat(filepath.Join(dir, ".git")); err != nil {
		return false
	}
	return true
}

var pathSlug = strings.NewReplacer("/", "-", `\`, "-")

func workspaceDirName(repo, revision, stack string) string {
	return fmt.Sprintf(
		"terraplane-workspace-%s-%s-%s",
		pathSlug.Replace(repo),
		pathSlug.Replace(revision),
		pathSlug.Replace(stack),
	)
}

func (m *manager) pruneStaleWorkspaces(root *os.Root, repo, stack, keepDirName string) {
	prefix := fmt.Sprintf("terraplane-workspace-%s-", pathSlug.Replace(repo))
	suffix := fmt.Sprintf("-%s", pathSlug.Replace(stack))

	dir, err := root.Open(".")
	if err != nil {
		m.logger.Error("Failed to open work directory for pruning", "error", err)
		return
	}
	defer func() { _ = dir.Close() }()

	entries, err := dir.ReadDir(-1)
	if err != nil {
		m.logger.Error("Failed to list workspaces for pruning", "error", err)
		return
	}

	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		name := entry.Name()
		if name == keepDirName {
			continue
		}
		if !strings.HasPrefix(name, prefix) || !strings.HasSuffix(name, suffix) {
			continue
		}

		m.logger.Info("Removing stale workspace", "path", filepath.Join(m.workDir, name))
		if err := root.RemoveAll(name); err != nil {
			m.logger.Error("Failed to remove stale workspace", "name", name, "error", err)
		}
	}
}

type sshCloneTarget struct {
	raw  string
	host string
	port string
}

var (
	sshCloneHost    = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9.-]*[A-Za-z0-9])?$`)
	sshCloneUser    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)
	scpLikeCloneURL = regexp.MustCompile(`^([A-Za-z0-9][A-Za-z0-9._-]*)@([A-Za-z0-9](?:[A-Za-z0-9.-]*[A-Za-z0-9])?):(.+)$`)
)

func parseSSHCloneURL(raw string) (sshCloneTarget, error) {
	if raw == "" {
		return sshCloneTarget{}, fmt.Errorf("repository SSH clone URL is required")
	}
	if len(raw) > 4096 {
		return sshCloneTarget{}, fmt.Errorf("repository SSH clone URL exceeds 4096 bytes")
	}
	if strings.IndexFunc(raw, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) >= 0 {
		return sshCloneTarget{}, fmt.Errorf("repository SSH clone URL contains whitespace or control characters")
	}
	if match := scpLikeCloneURL.FindStringSubmatch(raw); match != nil {
		return sshCloneTarget{raw: raw, host: match[2]}, nil
	}

	parsed, err := url.Parse(raw)
	if err != nil || parsed.Scheme != "ssh" || parsed.Hostname() == "" || parsed.User == nil || parsed.User.Username() == "" || parsed.Path == "" || parsed.Path == "/" || parsed.RawQuery != "" || parsed.Fragment != "" {
		return sshCloneTarget{}, fmt.Errorf("repository clone URL must be a valid SSH URL")
	}
	if _, hasPassword := parsed.User.Password(); hasPassword {
		return sshCloneTarget{}, fmt.Errorf("repository SSH clone URL must not contain a password")
	}
	if !sshCloneHost.MatchString(parsed.Hostname()) || !sshCloneUser.MatchString(parsed.User.Username()) {
		return sshCloneTarget{}, fmt.Errorf("repository SSH clone URL contains an invalid host or user")
	}
	port := parsed.Port()
	if port != "" {
		value, err := strconv.Atoi(port)
		if err != nil || value < 1 || value > 65535 {
			return sshCloneTarget{}, fmt.Errorf("repository SSH clone URL has an invalid port")
		}
	}
	return sshCloneTarget{raw: raw, host: parsed.Hostname(), port: port}, nil
}

func (m *manager) RemoveWorkspace(ctx context.Context, path string) error {
	if path == "" {
		return nil
	}
	err := os.RemoveAll(path)
	if err != nil {
		return fmt.Errorf("failed to remove workspace: %w", err)
	}
	return nil
}
