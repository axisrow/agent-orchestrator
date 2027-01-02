package externalauth

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"io"
	"net"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

// This test-only proof is an authenticated SSH connection observation, not an
// AO role, permission, action receipt, or grant. It never leaves this fixture.
type sshProofObservation struct {
	audience, peerFingerprint, serverFingerprint string
	sessionDigest                                [sha256.Size]byte
}

type sshProofOutcome struct {
	proof             *sshProofObservation
	offered, verified int
	err               error
}

const sshProofAudience = "ao-fixture-qa"

func sshProofSigner(t *testing.T) ssh.Signer {
	t.Helper()
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return signer
}

// An adversarial test client advertises the enrolled public key but signs
// the standard SSH authentication transcript with a different private key.
// The library must reject it even if PublicKeyCallback accepts the offer.
type sshProofWrongSigner struct {
	advertised ssh.PublicKey
	other      ssh.Signer
}

func (s sshProofWrongSigner) PublicKey() ssh.PublicKey { return s.advertised }
func (s sshProofWrongSigner) Sign(r io.Reader, data []byte) (*ssh.Signature, error) {
	return s.other.Sign(r, data)
}

// This signer stops after the server accepts the unsigned public-key query.
// No signed authentication request is emitted by the standard SSH client.
type sshProofQueryOnlySigner struct{ advertised ssh.PublicKey }

func (s sshProofQueryOnlySigner) PublicKey() ssh.PublicKey { return s.advertised }
func (s sshProofQueryOnlySigner) Sign(io.Reader, []byte) (*ssh.Signature, error) {
	return nil, errors.New("fixture intentionally stops before signing")
}

func sshProofServer(conn net.Conn, server ssh.Signer, enrolled ssh.PublicKey) (out sshProofOutcome) {
	defer conn.Close()
	cfg := &ssh.ServerConfig{
		MaxAuthTries:            1,
		PublicKeyAuthAlgorithms: []string{ssh.KeyAlgoED25519},
		PublicKeyCallback: func(meta ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			out.offered++
			if meta.User() != sshProofAudience || !bytes.Equal(key.Marshal(), enrolled.Marshal()) {
				return nil, errors.New("unknown fixture principal")
			}
			// This callback may be invoked by an unsigned key query.
			// Do not return or record any verified identity here.
			return &ssh.Permissions{}, nil
		},
		VerifiedPublicKeyCallback: func(meta ssh.ConnMetadata, key ssh.PublicKey, _ *ssh.Permissions, algorithm string) (*ssh.Permissions, error) {
			out.verified++
			if meta.User() != sshProofAudience || !bytes.Equal(key.Marshal(), enrolled.Marshal()) ||
				algorithm != ssh.KeyAlgoED25519 || len(meta.SessionID()) == 0 {
				return nil, errors.New("fixture proof incomplete")
			}
			// The standard library has verified the signed SSH session
			// transcript. Still wait for the full authenticated connection.
			return &ssh.Permissions{Extensions: map[string]string{"fixture-peer": ssh.FingerprintSHA256(key)}}, nil
		},
	}
	cfg.AddHostKey(server)
	authenticated, channels, requests, err := ssh.NewServerConn(conn, cfg)
	if err != nil {
		out.err = err
		return out
	}
	defer authenticated.Close()
	if out.verified != 1 || authenticated.User() != sshProofAudience || authenticated.Permissions == nil ||
		authenticated.Permissions.Extensions["fixture-peer"] != ssh.FingerprintSHA256(enrolled) ||
		len(authenticated.SessionID()) == 0 {
		out.err = errors.New("authenticated fixture identity absent")
		return out
	}
	out.proof = &sshProofObservation{
		audience:          authenticated.User(),
		peerFingerprint:   ssh.FingerprintSHA256(enrolled),
		serverFingerprint: ssh.FingerprintSHA256(server.PublicKey()),
		sessionDigest:     sha256.Sum256(authenticated.SessionID()),
	}

	// No shell, PTY, subsystems, forwarding, or service channel is provided.
	// Requests are rejected and no user-controlled command ever runs.
	requestsDone := make(chan struct{})
	go func() {
		defer close(requestsDone)
		ssh.DiscardRequests(requests)
	}()
	for channel := range channels {
		_ = channel.Reject(ssh.Prohibited, "fixture only")
	}
	<-requestsDone
	return out
}

// sshProofHandshake opens a temporary loopback-only socket on a kernel-assigned
// port. Both raw connections have deadlines and are closed before return.
// No filesystem key, SSH agent, host configuration, or off-box network is used.
func sshProofHandshake(t *testing.T, server ssh.Signer, pinned, enrolled ssh.PublicKey, user string, clientSigner ssh.Signer, checkChannels bool) (sshProofOutcome, error, [sha256.Size]byte) {
	t.Helper()
	listener, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	deadline := time.Now().Add(10 * time.Second)
	if err := listener.SetDeadline(deadline); err != nil {
		t.Fatal(err)
	}
	address := listener.Addr().String()
	outcomes := make(chan sshProofOutcome, 1)
	serverDone := make(chan struct{})
	go func() {
		defer close(serverDone)
		conn, err := listener.AcceptTCP()
		if err != nil {
			outcomes <- sshProofOutcome{err: err}
			return
		}
		// This listener handles one connection and has no reusable service.
		_ = listener.Close()
		if err := conn.SetDeadline(deadline); err != nil {
			_ = conn.Close()
			outcomes <- sshProofOutcome{err: err}
			return
		}
		outcomes <- sshProofServer(conn, server, enrolled)
	}()
	defer func() {
		_ = listener.Close()
		select {
		case <-serverDone:
		case <-time.After(12 * time.Second):
			t.Error("fixture cleanup timed out")
		}
	}()
	raw, err := net.DialTimeout("tcp4", address, 3*time.Second)
	if err != nil {
		_ = listener.Close()
		t.Fatal(err)
	}
	defer raw.Close()
	if err := raw.SetDeadline(deadline); err != nil {
		t.Fatal(err)
	}
	clientConn, channels, requests, clientErr := ssh.NewClientConn(raw, address, &ssh.ClientConfig{
		User:            user,
		Auth:            []ssh.AuthMethod{ssh.PublicKeys(clientSigner)},
		HostKeyCallback: ssh.FixedHostKey(pinned),
	})
	var sessionDigest [sha256.Size]byte
	if clientErr == nil {
		sessionDigest = sha256.Sum256(clientConn.SessionID())
		client := ssh.NewClient(clientConn, channels, requests)
		defer client.Close()
		if checkChannels {
			for _, name := range []string{"session", "direct-tcpip", "forwarded-tcpip"} {
				channel, _, err := client.OpenChannel(name, nil)
				if err == nil {
					_ = channel.Close()
					t.Errorf("fixture unexpectedly admitted channel %s", name)
				} else {
					var rejected *ssh.OpenChannelError
					if !errors.As(err, &rejected) || rejected.Reason != ssh.Prohibited {
						t.Errorf("wrong refusal %s: %v", name, err)
					}
				}
			}
			allowed, _, err := client.SendRequest("tcpip-forward", true, nil)
			if err != nil || allowed {
				t.Errorf("forwarding refusal = %v, %v", allowed, err)
			}
		}
		_ = client.Close()
	}
	_ = raw.Close()
	select {
	case out := <-outcomes:
		return out, clientErr, sessionDigest
	case <-time.After(12 * time.Second):
		t.Fatal("fixture server failed to finish")
		return sshProofOutcome{}, clientErr, sessionDigest
	}
}

func TestSSHProofPinnedEnrolledClient(t *testing.T) {
	server, enrolled := sshProofSigner(t), sshProofSigner(t)
	first, err, clientDigest := sshProofHandshake(t, server, server.PublicKey(), enrolled.PublicKey(), sshProofAudience, enrolled, true)
	if err != nil || first.err != nil || first.proof == nil || first.offered < 1 || first.verified != 1 {
		t.Fatalf("known-key handshake not verified: client=%v server=%+v", err, first)
	}
	if first.proof.audience != sshProofAudience || first.proof.peerFingerprint != ssh.FingerprintSHA256(enrolled.PublicKey()) ||
		first.proof.serverFingerprint != ssh.FingerprintSHA256(server.PublicKey()) ||
		first.proof.sessionDigest == ([sha256.Size]byte{}) || first.proof.sessionDigest != clientDigest {
		t.Fatal("verified identity or standard SSH session binding mismatch")
	}
	// A second handshake with identical keys and audience has a distinct
	// signed session identifier. An observation is not transferable authority.
	second, err, secondDigest := sshProofHandshake(t, server, server.PublicKey(), enrolled.PublicKey(), sshProofAudience, enrolled, false)
	if err != nil || second.err != nil || second.proof == nil || second.verified != 1 ||
		second.proof.sessionDigest != secondDigest || second.proof.sessionDigest == first.proof.sessionDigest {
		t.Fatal("distinct authenticated SSH session not established")
	}
}

func TestSSHProofRejectsMissingAuthority(t *testing.T) {
	server, enrolled, unknown := sshProofSigner(t), sshProofSigner(t), sshProofSigner(t)
	wrongHost := sshProofSigner(t)
	for _, tc := range []struct {
		name, user string
		pinned     ssh.PublicKey
		signer     ssh.Signer
		offered    bool
	}{
		{"unknown key", sshProofAudience, server.PublicKey(), unknown, true},
		{"wrong audience", "other-service", server.PublicKey(), enrolled, true},
		{"host key mismatch", sshProofAudience, wrongHost.PublicKey(), enrolled, false},
		{"unsigned accepted offer cannot authenticate", sshProofAudience, server.PublicKey(), sshProofQueryOnlySigner{advertised: enrolled.PublicKey()}, true},
		{"invalid signature cannot authenticate", sshProofAudience, server.PublicKey(),
			sshProofWrongSigner{advertised: enrolled.PublicKey(), other: unknown}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, clientErr, sessionDigest := sshProofHandshake(t, server, tc.pinned, enrolled.PublicKey(), tc.user, tc.signer, false)
			if clientErr == nil || out.err == nil || out.proof != nil || out.verified != 0 ||
				(out.offered > 0) != tc.offered || sessionDigest != ([sha256.Size]byte{}) {
				t.Fatalf("unsafe proof: client=%v server=%+v", clientErr, out)
			}
		})
	}
}
