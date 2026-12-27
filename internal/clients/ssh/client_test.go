/*
Copyright 2025 The Crossplane Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package ssh

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"fmt"
	"net"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/google/go-cmp/cmp"
	"golang.org/x/crypto/ssh"
)

const (
	testUser     = "k3s"
	testPassword = "secret"
)

// testServer is a minimal in-process SSH server that accepts password auth
// and answers every exec request with exit status 0.
type testServer struct {
	host         string
	port         int
	authAttempts atomic.Int32
}

func newSigner(t *testing.T, key crypto.Signer) ssh.Signer {
	t.Helper()
	s, err := ssh.NewSignerFromSigner(key)
	if err != nil {
		t.Fatalf("NewSignerFromSigner: %v", err)
	}
	return s
}

func newEd25519Signer(t *testing.T) ssh.Signer {
	t.Helper()
	_, k, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("ed25519.GenerateKey: %v", err)
	}
	return newSigner(t, k)
}

func newECDSASigner(t *testing.T) ssh.Signer {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("ecdsa.GenerateKey: %v", err)
	}
	return newSigner(t, k)
}

func newRSASigner(t *testing.T) ssh.Signer {
	t.Helper()
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("rsa.GenerateKey: %v", err)
	}
	return newSigner(t, k)
}

// authorizedKey returns the key as a single authorized_keys line without
// a trailing newline, e.g. "ssh-ed25519 AAAA...".
func authorizedKey(s ssh.Signer) string {
	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(s.PublicKey())))
}

func startServer(t *testing.T, hostKeys ...ssh.Signer) *testServer {
	t.Helper()

	srv := &testServer{}
	cfg := &ssh.ServerConfig{
		PasswordCallback: func(c ssh.ConnMetadata, pass []byte) (*ssh.Permissions, error) {
			srv.authAttempts.Add(1)
			if c.User() == testUser && string(pass) == testPassword {
				return nil, nil
			}
			return nil, fmt.Errorf("invalid credentials for %q", c.User())
		},
	}
	for _, k := range hostKeys {
		cfg.AddHostKey(k)
	}

	var lc net.ListenConfig
	l, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	t.Cleanup(func() { _ = l.Close() })

	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			go serveConn(conn, cfg)
		}
	}()

	host, port, _ := net.SplitHostPort(l.Addr().String())
	srv.host = host
	srv.port, _ = strconv.Atoi(port)
	return srv
}

func serveConn(conn net.Conn, cfg *ssh.ServerConfig) {
	defer conn.Close() //nolint:errcheck
	sc, chans, reqs, err := ssh.NewServerConn(conn, cfg)
	if err != nil {
		return
	}
	defer sc.Close() //nolint:errcheck
	go ssh.DiscardRequests(reqs)

	for nc := range chans {
		if nc.ChannelType() != "session" {
			_ = nc.Reject(ssh.UnknownChannelType, "unsupported channel type")
			continue
		}
		ch, chReqs, err := nc.Accept()
		if err != nil {
			continue
		}
		go func() {
			defer ch.Close() //nolint:errcheck
			for req := range chReqs {
				if req.Type != "exec" {
					_ = req.Reply(false, nil)
					continue
				}
				_ = req.Reply(true, nil)
				_, _ = ch.Write([]byte("ok\n"))
				_, _ = ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{0}))
				return
			}
		}()
	}
}

func (s *testServer) config(hostKey string) Config {
	return Config{
		Host:     s.host,
		Port:     s.port,
		Username: testUser,
		Password: testPassword,
		HostKey:  hostKey,
	}
}

func connectAndRun(t *testing.T, cfg Config) {
	t.Helper()
	c, err := NewClient(cfg)
	if err != nil {
		t.Fatalf("NewClient: unexpected error: %v", err)
	}
	defer c.Close() //nolint:errcheck

	out, _, err := c.Execute("true")
	if err != nil {
		t.Fatalf("Execute: unexpected error: %v", err)
	}
	if out != "ok" {
		t.Errorf("Execute: want stdout %q, got %q", "ok", out)
	}
}

func TestNewClientNoHostKey(t *testing.T) {
	srv := startServer(t, newEd25519Signer(t))
	connectAndRun(t, srv.config(""))
}

func TestNewClientCorrectHostKey(t *testing.T) {
	key := newEd25519Signer(t)
	srv := startServer(t, key)
	connectAndRun(t, srv.config(authorizedKey(key)))
}

func TestNewClientWrongHostKeyFailsBeforeAuth(t *testing.T) {
	srv := startServer(t, newEd25519Signer(t))
	other := newEd25519Signer(t)

	_, err := NewClient(srv.config(authorizedKey(other)))
	if err == nil {
		t.Fatal("NewClient: expected error for mismatched host key, got nil")
	}
	if !strings.Contains(err.Error(), errSSHDial) {
		t.Errorf("NewClient: want error containing %q, got %q", errSSHDial, err)
	}
	if n := srv.authAttempts.Load(); n != 0 {
		t.Errorf("credentials were sent to a server with the wrong host key: %d auth attempts", n)
	}
}

func TestNewClientInvalidHostKey(t *testing.T) {
	cases := map[string]string{
		"Garbage":       "not-a-key",
		"BadBase64":     "ssh-ed25519 !!!notbase64!!!",
		"TruncatedBlob": "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5",
	}
	for name, hostKey := range cases {
		t.Run(name, func(t *testing.T) {
			// Port 1 is never dialed: parsing must fail first.
			_, err := NewClient(Config{Host: "127.0.0.1", Port: 1, Username: testUser, HostKey: hostKey})
			if err == nil {
				t.Fatal("NewClient: expected parse error, got nil")
			}
			if !strings.Contains(err.Error(), "cannot parse SSH host key") {
				t.Errorf("NewClient: want host key parse error, got %q", err)
			}
		})
	}
}

func TestNewClientMultipleHostKeysPinned(t *testing.T) {
	ed := newEd25519Signer(t)
	ec := newECDSASigner(t)

	cases := map[string]struct {
		serverKeys []ssh.Signer
		pinned     ssh.Signer
	}{
		"Ed25519PinnedEd25519First": {serverKeys: []ssh.Signer{ed, ec}, pinned: ed},
		"Ed25519PinnedECDSAFirst":   {serverKeys: []ssh.Signer{ec, ed}, pinned: ed},
		"ECDSAPinned":               {serverKeys: []ssh.Signer{ed, ec}, pinned: ec},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			srv := startServer(t, tc.serverKeys...)
			connectAndRun(t, srv.config(authorizedKey(tc.pinned)))
		})
	}
}

func TestNewClientRSAHostKey(t *testing.T) {
	rsaKey := newRSASigner(t)
	srv := startServer(t, newEd25519Signer(t), rsaKey)
	connectAndRun(t, srv.config(authorizedKey(rsaKey)))
}

func TestNewClientHostKeyFormats(t *testing.T) {
	key := newEd25519Signer(t)
	srv := startServer(t, key)
	line := authorizedKey(key)

	cases := map[string]string{
		"PubFileWithComment":  line + " root@k3s-server\n",
		"KeyscanLine":         srv.host + " " + line + "\n",
		"KeyscanLineWithPort": "[" + srv.host + "]:" + strconv.Itoa(srv.port) + " " + line,
		"SurroundingSpace":    "  " + line + "  \n",
	}
	for name, hostKey := range cases {
		t.Run(name, func(t *testing.T) {
			connectAndRun(t, srv.config(hostKey))
		})
	}
}

func TestHostKeyAlgorithms(t *testing.T) {
	cases := map[string]struct {
		signer ssh.Signer
		want   []string
	}{
		"Ed25519": {signer: newEd25519Signer(t), want: []string{ssh.KeyAlgoED25519}},
		"ECDSA":   {signer: newECDSASigner(t), want: []string{ssh.KeyAlgoECDSA256}},
		"RSA":     {signer: newRSASigner(t), want: []string{ssh.KeyAlgoRSASHA512, ssh.KeyAlgoRSASHA256, ssh.KeyAlgoRSA}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if diff := cmp.Diff(tc.want, hostKeyAlgorithms(tc.signer.PublicKey())); diff != "" {
				t.Errorf("hostKeyAlgorithms: -want, +got:\n%s", diff)
			}
		})
	}
}
