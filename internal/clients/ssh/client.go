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
	"bytes"
	"fmt"
	"net"
	"strings"

	"github.com/pkg/errors"
	"golang.org/x/crypto/ssh"
)

const (
	errParsePrivateKey = "cannot parse SSH private key"
	errParseHostKey    = "cannot parse SSH host key: expected an authorized_keys or ssh-keyscan formatted public key, e.g. \"ssh-ed25519 AAAA...\""
	errSSHDial         = "cannot connect to SSH server"
	errSSHSession      = "cannot create SSH session"
	errSSHExecute      = "cannot execute SSH command"
)

// Config holds SSH connection parameters.
type Config struct {
	Host       string
	Port       int
	Username   string
	Password   string // for password-based auth
	PrivateKey []byte // for key-based auth (PEM-encoded)
	// HostKey is the expected public host key of the server, in
	// authorized_keys or ssh-keyscan format. If empty, the host key is not
	// verified.
	HostKey string
}

// Client wraps an SSH connection for remote command execution.
type Client struct {
	conn *ssh.Client
}

// NewClient establishes an SSH connection using the provided config.
// It tries key-based auth first (if PrivateKey is set), then falls back to password.
func NewClient(cfg Config) (*Client, error) {
	var authMethods []ssh.AuthMethod

	if len(cfg.PrivateKey) > 0 {
		signer, err := ssh.ParsePrivateKey(cfg.PrivateKey)
		if err != nil {
			return nil, errors.Wrap(err, errParsePrivateKey)
		}
		authMethods = append(authMethods, ssh.PublicKeys(signer))
	}

	if cfg.Password != "" {
		authMethods = append(authMethods, ssh.Password(cfg.Password))
	}

	sshConfig := &ssh.ClientConfig{
		User:            cfg.Username,
		Auth:            authMethods,
		HostKeyCallback: ssh.InsecureIgnoreHostKey(), //nolint:gosec // same as k3sup, used when no host key is configured
	}

	if strings.TrimSpace(cfg.HostKey) != "" {
		hostKey, _, _, _, err := ssh.ParseAuthorizedKey([]byte(cfg.HostKey))
		if err != nil {
			return nil, errors.Wrap(err, errParseHostKey)
		}
		sshConfig.HostKeyCallback = ssh.FixedHostKey(hostKey)
		sshConfig.HostKeyAlgorithms = hostKeyAlgorithms(hostKey)
	}

	address := net.JoinHostPort(cfg.Host, fmt.Sprintf("%d", cfg.Port))
	conn, err := ssh.Dial("tcp", address, sshConfig)
	if err != nil {
		return nil, errors.Wrap(err, errSSHDial)
	}

	return &Client{conn: conn}, nil
}

// hostKeyAlgorithms returns the host key algorithms to negotiate so that the
// server presents the pinned key rather than another of its host keys.
func hostKeyAlgorithms(key ssh.PublicKey) []string {
	if key.Type() == ssh.KeyAlgoRSA {
		return []string{ssh.KeyAlgoRSASHA512, ssh.KeyAlgoRSASHA256, ssh.KeyAlgoRSA}
	}
	return []string{key.Type()}
}

// Execute runs a command on the remote host and returns stdout and stderr.
func (c *Client) Execute(cmd string) (stdout, stderr string, err error) {
	session, err := c.conn.NewSession()
	if err != nil {
		return "", "", errors.Wrap(err, errSSHSession)
	}
	defer session.Close() //nolint:errcheck

	var stdoutBuf, stderrBuf bytes.Buffer
	session.Stdout = &stdoutBuf
	session.Stderr = &stderrBuf

	if err := session.Run(cmd); err != nil {
		return strings.TrimSpace(stdoutBuf.String()), strings.TrimSpace(stderrBuf.String()), errors.Wrap(err, errSSHExecute)
	}

	return strings.TrimSpace(stdoutBuf.String()), strings.TrimSpace(stderrBuf.String()), nil
}

// ConfigureAuth sets the appropriate authentication on the Config
// based on the credential data. If the data looks like a PEM-encoded
// private key it is set as PrivateKey, otherwise as Password.
func (cfg *Config) ConfigureAuth(data []byte) {
	if bytes.HasPrefix(data, []byte("-----BEGIN")) {
		cfg.PrivateKey = data
	} else {
		cfg.Password = string(data)
	}
}

// Close terminates the SSH connection.
func (c *Client) Close() error {
	if c.conn != nil {
		return c.conn.Close()
	}
	return nil
}
