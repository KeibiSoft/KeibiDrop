// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025 KeibiSoft S.R.L.
//
// ABOUTME: MasterKeySource abstraction for the identity package.
// ABOUTME: Selects between keychain, file-based, passphrase, and external key tiers.

package identity

import (
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sync"

	"github.com/KeibiSoft/KeibiDrop/internal/atomicfile"
	kbc "github.com/KeibiSoft/KeibiDrop/pkg/crypto"
)

type Tier string

const (
	TierKeychain   Tier = "keychain"
	TierFile       Tier = "file"
	TierPassphrase Tier = "passphrase"
	TierExternal   Tier = "external"
)

type MasterKeySource interface {
	Master() ([]byte, error)
	Tier() Tier
	KDFID() uint8
}

type KeySourceOpts struct {
	ConfigDir          string
	PassphraseProtect  bool
	PassphraseProvider func() (string, error)
	KeychainAvailable  func() bool  // nil = real check
	ExternalMaster     []byte       // 32-byte key from mobile bridge (iOS Keychain / Android Keystore)
	Logger             *slog.Logger // nil = slog.Default()
}

func GenerateMasterKey() ([]byte, error) {
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return nil, fmt.Errorf("read crypto/rand: %w", err)
	}
	return key, nil
}

func isObviouslyWeakKey(key []byte) bool {
	if len(key) != 32 {
		return true
	}
	allSame := true
	sequential := true
	for i := 1; i < len(key); i++ {
		if key[i] != key[0] {
			allSame = false
		}
		if int(key[i]) != int(key[0])+i {
			sequential = false
		}
	}
	return allSame || sequential
}

func NewMasterKeySource(opts KeySourceOpts) (MasterKeySource, error) {
	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}
	logger = logger.With("method", "new-master-key-source")

	if opts.ExternalMaster != nil {
		if len(opts.ExternalMaster) != 32 {
			return nil, errors.New("ExternalMaster must be 32 bytes")
		}
		if isObviouslyWeakKey(opts.ExternalMaster) {
			return nil, errors.New("ExternalMaster is obviously weak; refusing")
		}
		out := make([]byte, 32)
		copy(out, opts.ExternalMaster)
		logger.Info("Tier selected", "tier", TierExternal)
		return &externalKeySource{master: out}, nil
	}

	keychainAvail := IsKeychainAvailable
	if opts.KeychainAvailable != nil {
		keychainAvail = opts.KeychainAvailable
	}

	if opts.PassphraseProtect {
		if opts.PassphraseProvider == nil {
			return nil, errors.New(
				"identity: PassphraseProtect requires a PassphraseProvider",
			)
		}
		logger.Info("Tier selected", "tier", TierPassphrase)
		return &passphraseSource{provider: opts.PassphraseProvider}, nil
	}

	// The saved identity names the key that sealed it. What the keychain answers
	// right now does not: a start over SSH cannot reach it, and a wrong guess read
	// as a damaged identity (2026-12-29).
	switch savedKDF(opts.ConfigDir) {
	case KDFKeychain:
		logger.Info("Tier selected", "tier", TierKeychain, "from", "saved identity")
		return &keychainSource{}, nil
	case KDFFile:
		logger.Info("Tier selected", "tier", TierFile, "from", "saved identity", "configDir", opts.ConfigDir)
		return &fileSource{configDir: opts.ConfigDir}, nil
	}

	if keychainAvail() {
		logger.Info("Tier selected", "tier", TierKeychain)
		return &keychainSource{}, nil
	}

	logger.Info("Tier selected", "tier", TierFile, "configDir", opts.ConfigDir)
	return &fileSource{configDir: opts.ConfigDir}, nil
}

// savedKDF is the kdf_id in the header of the identity saved in configDir, or 0
// for none and for one that Load will refuse.
func savedKDF(configDir string) uint8 {
	buf, err := os.ReadFile(filepath.Join(configDir, identityFile)) // #nosec G304 -- own config dir
	if err != nil {
		return 0
	}
	header, _, err := ParseEnvelope(buf)
	if err != nil {
		return 0
	}
	return header.KDFID
}

type externalKeySource struct {
	master []byte
}

func (s *externalKeySource) Tier() Tier   { return TierExternal }
func (s *externalKeySource) KDFID() uint8 { return KDFFile }

func (s *externalKeySource) Master() ([]byte, error) {
	out := make([]byte, len(s.master))
	copy(out, s.master)
	return out, nil
}

type keychainSource struct {
	mu    sync.Mutex
	cache []byte
}

// The keychain calls that Master and the availability probe make; tests replace
// them.
var (
	keychainGet    = KeychainGet
	keychainSet    = KeychainSet
	keychainDelete = KeychainDelete
)

func (s *keychainSource) Tier() Tier   { return TierKeychain }
func (s *keychainSource) KDFID() uint8 { return KDFKeychain }

func (s *keychainSource) Master() ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.cache != nil {
		return s.cache, nil
	}

	key, err := keychainGet(keychainAccountIdentityMasterV1)
	if err != nil {
		if !keychainMissing(err) {
			// The entry may be there: a locked keychain, access refused to a
			// background process, a stopped service. A new key now would
			// replace the one that sealed this device's identity and contacts.
			return nil, fmt.Errorf("identity keychain: read master key: %w", err)
		}
		// Not present, generate and store.
		newKey, genErr := kbc.RandomBytes(32)
		if genErr != nil {
			return nil, fmt.Errorf(
				"identity keychain: generate master key: %w", genErr,
			)
		}
		if setErr := keychainSet(keychainAccountIdentityMasterV1, newKey); setErr != nil {
			return nil, fmt.Errorf(
				"identity keychain: store master key: %w", setErr,
			)
		}
		s.cache = newKey
		return s.cache, nil
	}

	if len(key) != 32 {
		return nil, fmt.Errorf(
			"identity keychain: master key wrong length: got %d, want 32", len(key),
		)
	}

	s.cache = key
	return s.cache, nil
}

type fileSource struct {
	configDir string
	mu        sync.Mutex
	cache     []byte
}

func (s *fileSource) Tier() Tier   { return TierFile }
func (s *fileSource) KDFID() uint8 { return KDFFile }

func (s *fileSource) masterPath() string {
	return filepath.Join(s.configDir, ".master.key")
}

func (s *fileSource) Master() ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.cache != nil {
		return s.cache, nil
	}

	path := s.masterPath()
	data, err := os.ReadFile(path)
	if err != nil {
		if !os.IsNotExist(err) {
			return nil, fmt.Errorf("identity file source: read %q: %w", path, err)
		}
		// File not present, generate and write atomically.
		newKey, genErr := kbc.RandomBytes(32)
		if genErr != nil {
			return nil, fmt.Errorf(
				"identity file source: generate master key: %w", genErr,
			)
		}
		if writeErr := atomicfile.Write(path, newKey, 0o600); writeErr != nil {
			return nil, fmt.Errorf(
				"identity file source: write %q: %w", path, writeErr,
			)
		}
		s.cache = newKey
		return s.cache, nil
	}

	if len(data) != 32 {
		return nil, fmt.Errorf("master key %s: wrong length %d, want 32", path, len(data))
	}
	// A key that an older version wrote on Windows has the folder's ACL
	// (atomicfile.MakePrivate). It is written once, so make it private here.
	if err := atomicfile.MakePrivate(path, 0o600); err != nil {
		return nil, fmt.Errorf("identity file source: %w", err)
	}

	s.cache = data
	return s.cache, nil
}

type passphraseSource struct {
	provider func() (string, error)
	mu       sync.Mutex
	cache    []byte
}

func (s *passphraseSource) Tier() Tier   { return TierPassphrase }
func (s *passphraseSource) KDFID() uint8 { return KDFPassphrase }

// Master returns the passphrase as bytes.
// Save and Load pass string(masterBytes) to DerivePassphraseKey, which must get the original passphrase text.
func (s *passphraseSource) Master() ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.cache != nil {
		return s.cache, nil
	}

	pp, err := s.provider()
	if err != nil {
		return nil, fmt.Errorf("identity passphrase source: provider: %w", err)
	}
	if len(pp) == 0 {
		return nil, errors.New("identity passphrase source: empty passphrase")
	}

	s.cache = []byte(pp)
	return s.cache, nil
}
