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
	"sort"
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

// branchTip resolves refs/heads/<branch>, the ref Push sends to the
// remote. That is not the same thing as HEAD. The agent is free to
// change branches during a run — to park an experiment on a scratch
// branch, say — and when it does, HEAD's history is not the history
// that reaches the remote. Anything deciding or reporting on the push
// has to ask the branch.
func branchTip(repo *gogit.Repository, branch string) (plumbing.Hash, error) {
	ref, err := repo.Reference(plumbing.NewBranchReferenceName(branch), true)
	if err != nil {
		return plumbing.ZeroHash, fmt.Errorf("resolve branch %s: %w", branch, err)
	}
	return ref.Hash(), nil
}

// BranchTipSHA is branchTip for callers outside this package: the hash
// of refs/heads/<branch>, the commit Push will actually send. Anything
// reporting on the push — including the harness's own verification of
// the tree it is about to push — must compare against this and not
// HEAD.
func BranchTipSHA(repo *gogit.Repository, branch string) (string, error) {
	tip, err := branchTip(repo, branch)
	if err != nil {
		return "", err
	}
	return tip.String(), nil
}

// UncommittedPaths returns every worktree path whose content is not in the
// commit at HEAD: modified, staged, added or deleted tracked files, AND
// untracked files git is not ignoring.
//
// The untracked half matters as much as the tracked half. A build that
// succeeds in the working directory can be reading a source file the agent
// created and never committed, which the pushed commit does not contain, so
// a clean checkout of that commit does not compile. Anything comparing the
// working directory against the commit being pushed has to count those too.
//
// Ignored paths are excluded because git excludes them: go-git's Status
// honours .gitignore, so a project's build output (node_modules, target,
// dist) does not show up here, while a stray source file does.
func UncommittedPaths(repo *gogit.Repository) ([]string, error) {
	wt, err := repo.Worktree()
	if err != nil {
		return nil, fmt.Errorf("get worktree: %w", err)
	}
	st, err := wt.Status()
	if err != nil {
		return nil, fmt.Errorf("worktree status: %w", err)
	}
	paths := make([]string, 0, len(st))
	for path := range st {
		paths = append(paths, path)
	}
	sort.Strings(paths)
	return paths, nil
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

// commitsSinceMaxWalk bounds the history walk. A run produces tens of
// commits — the turn ceiling puts a couple of hundred at the very
// outside — so a base this far back is not on the branch's
// first-parent chain at all and the walk is on its way to the
// repository's root. The clone is full depth and these are decade-old
// applications, so that is tens of thousands of objects decoded to
// answer "unknown" anyway, on the exit path, for one word of rung text.
const commitsSinceMaxWalk = 5000

// CommitsSince counts the commits between baseSHA — the commit the run
// started from — and the tip of branch, i.e. how much work this run
// put on the branch it pushes. It walks first-parent history from the
// branch tip and stops at baseSHA; a merge brought in from elsewhere
// therefore counts as one commit, which is what a viewer reading
// "pushed 7 commits" means.
//
// It counts from the branch rather than from HEAD because the branch
// is what Push sends. An agent that commits to the branch and then
// moves off it leaves HEAD on a history the remote never receives, and
// counting that history reports commits nobody pushed (#281).
//
// An empty baseSHA means the starting point was never recorded, so
// nothing can be counted and the result is -1, not 0 — the difference
// between "no work" and "unknown" matters to the caller rendering it.
// A baseSHA that is not an ancestor of the branch tip (the agent
// rebased, reset, or merged from the other side, all of which it is
// free to do) also yields -1 rather than the whole branch's length,
// whether that is discovered at the root or at commitsSinceMaxWalk.
func CommitsSince(repo *gogit.Repository, branch, baseSHA string) (int, error) {
	return commitsSince(repo, branch, baseSHA, commitsSinceMaxWalk)
}

// commitsSince is CommitsSince with the walk bound injected, so a test
// can reach the cap without building commitsSinceMaxWalk commits.
func commitsSince(repo *gogit.Repository, branch, baseSHA string, maxWalk int) (int, error) {
	if baseSHA == "" {
		return -1, nil
	}
	tip, err := branchTip(repo, branch)
	if err != nil {
		return -1, err
	}
	base := plumbing.NewHash(baseSHA)
	n := 0
	for hash := tip; hash != base; {
		if n == maxWalk {
			// Same answer the root would give, reached without reading
			// the rest of the repository to get there.
			logging.Info("commit count: base %s not within %d commits of branch %s; not counting", baseSHA, maxWalk, branch)
			return -1, nil
		}
		commit, err := repo.CommitObject(hash)
		if err != nil {
			return -1, fmt.Errorf("walk history from %s: %w", hash, err)
		}
		n++
		if commit.NumParents() == 0 {
			// Walked to the root without meeting baseSHA.
			return -1, nil
		}
		hash = commit.ParentHashes[0]
	}
	return n, nil
}

// PushOutcome distinguishes the three ways a push can succeed. Two
// different questions are asked of one push and they have different
// answers: "did this run put anything on the branch" (skipped or not)
// is what the closing notices report, while "did the remote move just
// now" (advanced or not) is what a count of pushes means. Collapsing
// them into a bool makes one of the two wrong — a watcher push that
// finds nothing new is still a successful push, and the final push is
// routinely already-up-to-date because the watcher got there first.
type PushOutcome int

const (
	// PushSkipped means the run produced no commits, so nothing was
	// sent: HEAD is still the commit the run started from.
	PushSkipped PushOutcome = iota
	// PushUpToDate means the push reached the remote and the remote
	// already had every commit offered.
	PushUpToDate
	// PushAdvanced means the remote branch moved as a result.
	PushAdvanced
)

func (o PushOutcome) String() string {
	switch o {
	case PushSkipped:
		return "skipped"
	case PushUpToDate:
		return "already up to date"
	case PushAdvanced:
		return "advanced"
	}
	return "unknown"
}

// Push updates refs/heads/<branch> on origin. baseSHA is the commit the
// run started from (the branch tip after clone/checkout): when the
// branch still points at it the run produced nothing for the branch and
// the push is skipped, so no-op runs do not litter the remote with empty
// branches. An empty baseSHA disables the check — an unknown base must
// never block a push of real work.
//
// See PushOutcome for what the three results mean. Callers reporting
// whether results reached the branch want "not PushSkipped"; callers
// counting pushes want PushAdvanced alone.
func Push(ctx context.Context, cred *Credentials, repo *gogit.Repository, branch, baseSHA string) (PushOutcome, error) {
	// Not redundant with the NoErrAlreadyUpToDate swallow below: when the
	// remote branch does not exist yet, PushContext sends a create command
	// (ZeroHash → local branch tip) instead of reporting
	// already-up-to-date, so this guard is the only thing preventing empty
	// branch creation.
	if baseSHA != "" {
		// The question is about the branch, not about HEAD. An agent that
		// commits to the branch and then checks something else out leaves
		// HEAD saying nothing about what this run put on the branch, and
		// reading HEAD here gets it wrong both ways: it skips a push that
		// had real commits to send, and it sends one that had none. A
		// branch that will not resolve falls through to PushContext, which
		// reports the real problem (#281).
		if tip, err := branchTip(repo, branch); err == nil && tip.String() == baseSHA {
			logging.Info("no commits produced; skipping push of %s", branch)
			return PushSkipped, nil
		}
	}

	refSpec := gogitcfg.RefSpec(fmt.Sprintf("refs/heads/%s:refs/heads/%s", branch, branch))

	auth, err := cred.Auth()
	if err != nil {
		return PushSkipped, fmt.Errorf("push %s: %w", branch, err)
	}

	err = repo.PushContext(ctx, &gogit.PushOptions{
		Auth:       auth,
		RemoteName: "origin",
		RefSpecs:   []gogitcfg.RefSpec{refSpec},
	})
	// Already-up-to-date is a successful push of nothing: the watcher
	// fires on file activity, so most of its pushes find the remote
	// already holding every commit the agent has made so far.
	if errors.Is(err, gogit.NoErrAlreadyUpToDate) {
		return PushUpToDate, nil
	}
	if err != nil {
		return PushSkipped, fmt.Errorf("push %s: %w", branch, err)
	}

	return PushAdvanced, nil
}
