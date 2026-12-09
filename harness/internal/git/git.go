package git

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	gogit "github.com/go-git/go-git/v5"
	gogitcfg "github.com/go-git/go-git/v5/config"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/plumbing/transport"
	"github.com/go-git/go-git/v5/plumbing/transport/client"
	gitssh "github.com/go-git/go-git/v5/plumbing/transport/ssh"
	cryptossh "golang.org/x/crypto/ssh"
	xproxy "golang.org/x/net/proxy"

	"github.com/konveyor/migration-harness/internal/logging"
)

func isChildOf(path, root string) bool {
	rel, err := filepath.Rel(root, path)
	return err == nil && rel != "." && !strings.HasPrefix(rel, "..")
}

// sshSetupTimeout bounds SSH connection setup: the TCP dial and the
// handshake that follows it. A var, not a const, so a test can shorten
// it.
var sshSetupTimeout = 30 * time.Second

// probeSSHSetup proves an SSH remote completes connection setup within
// a bound, on its own short-lived connection.
//
// go-git applies ssh.ClientConfig.Timeout to the TCP dial alone —
// x/crypto documents it as "the maximum amount of time for the TCP
// connection to establish" — and then hands the connection to
// ssh.NewClientConn, which sets no deadline of its own. A server that
// accepts TCP and never sends an SSH identification string, such as a
// misconfigured load balancer or a route expecting TLS, therefore
// stalls the handshake with nothing to interrupt it.
//
// Wrapping the clone itself in a timeout is not the answer: that would
// cap the transfer too, and a large repository is legitimately slow. So
// setup alone is proved here, on a connection closed as soon as it
// succeeds, before the real operation starts. It also means a rejected
// key is reported as such instead of as a clone failure.
func probeSSHSetup(ctx context.Context, cred *Credentials) error {
	ep, err := transport.NewEndpoint(cred.RepoURL)
	if err != nil {
		return fmt.Errorf("parse repository URL %q: %w", cred.RepoURL, err)
	}
	auth, err := cred.Auth()
	if err != nil {
		return err
	}
	sshAuth, ok := auth.(gitssh.AuthMethod)
	if !ok {
		// Not an SSH remote after all; nothing to prove.
		return nil
	}
	cfg, err := sshAuth.ClientConfig()
	if err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(ctx, sshSetupTimeout)
	defer cancel()

	addr := effectiveHostWithPort(ep)
	conn, err := dialSSH(ctx, ep, addr)
	if err != nil {
		return fmt.Errorf("connect %s: %w", addr, err)
	}
	defer func() { _ = conn.Close() }()

	// The deadline, not the context, is what bounds the handshake:
	// NewClientConn does not take a context and will not observe
	// cancellation.
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}

	client, chans, reqs, err := cryptossh.NewClientConn(conn, addr, cfg)
	if err != nil {
		return fmt.Errorf("ssh handshake with %s: %w", addr, err)
	}
	go cryptossh.DiscardRequests(reqs)
	go func() {
		for ch := range chans {
			_ = ch.Reject(cryptossh.Prohibited, "")
		}
	}()
	return client.Close()
}

// dialSSH opens the probe's connection by the same route go-git's ssh
// transport would take, so the probe cannot fail a clone that would
// have succeeded.
//
// That route is not always a direct dial. go-git uses the endpoint's
// explicit proxy when one is set, and otherwise x/net's proxy.Dial,
// which reads ALL_PROXY and NO_PROXY from the environment. A
// deployment that reaches its forge through a SOCKS proxy — the
// environment this product is built for — would see a direct dial fail
// while the clone behind it worked, which is the worst way for a
// pre-flight to be wrong.
func dialSSH(ctx context.Context, ep *transport.Endpoint, addr string) (net.Conn, error) {
	if ep.Proxy.URL == "" {
		return xproxy.Dial(ctx, "tcp", addr)
	}

	proxyURL, err := ep.Proxy.FullURL()
	if err != nil {
		return nil, fmt.Errorf("parse proxy: %w", err)
	}
	dialer, err := xproxy.FromURL(proxyURL, xproxy.Direct)
	if err != nil {
		return nil, fmt.Errorf("proxy %s: %w", proxyURL.Scheme, err)
	}
	ctxDialer, ok := dialer.(xproxy.ContextDialer)
	if !ok {
		// Same refusal go-git makes rather than dialling around the
		// proxy: reaching the host by a route the clone will not use
		// proves nothing.
		return nil, fmt.Errorf("proxy dialer for %s does not support contexts", proxyURL.Scheme)
	}
	return ctxDialer.DialContext(ctx, "tcp", addr)
}

// LimitSSHHandshake bounds SSH connection setup — the TCP dial and the
// handshake — for every go-git operation, and returns a function that
// removes the bound again. Call once at startup, before any Git
// goroutines, as ConfigureProxy is.
//
// The probe above proves setup on its own connection, but the operation
// then opens a fresh one, and a server need not behave the same way
// twice: one that answers the probe and then accepts the clone's
// connection without sending an SSH identification string stalls the
// run again. Pushes and watcher pushes open their own connections too.
//
// The bound is applied where those connections are actually made.
// go-git's ssh transport dials and handshakes inside session creation —
// the runner's Command runs connect() before the session is returned —
// so wrapping NewUploadPackSession and NewReceivePackSession bounds
// setup for every consumer of the protocol, and only setup: once the
// session exists, the transfer proceeds without a deadline, exactly as
// it must, because a large repository is legitimately slow. There is
// nothing to clear after the handshake; the deadline never covers it.
//
// go-git offers no hook to put a deadline on the connection itself —
// dial is unexported and ssh.ClientConfig.Timeout covers the TCP dial
// only — so the session creation runs under a timer instead. On
// timeout, the goroutine holding the half-open connection remains
// until the server or the OS closes it; x/net's own proxy dialer makes
// the same tradeoff and documents the same caveat. When the session
// does eventually materialize, a reaper closes it, so nothing leaks
// past the connection's own lifetime.
func LimitSSHHandshake() func() {
	old := client.Protocols["ssh"]
	if old == nil {
		return func() {}
	}
	client.InstallProtocol("ssh", &sshHandshakeLimiter{inner: old})
	return func() { client.InstallProtocol("ssh", old) }
}

// sshHandshakeLimiter wraps the installed SSH transport so that session
// creation — dial plus handshake — cannot run unbounded.
type sshHandshakeLimiter struct {
	inner transport.Transport
}

func (l *sshHandshakeLimiter) NewUploadPackSession(
	ep *transport.Endpoint, auth transport.AuthMethod,
) (transport.UploadPackSession, error) {
	return boundedSession(func() (transport.UploadPackSession, error) {
		return l.inner.NewUploadPackSession(ep, auth)
	}, ep)
}

func (l *sshHandshakeLimiter) NewReceivePackSession(
	ep *transport.Endpoint, auth transport.AuthMethod,
) (transport.ReceivePackSession, error) {
	return boundedSession(func() (transport.ReceivePackSession, error) {
		return l.inner.NewReceivePackSession(ep, auth)
	}, ep)
}

// boundedSession runs open under the setup timeout. It is generic over
// the two session interfaces, which share no common supertype.
func boundedSession[T any](open func() (T, error), ep *transport.Endpoint) (T, error) {
	type outcome struct {
		session T
		err     error
	}
	done := make(chan outcome, 1)
	go func() {
		session, err := open()
		done <- outcome{session, err}
	}()

	timer := time.NewTimer(sshSetupTimeout)
	defer timer.Stop()
	select {
	case r := <-done:
		return r.session, r.err
	case <-timer.C:
		// If the session ever does appear, close it: a session the run
		// has already given up on must not sit on the remote holding a
		// connection it will never use.
		go func() {
			r := <-done
			if c, ok := any(r.session).(io.Closer); ok && r.err == nil {
				_ = c.Close()
			}
		}()
		var zero T
		return zero, fmt.Errorf(
			"ssh connection setup for %s did not complete within %s",
			ep.String(), sshSetupTimeout)
	}
}

func Clone(ctx context.Context, cred *Credentials, destDir string) (*gogit.Repository, error) {
	// Before the destination is cleared: an unreachable remote should
	// not cost the caller the directory it asked to clone into.
	if cred.IsSSH() {
		if err := probeSSHSetup(ctx, cred); err != nil {
			return nil, fmt.Errorf("clone %s: %w", cred.RepoURL, err)
		}
	}

	destDir, err := filepath.Abs(destDir)
	if err != nil {
		return nil, fmt.Errorf("resolve destination: %w", err)
	}

	if _, err := os.Stat(destDir); err == nil {
		if !isChildOf(destDir, "/workspace") && !isChildOf(destDir, os.TempDir()) {
			return nil, fmt.Errorf("refusing to remove %s: not under /workspace or temp", destDir)
		}
		if err := os.RemoveAll(destDir); err != nil {
			return nil, fmt.Errorf("remove %s: %w", destDir, err)
		}
	}

	auth, err := cred.Auth()
	if err != nil {
		return nil, fmt.Errorf("clone %s: %w", cred.RepoURL, err)
	}

	repo, err := gogit.PlainCloneContext(ctx, destDir, false, &gogit.CloneOptions{
		URL:  cred.RepoURL,
		Auth: auth,
	})
	if err != nil {
		return nil, fmt.Errorf("clone %s: %w", cred.RepoURL, err)
	}
	return repo, nil
}

func StripCredentials(repo *gogit.Repository) error {
	remote, err := repo.Remote("origin")
	if err != nil {
		return fmt.Errorf("get remote origin: %w", err)
	}

	cfg := remote.Config()
	if len(cfg.URLs) == 0 {
		return nil
	}

	err = repo.DeleteRemote("origin")
	if err != nil {
		return fmt.Errorf("delete remote: %w", err)
	}

	bareURLs := make([]string, len(cfg.URLs))
	for i, u := range cfg.URLs {
		parsed, err := url.Parse(u)
		if err == nil && parsed.User != nil {
			parsed.User = nil
			bareURLs[i] = parsed.String()
		} else {
			bareURLs[i] = u
		}
	}

	_, err = repo.CreateRemote(&gogitcfg.RemoteConfig{
		Name: "origin",
		URLs: bareURLs,
	})
	if err != nil {
		return fmt.Errorf("recreate remote: %w", err)
	}

	return nil
}

// ConfigureAuthor sets the git commit identity (user.name / user.email)
// used for the agent's local commits. go-git derives both the author and
// the committer from these values.
func ConfigureAuthor(repo *gogit.Repository, name, email string) error {
	cfg, err := repo.Config()
	if err != nil {
		return fmt.Errorf("read config: %w", err)
	}
	cfg.User.Name = name
	cfg.User.Email = email
	return repo.SetConfig(cfg)
}

func CheckoutBranch(repo *gogit.Repository, branch string) error {
	localRef := plumbing.NewBranchReferenceName(branch)

	// Already on the requested branch — nothing to do.
	if head, err := repo.Head(); err == nil && head.Name() == localRef {
		return nil
	}

	wt, err := repo.Worktree()
	if err != nil {
		return fmt.Errorf("get worktree: %w", err)
	}

	remoteRef := plumbing.NewRemoteReferenceName("origin", branch)

	// If the remote tracking branch exists, create local branch from it.
	if hash, err := repo.ResolveRevision(plumbing.Revision(remoteRef)); err == nil {
		return wt.Checkout(&gogit.CheckoutOptions{
			Branch: localRef,
			Hash:   *hash,
			Create: true,
		})
	}

	// Otherwise create a new branch from HEAD.
	err = wt.Checkout(&gogit.CheckoutOptions{
		Branch: localRef,
		Create: true,
	})
	if err != nil {
		err = wt.Checkout(&gogit.CheckoutOptions{
			Branch: localRef,
		})
		if err != nil {
			return fmt.Errorf("checkout branch %s: %w", branch, err)
		}
	}
	return nil
}

// HeadSHA returns the hash of the current HEAD commit.
func HeadSHA(repo *gogit.Repository) (string, error) {
	head, err := repo.Head()
	if err != nil {
		return "", fmt.Errorf("resolve HEAD: %w", err)
	}
	return head.Hash().String(), nil
}

// FileChangedSince reports whether the worktree file at relPath differs
// from its content at baseSHA — created since the base, or different
// bytes, committed or not. A file absent from the worktree is not a
// change: there is nothing to read. An empty baseSHA fails open
// (changed), as Push does: an unknown base must never hide the run's
// own output.
func FileChangedSince(repo *gogit.Repository, baseSHA, relPath string) (bool, error) {
	wt, err := repo.Worktree()
	if err != nil {
		return false, fmt.Errorf("get worktree: %w", err)
	}
	current, err := os.ReadFile(filepath.Join(wt.Filesystem.Root(), relPath))
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read %s: %w", relPath, err)
	}
	if baseSHA == "" {
		return true, nil
	}

	commit, err := repo.CommitObject(plumbing.NewHash(baseSHA))
	if err != nil {
		return false, fmt.Errorf("resolve base commit %s: %w", baseSHA, err)
	}
	f, err := commit.File(relPath)
	if errors.Is(err, object.ErrFileNotFound) {
		return true, nil
	}
	if err != nil {
		return false, fmt.Errorf("read %s at %s: %w", relPath, baseSHA, err)
	}
	base, err := f.Contents()
	if err != nil {
		return false, fmt.Errorf("read %s at %s: %w", relPath, baseSHA, err)
	}
	return base != string(current), nil
}

// Push updates refs/heads/<branch> on origin. baseSHA is the commit the
// run started from (HEAD after clone/checkout): when HEAD still equals
// it the run produced no commits and the push is skipped, so no-op runs
// do not litter the remote with empty branches. An empty baseSHA
// disables the check — an unknown base must never block a push of real
// work. The returned bool is false only when the push was skipped, so
// callers can report the absence of results instead of claiming they
// landed on the branch.
func Push(ctx context.Context, cred *Credentials, repo *gogit.Repository, branch, baseSHA string) (bool, error) {
	// Not redundant with the NoErrAlreadyUpToDate swallow below: when the
	// remote branch does not exist yet, PushContext sends a create command
	// (ZeroHash → local HEAD) instead of reporting already-up-to-date, so
	// this guard is the only thing preventing empty branch creation.
	if baseSHA != "" {
		if head, err := repo.Head(); err == nil && head.Hash().String() == baseSHA {
			logging.Info("no commits produced; skipping push of %s", branch)
			return false, nil
		}
	}

	refSpec := gogitcfg.RefSpec(fmt.Sprintf("refs/heads/%s:refs/heads/%s", branch, branch))

	auth, err := cred.Auth()
	if err != nil {
		return false, fmt.Errorf("push %s: %w", branch, err)
	}

	err = repo.PushContext(ctx, &gogit.PushOptions{
		Auth:       auth,
		RemoteName: "origin",
		RefSpecs:   []gogitcfg.RefSpec{refSpec},
	})
	if err != nil && !errors.Is(err, gogit.NoErrAlreadyUpToDate) {
		return false, fmt.Errorf("push %s: %w", branch, err)
	}

	return true, nil
}
