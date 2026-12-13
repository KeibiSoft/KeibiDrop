// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025 KeibiSoft S.R.L.

package common

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// downloadRegistry maps partial downloads (.kdbitmap) to their peer. Entries hold an
// HMAC tag, not the raw fingerprint, so a decrypted registry exposes no fingerprints.
type downloadRegistry struct {
	mu      sync.Mutex
	entries map[string][16]byte
	paused  map[string]bool // Partial downloads the person paused; the reconnect auto-resume skips them.
	path    string
	key     []byte
}

func newDownloadRegistry(configDir string, masterKey []byte) *downloadRegistry {
	r := &downloadRegistry{
		entries: make(map[string][16]byte),
		paused:  make(map[string]bool),
	}
	if len(masterKey) > 0 && configDir != "" {
		h := sha256.Sum256(append(masterKey, []byte("download-registry")...))
		r.key = h[:]
		r.path = filepath.Clean(filepath.Join(configDir, ".kd_registry"))
		r.load()
	}
	return r
}

func (r *downloadRegistry) peerTag(peerFingerprint string, masterKey []byte) [16]byte {
	mac := hmac.New(sha256.New, masterKey)
	mac.Write([]byte(peerFingerprint))
	sum := mac.Sum(nil)
	var tag [16]byte
	copy(tag[:], sum[:16])
	return tag
}

// Register records a running pull. A pull the person starts again is no longer
// paused, so Register also clears the paused mark.
func (r *downloadRegistry) Register(bitmapPath string, tag [16]byte) {
	r.mu.Lock()
	defer r.mu.Unlock()
	p := filepath.Clean(bitmapPath)
	r.entries[p] = tag
	delete(r.paused, p)
	r.save()
}

func (r *downloadRegistry) Unregister(bitmapPath string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	p := filepath.Clean(bitmapPath)
	delete(r.entries, p)
	delete(r.paused, p)
	r.save()
}

// SetPaused marks a registered partial download as paused by the person, or
// clears the mark. An unregistered path is ignored.
func (r *downloadRegistry) SetPaused(bitmapPath string, paused bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	p := filepath.Clean(bitmapPath)
	if _, ok := r.entries[p]; !ok {
		return
	}
	if paused {
		r.paused[p] = true
	} else {
		delete(r.paused, p)
	}
	r.save()
}

// Paused reports whether the person paused this partial download.
func (r *downloadRegistry) Paused(bitmapPath string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.paused[filepath.Clean(bitmapPath)]
}

// Has reports whether bitmapPath is still registered. A pull that finished has
// removed its entry.
func (r *downloadRegistry) Has(bitmapPath string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	_, ok := r.entries[filepath.Clean(bitmapPath)]
	return ok
}

func (r *downloadRegistry) ForPeer(tag [16]byte) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var paths []string
	for path, t := range r.entries {
		if t == tag {
			paths = append(paths, path)
		}
	}
	return paths
}

func (r *downloadRegistry) Count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.entries)
}

func (r *downloadRegistry) save() {
	if r.path == "" || r.key == nil {
		return
	}
	if len(r.entries) == 0 {
		_ = os.Remove(r.path)
		return
	}
	plaintext, _ := json.Marshal(r.encodeEntries())
	ct, err := encryptAESGCM(r.key, plaintext)
	if err != nil {
		return
	}
	_ = os.WriteFile(r.path, ct, 0600) // #nosec G306
}

func (r *downloadRegistry) load() {
	if r.path == "" || r.key == nil {
		return
	}
	data, err := os.ReadFile(r.path) // #nosec G304
	if err != nil {
		return
	}
	plaintext, err := decryptAESGCM(r.key, data)
	if err != nil {
		_ = os.Remove(r.path)
		return
	}
	r.entries, r.paused = decodeEntries(plaintext)
}

// pausedEntry is the stored form of a paused entry. An entry that is not paused
// keeps the bare tag (a JSON array), the form 0.5.x reads.
type pausedEntry struct {
	Tag    [16]byte `json:"t"`
	Paused bool     `json:"p"`
}

func (r *downloadRegistry) encodeEntries() map[string]any {
	out := make(map[string]any, len(r.entries))
	for p, tag := range r.entries {
		if r.paused[p] {
			out[p] = pausedEntry{Tag: tag, Paused: true}
		} else {
			out[p] = tag
		}
	}
	return out
}

// decodeEntries reads both stored forms. A file it cannot read gives an empty
// registry, as before.
func decodeEntries(plaintext []byte) (map[string][16]byte, map[string]bool) {
	entries, paused := make(map[string][16]byte), make(map[string]bool)
	var raw map[string]json.RawMessage
	if json.Unmarshal(plaintext, &raw) != nil {
		return entries, paused
	}
	for p, v := range raw {
		var tag [16]byte
		if json.Unmarshal(v, &tag) == nil {
			entries[p] = tag
			continue
		}
		var e pausedEntry
		if json.Unmarshal(v, &e) == nil {
			entries[p] = e.Tag
			if e.Paused {
				paused[p] = true
			}
		}
	}
	return entries, paused
}

// sharedFilesStore persists which files went to which peer. It lives encrypted at
// rest in configDir, never in the shared/FUSE folder.
type sharedFilesStore struct {
	path string
	key  []byte
}

type sharedEntry struct {
	PeerTag [16]byte `json:"t"`
	Path    string   `json:"p"`
	Size    uint64   `json:"s"`
	ModTime uint64   `json:"m"`
	// Rel is the announce path relative to the save root. Empty in entries
	// from older builds; restore falls back to the base name.
	Rel string `json:"r,omitempty"`
}

func newSharedFilesStore(configDir string, masterKey []byte) *sharedFilesStore {
	if configDir == "" || len(masterKey) == 0 {
		return nil
	}
	h := sha256.Sum256(append(masterKey, []byte("shared-files-store")...))
	return &sharedFilesStore{
		path: filepath.Clean(filepath.Join(configDir, ".kd_shared")),
		key:  h[:],
	}
}

func (s *sharedFilesStore) Save(entries []sharedEntry) {
	if s == nil {
		return
	}
	if len(entries) == 0 {
		_ = os.Remove(s.path)
		return
	}
	data, _ := json.Marshal(entries)
	ct, err := encryptAESGCM(s.key, data)
	if err != nil {
		return
	}
	_ = os.WriteFile(s.path, ct, 0600) // #nosec G306
}

func (s *sharedFilesStore) Load() []sharedEntry {
	if s == nil {
		return nil
	}
	data, err := os.ReadFile(s.path) // #nosec G304
	if err != nil {
		return nil
	}
	pt, err := decryptAESGCM(s.key, data)
	if err != nil {
		_ = os.Remove(s.path)
		return nil
	}
	var entries []sharedEntry
	if err := json.Unmarshal(pt, &entries); err != nil {
		return nil
	}
	return entries
}

func (s *sharedFilesStore) Clear() {
	if s == nil {
		return
	}
	_ = os.Remove(s.path)
}

func encryptAESGCM(key, plaintext []byte) ([]byte, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	return gcm.Seal(nonce, nonce, plaintext, nil), nil
}

func decryptAESGCM(key, ciphertext []byte) ([]byte, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	if len(ciphertext) < gcm.NonceSize() {
		return nil, fmt.Errorf("ciphertext too short")
	}
	nonce := ciphertext[:gcm.NonceSize()]
	ct := ciphertext[gcm.NonceSize():]
	return gcm.Open(nil, nonce, ct, nil)
}

// completedStore remembers the files this install finished downloading, with
// their size and mtime at the end of the pull. A file at the announced size
// counts as saved only while it still matches.
type completedStore struct {
	mu      sync.Mutex
	entries map[string]completedEntry
	path    string
	key     []byte
}

type completedEntry struct {
	Size    uint64 `json:"s"`
	MtimeNs int64  `json:"m"`
	At      int64  `json:"a"` // unix seconds of the completion; the cap drops the oldest
}

// completedCap bounds the store. A file past it is pulled again, never trusted.
const completedCap = 4096

func newCompletedStore(configDir string, masterKey []byte) *completedStore {
	s := &completedStore{entries: make(map[string]completedEntry)}
	if len(masterKey) > 0 && configDir != "" {
		h := sha256.Sum256(append(masterKey, []byte("completed-downloads")...))
		s.key = h[:]
		s.path = filepath.Clean(filepath.Join(configDir, ".kd_completed"))
		s.load()
	}
	return s
}

// Mark records a finished download as it is on disk now.
func (s *completedStore) Mark(localPath string, info os.FileInfo) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.entries[filepath.Clean(localPath)] = completedEntry{Size: uint64(info.Size()), MtimeNs: info.ModTime().UnixNano(), At: time.Now().Unix()}
	if len(s.entries) > completedCap {
		oldest, at := "", int64(0)
		for p, e := range s.entries {
			if oldest == "" || e.At < at {
				oldest, at = p, e.At
			}
		}
		delete(s.entries, oldest)
	}
	s.save()
}

// Forget drops the record: a new pull of the path is about to write it.
func (s *completedStore) Forget(localPath string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p := filepath.Clean(localPath)
	if _, ok := s.entries[p]; ok {
		delete(s.entries, p)
		s.save()
	}
}

// Matches reports whether localPath is a download this install finished and
// nothing changed since: the same size and the same modification time.
func (s *completedStore) Matches(localPath string, info os.FileInfo) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.entries[filepath.Clean(localPath)]
	return ok && e.Size == uint64(info.Size()) && e.MtimeNs == info.ModTime().UnixNano()
}

func (s *completedStore) save() {
	if s.path == "" || s.key == nil {
		return
	}
	if len(s.entries) == 0 {
		_ = os.Remove(s.path)
		return
	}
	plaintext, _ := json.Marshal(s.entries)
	ct, err := encryptAESGCM(s.key, plaintext)
	if err != nil {
		return
	}
	_ = os.WriteFile(s.path, ct, 0600) // #nosec G306
}

func (s *completedStore) load() {
	data, err := os.ReadFile(s.path) // #nosec G304
	if err != nil {
		return
	}
	plaintext, err := decryptAESGCM(s.key, data)
	if err != nil || json.Unmarshal(plaintext, &s.entries) != nil || s.entries == nil {
		s.entries = make(map[string]completedEntry)
	}
}
