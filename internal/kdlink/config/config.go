// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

// Package config is a kdlink home's settings: this peer's name and the folder
// that KeibiDrop keeps the same on every peer.
package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"

	"github.com/KeibiSoft/KeibiDrop/internal/kdlink/mailbox"
	"github.com/KeibiSoft/KeibiDrop/internal/kdlink/proto"
)

// RolePeer is the only role: a peer shares a folder with the other peers
// through KeibiDrop.
const RolePeer = "peer"

// Config is the content of config.json.
type Config struct {
	Role string `json:"role"`
	Name string `json:"name,omitempty"` // this peer's name in messages; empty = the host name
	// Shared is the folder that KeibiDrop keeps the same on every peer (a
	// folder in the Teleport mount). Each peer's mailbox is Shared/<name>.
	Shared string `json:"shared"`
}

// Home returns the kdlink home: $KDLINK_HOME, else ~/kdlink.
func Home() (string, error) {
	if h := os.Getenv("KDLINK_HOME"); h != "" {
		return h, nil
	}
	u, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(u, "kdlink"), nil
}

func path(root string) string { return filepath.Join(root, "config.json") }

// setupHint is what to run on a home that is not a peer yet.
const setupHint = "run: kdlink setup peer --shared <a folder in the KeibiDrop mount>"

// Load reads the config of the home at root. A home whose role is not peer is
// refused with the setup line.
func Load(root string) (*Config, error) {
	data, err := os.ReadFile(path(root))
	if os.IsNotExist(err) {
		return nil, proto.Errorf(proto.NotFound, "not set up; %s", setupHint)
	}
	if err != nil {
		return nil, err
	}
	var c Config
	if err := json.Unmarshal(data, &c); err != nil {
		return nil, proto.Errorf(proto.Internal, "config.json: %v", err)
	}
	if c.Role != RolePeer {
		return nil, proto.Errorf(proto.Unsupported, "this home is not set up as a peer; %s", setupHint)
	}
	return &c, nil
}

// Save writes config.json.
func (c *Config) Save(root string) error {
	data, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(root, 0o700); err != nil {
		return err
	}
	return mailbox.WriteAtomic(path(root), append(data, '\n'), 0o600)
}

// Me is this peer's name in messages.
func (c *Config) Me() string {
	if c.Name != "" {
		return c.Name
	}
	return mailbox.HostName()
}

// PeerBox is the mailbox folder of the peer named name.
func (c *Config) PeerBox(name string) string { return filepath.Join(c.Shared, name) }

// Peers lists the other peers: the mailbox folders in Shared, this one left
// out.
func (c *Config) Peers() []string {
	entries, _ := os.ReadDir(c.Shared)
	var out []string
	for _, e := range entries {
		if e.IsDir() && e.Name() != c.Me() && mailbox.ValidName(e.Name()) && isMailbox(filepath.Join(c.Shared, e.Name())) {
			out = append(out, e.Name())
		}
	}
	return out
}

// isMailbox reports whether dir is a peer's mailbox: `kdlink setup peer` makes
// its inbox, read and sent folders, and any one of them counts. A shared folder
// that does not bring empty folders shows a peer's sent/ (it holds files) before
// its empty inbox/: KeibiDrop 0.6.0 announces only files at a new session. Any
// other folder in the shared folder (files people leave there for each other)
// is not a peer.
func isMailbox(dir string) bool {
	for _, f := range mailbox.PeerFolders {
		if st, err := os.Stat(filepath.Join(dir, f)); err == nil && st.IsDir() {
			return true
		}
	}
	return false
}

// Peer returns the peer named name. An empty name picks the only other peer.
func (c *Config) Peer(name string) (string, error) {
	peers := c.Peers()
	if name == "" {
		switch len(peers) {
		case 0:
			return "", proto.Errorf(proto.NotFound, "no other peer in %s yet: run kdlink setup peer on the other machine with the same folder", c.Shared)
		case 1:
			return peers[0], nil
		default:
			return "", proto.Errorf(proto.Invalid, "%d peers: name one with --to (%s)", len(peers), strings.Join(peers, ", "))
		}
	}
	if err := mailbox.CheckName("peer", name); err != nil {
		return "", err
	}
	for _, p := range peers {
		if p == name {
			return p, nil
		}
	}
	return "", proto.Errorf(proto.NotFound, "no peer named %q in %s (have: %s)", name, c.Shared, strings.Join(peers, ", "))
}
