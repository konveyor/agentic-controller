package git

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-git/go-git/v5/plumbing/transport"
	gitssh "github.com/go-git/go-git/v5/plumbing/transport/ssh"
	cryptossh "golang.org/x/crypto/ssh"
)

// SSH remotes reach go-git's ssh transport, which accepts only its own
// AuthMethod. Before the harness learned to build one, every SSH clone
// died with transport.ErrInvalidAuthMethod — a message naming neither
// SSH nor the Hub identity that was missing a key. These tests pin the
// behaviour on both sides of that fix.
//
// They are offline: the no-key cases fail while building the auth
// method, and the key-bearing case points at a closed local port, so no
// name is resolved and no remote is contacted.

const sshRepoURL = "ssh://git@git-ssh.example.com:443/acme/app.git"

// scpStyleRepoURL is the other spelling of the same thing
// (git@host:path), which go-git parses into the same ssh transport.
const scpStyleRepoURL = "git@git-ssh.example.com:acme/app.git"

// closedPortSSHURL resolves nothing: 127.0.0.1:1 refuses immediately.
const closedPortSSHURL = "ssh://git@127.0.0.1:1/acme/app.git"

// An SSH remote whose identity carries no key now fails by name, and
// before the clone opens a socket.
func TestCloneSSHURLWithoutKeyNamesTheIdentity(t *testing.T) {
	for _, url := range []string{sshRepoURL, scpStyleRepoURL} {
		t.Run(url, func(t *testing.T) {
			cred := &Credentials{RepoURL: url, Username: "u", Token: "t", IdentityName: "http-only"}

			_, err := Clone(context.Background(), cred, filepath.Join(t.TempDir(), "repo"))
			if !errors.Is(err, ErrSSHKeyRequired) {
				t.Fatalf("Clone error = %v, want ErrSSHKeyRequired", err)
			}
			if errors.Is(err, transport.ErrInvalidAuthMethod) {
				t.Error("regression: SSH clone is back to reporting invalid auth method")
			}
		})
	}
}

// Anonymous SSH used to fail complaining about a missing SSH agent,
// which is not something an operator can act on. There is no anonymous
// SSH; the run needs an identity with a key.
func TestCloneSSHURLAnonymousNamesTheMissingKey(t *testing.T) {
	t.Setenv("SSH_AUTH_SOCK", "")
	cred := &Credentials{RepoURL: sshRepoURL}

	_, err := Clone(context.Background(), cred, filepath.Join(t.TempDir(), "repo"))
	if !errors.Is(err, ErrSSHKeyRequired) {
		t.Fatalf("Clone error = %v, want ErrSSHKeyRequired", err)
	}
}

// With a key, the clone gets past auth-method selection and fails at the
// network instead — which is the whole point of the fix. Nothing here
// asserts a successful clone; that is what the live cluster run proves.
func TestCloneSSHURLWithKeyReachesTheNetwork(t *testing.T) {
	cred := &Credentials{RepoURL: closedPortSSHURL, PrivateKey: testPrivateKey(t), IdentityName: "ssh"}

	_, err := Clone(context.Background(), cred, filepath.Join(t.TempDir(), "repo"))
	if err == nil {
		t.Fatal("Clone against a closed port should fail")
	}
	if errors.Is(err, transport.ErrInvalidAuthMethod) {
		t.Fatalf("regression: auth method still rejected by the ssh transport: %v", err)
	}
	if errors.Is(err, ErrSSHKeyRequired) {
		t.Fatalf("a key was supplied but Clone reported it missing: %v", err)
	}
}

// GIT_SSH_COMMAND was the proposed workaround. It is an instruction to
// the git CLI, and the harness never runs the git CLI — go-git builds
// the SSH connection itself. Setting it changes nothing, which is why
// the fix had to be in the harness.
func TestGitSSHCommandIsIgnored(t *testing.T) {
	cred := &Credentials{RepoURL: closedPortSSHURL, PrivateKey: testPrivateKey(t), IdentityName: "ssh"}

	first, _ := Clone(context.Background(), cred, filepath.Join(t.TempDir(), "repo"))
	_ = first

	before := cloneErr(t, cred)
	t.Setenv("GIT_SSH_COMMAND",
		`ssh -i /tmp/id -o ProxyCommand='openssl s_client -quiet -connect %h:443 -servername %h'`)
	after := cloneErr(t, cred)

	if before != after {
		t.Errorf("GIT_SSH_COMMAND changed the outcome:\n before = %s\n after  = %s", before, after)
	}
}

func cloneErr(t *testing.T, cred *Credentials) string {
	t.Helper()
	_, err := Clone(context.Background(), cred, filepath.Join(t.TempDir(), "repo"))
	if err == nil {
		t.Fatal("expected Clone to fail")
	}
	return err.Error()
}

// A missing key makes the pre-flight inconclusive rather than a
// refusal: the run is killed by the clone, which runs first and now
// reports the real reason.
func TestCheckWriteAccessSSHWithoutKeyIsInconclusive(t *testing.T) {
	cred := &Credentials{RepoURL: sshRepoURL, Username: "u", Token: "t", IdentityName: "http-only"}

	err := CheckWriteAccess(context.Background(), cred)
	if !errors.Is(err, ErrWriteAccessUnknown) {
		t.Errorf("error = %v, want ErrWriteAccessUnknown", err)
	}
	if errors.Is(err, ErrNoWriteAccess) {
		t.Error("a missing key is not the server refusing a credential")
	}
}

// A host that drops the SYN must not hang the run. go-git dials on
// context.Background() with no deadline of its own, so without the
// timeout the harness installs, Clone never returns — which is exactly
// what a cluster with no outbound port 22 produces.
//
// 203.0.113.0/24 is TEST-NET-3 (RFC 5737): reserved for documentation
// and not routed, so the connection attempt is dropped rather than
// refused.
func TestCloneSSHURLTimesOutOnBlackholedHost(t *testing.T) {
	oldDial, oldSetup := sshDialTimeout, sshSetupTimeout
	sshDialTimeout, sshSetupTimeout = 2*time.Second, 2*time.Second
	t.Cleanup(func() { sshDialTimeout, sshSetupTimeout = oldDial, oldSetup })

	cred := &Credentials{
		RepoURL:      "ssh://git@203.0.113.1:22/acme/app.git",
		PrivateKey:   testPrivateKey(t),
		IdentityName: "ssh",
	}

	done := make(chan error, 1)
	start := time.Now()
	go func() {
		_, err := Clone(context.Background(), cred, filepath.Join(t.TempDir(), "repo"))
		done <- err
	}()

	select {
	case err := <-done:
		if err == nil {
			t.Fatal("Clone to a blackholed host should fail")
		}
		if elapsed := time.Since(start); elapsed > 20*time.Second {
			t.Errorf("Clone took %s; the dial timeout did not apply", elapsed)
		}
	case <-time.After(25 * time.Second):
		t.Fatal("Clone hung: the SSH dial timeout is not being applied")
	}
}

// A server that accepts TCP and then says nothing must not stall the
// run. go-git's ssh.ClientConfig.Timeout covers the dial only, and it
// calls ssh.NewClientConn without a deadline, so nothing below the
// harness bounds the handshake.
func TestCloneSSHURLBoundsStalledHandshake(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	// Accept and hold the connection open without ever sending the SSH
	// identification string.
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			t.Cleanup(func() { _ = conn.Close() })
		}
	}()

	oldSetup := sshSetupTimeout
	sshSetupTimeout = 2 * time.Second
	t.Cleanup(func() { sshSetupTimeout = oldSetup })

	cred := &Credentials{
		RepoURL:      "ssh://git@" + ln.Addr().String() + "/acme/app.git",
		PrivateKey:   testPrivateKey(t),
		IdentityName: "ssh",
	}

	done := make(chan error, 1)
	start := time.Now()
	go func() {
		_, err := Clone(context.Background(), cred, filepath.Join(t.TempDir(), "repo"))
		done <- err
	}()

	select {
	case err := <-done:
		if err == nil {
			t.Fatal("Clone against a silent server should fail")
		}
		if elapsed := time.Since(start); elapsed > 20*time.Second {
			t.Errorf("Clone took %s; the handshake was not bounded", elapsed)
		}
	case <-time.After(25 * time.Second):
		t.Fatal("Clone hung: the SSH handshake is not bounded")
	}
}

// known_hosts pins a key type per host. go-git derives the matching
// signature algorithms only when it installs its own callback; with
// ours it leaves HostKeyAlgorithms empty, and x/crypto's default order
// would then negotiate whichever type it ranks first. A host pinned
// with any other type is rejected as unknown.
func TestAuthPinsHostKeyAlgorithmsFromKnownHosts(t *testing.T) {
	kh := writeKnownHosts(t, map[string]string{"github.com:22": "ssh-ed25519"})
	t.Setenv(knownHostsEnv, kh)

	cred := &Credentials{
		RepoURL:      "git@github.com:acme/app.git",
		PrivateKey:   testPrivateKey(t),
		IdentityName: "ssh",
	}
	auth, err := cred.Auth()
	if err != nil {
		t.Fatalf("Auth() error = %v", err)
	}
	cfg, err := auth.(gitssh.AuthMethod).ClientConfig()
	if err != nil {
		t.Fatalf("ClientConfig() error = %v", err)
	}
	if len(cfg.HostKeyAlgorithms) == 0 {
		t.Fatal("HostKeyAlgorithms is empty; a pinned non-default key type would be rejected")
	}
	for _, a := range cfg.HostKeyAlgorithms {
		if strings.Contains(a, "ed25519") {
			return
		}
	}
	t.Errorf("HostKeyAlgorithms = %v, want the pinned ed25519 type", cfg.HostKeyAlgorithms)
}

// Every trust file is read, not just the first that exists: a host
// trusted only in the second file must still verify.
func TestKnownHostsReadsEveryConfiguredFile(t *testing.T) {
	first := writeKnownHosts(t, map[string]string{"hosta.example.com:22": "ssh-ed25519"})
	second := writeKnownHosts(t, map[string]string{"hostb.example.com:22": "ssh-ed25519"})
	t.Setenv(knownHostsEnv, first+string(filepath.ListSeparator)+second)

	_, algos, err := hostKeyPolicy("hostb.example.com:22")
	if err != nil {
		t.Fatalf("hostKeyPolicy() error = %v", err)
	}
	if len(algos) == 0 {
		t.Error("host from the second trust file is not trusted; only the first file was read")
	}
}

// A trust file that exists but cannot be read is a misconfiguration.
// Treating the error as absence would silently drop the run to no host
// key verification at all.
func TestKnownHostsUnreadableFileIsAnErrorNotAbsence(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("running as root: permission bits are not enforced")
	}
	dir := t.TempDir()
	locked := filepath.Join(dir, "locked")
	if err := os.Mkdir(locked, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(locked, "known_hosts")
	if err := os.WriteFile(path, []byte("# empty\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(locked, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o700) })

	t.Setenv(knownHostsEnv, path)
	if _, err := knownHostsFiles(); err == nil {
		t.Fatal("an unreadable known_hosts must be an error, not treated as absent")
	}
}

// An explicitly configured path that does not exist must fail rather
// than fall back: the operator who set it ruled that outcome out.
func TestKnownHostsConfiguredButMissingIsAnError(t *testing.T) {
	t.Setenv(knownHostsEnv, filepath.Join(t.TempDir(), "absent"))
	if _, err := knownHostsFiles(); err == nil {
		t.Fatal("a configured but missing known_hosts must be an error")
	}
}

// writeKnownHosts creates a known_hosts file pinning a freshly
// generated key of the named type for each host.
func writeKnownHosts(t *testing.T, hosts map[string]string) string {
	t.Helper()
	var b strings.Builder
	for hostPort := range hosts {
		pub, _, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		sshPub, err := cryptossh.NewPublicKey(pub)
		if err != nil {
			t.Fatal(err)
		}
		host, port, err := net.SplitHostPort(hostPort)
		if err != nil {
			t.Fatal(err)
		}
		pattern := host
		if port != "22" {
			pattern = "[" + host + "]:" + port
		}
		b.WriteString(pattern + " " + string(cryptossh.MarshalAuthorizedKey(sshPub)))
	}
	path := filepath.Join(t.TempDir(), "known_hosts")
	if err := os.WriteFile(path, []byte(b.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// closedPort returns a port with nothing listening on it.
func closedPort(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	return addr
}

// The probe must take the same route to the server that the clone will.
// A deployment reaching its forge through a SOCKS proxy would otherwise
// see the probe fail on a direct dial while the clone behind it worked
// — a pre-flight rejecting a remote that is perfectly reachable.
func TestProbeDialHonoursEndpointProxy(t *testing.T) {
	// A live listener at the target address: a direct dial would
	// succeed, so only consulting the proxy can make this fail.
	target, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = target.Close() })

	ep, err := transport.NewEndpoint("ssh://git@example.com:22/acme/app.git")
	if err != nil {
		t.Fatal(err)
	}
	ep.Proxy.URL = "socks5://" + closedPort(t)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	conn, err := dialSSH(ctx, ep, target.Addr().String())
	if err == nil {
		_ = conn.Close()
		t.Fatal("dialSSH reached the target directly, bypassing the configured proxy")
	}
}

// The ordinary case must keep working: with no proxy configured the
// probe connects straight to the host.
func TestProbeDialConnectsDirectlyWithoutProxy(t *testing.T) {
	target, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = target.Close() })

	ep, err := transport.NewEndpoint("ssh://git@example.com:22/acme/app.git")
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	conn, err := dialSSH(ctx, ep, target.Addr().String())
	if err != nil {
		t.Fatalf("dialSSH() error = %v, want a direct connection", err)
	}
	_ = conn.Close()
}

// stubSSHConfig stands in for the system ssh_config that go-git's
// DefaultSSHConfig reads, so destination resolution is deterministic in
// tests regardless of what the developer's own ~/.ssh/config contains.
type stubSSHConfig struct{ hostname, port string }

func (s stubSSHConfig) Get(alias, key string) string {
	switch key {
	case "Hostname":
		return s.hostname
	case "Port":
		return s.port
	}
	return ""
}

// installSSHConfig swaps go-git's DefaultSSHConfig for the duration of
// the test. Both the harness's own resolution and go-git's dial read
// the same variable, so stubbing it moves both together.
func installSSHConfig(t *testing.T, cfg stubSSHConfig) {
	t.Helper()
	orig := gitssh.DefaultSSHConfig
	gitssh.DefaultSSHConfig = cfg
	t.Cleanup(func() { gitssh.DefaultSSHConfig = orig })
}

// The probe and the host key pinning must resolve the URL through
// ssh_config the way go-git's dial does. go-git maps Hostname and Port
// through DefaultSSHConfig before connecting — the standard workaround
// for blocked port 22 — so anything that predicts the connection from
// the bare URL describes a server the clone never talks to. A probe
// that dials the URL's host while the clone dials the mapped one fails
// a repository the clone can reach.
func TestProbeUsesSSHConfigDestination(t *testing.T) {
	installSSHConfig(t, stubSSHConfig{}) // no mapping: deterministic base

	target, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = target.Close() })

	reached := make(chan struct{}, 1)
	go func() {
		for {
			conn, err := target.Accept()
			if err != nil {
				return
			}
			select {
			case reached <- struct{}{}:
			default:
			}
			_ = conn.Close() // no SSH server; the probe will fail past routing
		}
	}()

	// Map a public-looking host onto the local listener, as an image
	// shipping an ssh_config for a port-22-blocked network would.
	port := strconv.Itoa(target.Addr().(*net.TCPAddr).Port)
	installSSHConfig(t, stubSSHConfig{hostname: "127.0.0.1", port: port})

	cred := &Credentials{
		RepoURL:      "ssh://git@forge.example.com/acme/app.git",
		PrivateKey:   testPrivateKey(t),
		IdentityName: "ssh",
	}

	err = probeSSHSetup(context.Background(), cred)
	if err == nil {
		t.Fatal("probe should fail: the mapped target runs no SSH server")
	}
	if !strings.Contains(err.Error(), target.Addr().String()) {
		t.Errorf("probe error = %q; it should name the mapped address %s, "+
			"not the URL's host", err, target.Addr())
	}

	select {
	case <-reached:
	default:
		t.Fatal("probe never reached the ssh_config-mapped destination")
	}
}

// Host key pins are keyed by the address actually connected to, which
// after ssh_config mapping is not the URL's host. A pin registered
// under the URL host would never match, and the algorithms list would
// come back empty — the failure the first review round fixed for the
// unmapped case.
func TestHostKeyPinUsesSSHConfigDestination(t *testing.T) {
	installSSHConfig(t, stubSSHConfig{}) // no mapping: deterministic base

	hostPub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	sshPub, err := cryptossh.NewPublicKey(hostPub)
	if err != nil {
		t.Fatal(err)
	}

	// Pin the key under an address on a port nothing listens on: the
	// lookup is by name, so the pin is found without a connection.
	pinned := "[127.0.0.1]:2222"
	kh := filepath.Join(t.TempDir(), "known_hosts")
	entry := pinned + " " + string(cryptossh.MarshalAuthorizedKey(sshPub))
	if err := os.WriteFile(kh, []byte(entry), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(knownHostsEnv, kh)

	installSSHConfig(t, stubSSHConfig{hostname: "127.0.0.1", port: "2222"})

	cred := &Credentials{
		RepoURL:      "ssh://git@forge.example.com/acme/app.git",
		PrivateKey:   testPrivateKey(t),
		IdentityName: "ssh",
	}
	auth, err := cred.Auth()
	if err != nil {
		t.Fatalf("Auth() error = %v", err)
	}
	cfg, err := auth.(gitssh.AuthMethod).ClientConfig()
	if err != nil {
		t.Fatalf("ClientConfig() error = %v", err)
	}
	if len(cfg.HostKeyAlgorithms) == 0 {
		t.Fatal("HostKeyAlgorithms is empty; the pin was looked up under " +
			"the URL host instead of the ssh_config-mapped address")
	}
}

// The probe passing is not the end of the story: the clone opens its
// own connection afterwards, and a server need not behave the same way
// twice. This one completes the probe's handshake and then goes silent
// on the clone's connection — the case the transport-level bound exists
// for. Without it, the clone blocks in the handshake with nothing to
// interrupt it, which is what review reproduced.
func TestCloneHandshakeBoundedAfterProbePasses(t *testing.T) {
	installSSHConfig(t, stubSSHConfig{}) // no mapping: deterministic base

	_, hostPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	hostSigner, err := cryptossh.NewSignerFromKey(hostPriv)
	if err != nil {
		t.Fatal(err)
	}

	// Pin the server's host key so the probe completes verification.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	addr := "[127.0.0.1]:" + strconv.Itoa(ln.Addr().(*net.TCPAddr).Port)
	hostPub, err := cryptossh.NewPublicKey(hostPriv.Public())
	if err != nil {
		t.Fatal(err)
	}
	kh := filepath.Join(t.TempDir(), "known_hosts")
	entry := addr + " " + string(cryptossh.MarshalAuthorizedKey(hostPub))
	if err := os.WriteFile(kh, []byte(entry), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(knownHostsEnv, kh)

	var conns atomic.Int32
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			if conns.Add(1) == 1 {
				go serveSSHHandshake(conn, hostSigner)
				continue
			}
			// Every later connection: accept and say nothing. Held
			// open until the test process exits; the client side has
			// no deadline of its own below the harness.
			go func(c net.Conn) {
				_, _ = io.Copy(io.Discard, c)
			}(conn)
		}
	}()

	oldDial, oldSetup := sshDialTimeout, sshSetupTimeout
	sshDialTimeout, sshSetupTimeout = 8*time.Second, 500*time.Millisecond
	t.Cleanup(func() { sshDialTimeout, sshSetupTimeout = oldDial, oldSetup })

	restoreLimiter := LimitSSHHandshake()
	t.Cleanup(restoreLimiter)

	cred := &Credentials{
		RepoURL:      "ssh://git@127.0.0.1:" + strconv.Itoa(ln.Addr().(*net.TCPAddr).Port) + "/acme/app.git",
		PrivateKey:   testPrivateKey(t),
		IdentityName: "ssh",
	}

	done := make(chan error, 1)
	start := time.Now()
	go func() {
		_, err := Clone(context.Background(), cred, filepath.Join(t.TempDir(), "repo"))
		done <- err
	}()

	select {
	case err := <-done:
		if err == nil {
			t.Fatal("Clone should fail: the clone's own connection gets no SSH handshake")
		}
		if !strings.Contains(err.Error(), "did not complete within") {
			t.Fatalf("Clone error = %v; want the setup bound to fire", err)
		}
		if elapsed := time.Since(start); elapsed > 20*time.Second {
			t.Errorf("Clone took %s; the handshake bound did not apply", elapsed)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("Clone hung: the handshake after the probe is not bounded")
	}
}

// serveSSHHandshake completes a server-side SSH handshake on conn and
// then holds the connection open, rejecting channels, until the client
// goes away.
func serveSSHHandshake(conn net.Conn, hostSigner cryptossh.Signer) {
	defer func() { _ = conn.Close() }()
	cfg := &cryptossh.ServerConfig{
		PublicKeyCallback: func(cryptossh.ConnMetadata, cryptossh.PublicKey) (*cryptossh.Permissions, error) {
			return nil, nil
		},
	}
	cfg.AddHostKey(hostSigner)
	sconn, chans, reqs, err := cryptossh.NewServerConn(conn, cfg)
	if err != nil {
		return
	}
	defer func() { _ = sconn.Close() }()
	go cryptossh.DiscardRequests(reqs)
	for ch := range chans {
		_ = ch.Reject(cryptossh.Prohibited, "")
	}
}
