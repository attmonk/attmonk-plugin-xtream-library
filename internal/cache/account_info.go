package cache

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
)

// DefaultAccountInfoFile holds the shared (admin) providers' account info.
// Per-user providers keep their own file in the user's directory.
const DefaultAccountInfoFile = "/var/lib/continuum/plugins/silo.attmonk.xtream/account-info.json"

// AccountInfoRecord is what a provider last reported about one account. It is
// sync state, kept apart from the sealed credentials, and holds no secrets:
// Fingerprint is an opaque hash of the server and username the info was read
// with, so edited accounts never inherit another login's numbers.
type AccountInfoRecord struct {
	Fingerprint       string `json:"fingerprint"`
	ExpiresUnix       int64  `json:"expiresUnix,omitempty"`
	MaxConnections    int    `json:"maxConnections,omitempty"`
	ActiveConnections int    `json:"activeConnections,omitempty"`
	CheckedUnix       int64  `json:"checkedUnix"`
}

// AccountInfoKey names one account of one source.
type AccountInfoKey struct {
	SourceID  string
	AccountID string
}

// AccountInfoStore keeps the latest record per account. A nil store is empty
// and ignores writes. One store belongs to one tenant: nothing in it is shared
// across users.
type AccountInfoStore struct {
	mu      sync.Mutex
	path    string
	sealer  AccountInfoSealer
	records map[string]AccountInfoRecord
}

// AccountInfoSealer encrypts the store at rest. config.SecretBox satisfies it.
// Per-user stores are sealed because source IDs embed the provider host and
// username.
type AccountInfoSealer interface {
	Seal(plaintext []byte) ([]byte, error)
	Open(data []byte) ([]byte, error)
}

// NewAccountInfoStore returns an in-memory store.
func NewAccountInfoStore() *AccountInfoStore {
	return &AccountInfoStore{records: map[string]AccountInfoRecord{}}
}

// NewFileAccountInfoStore loads path if it exists and writes every change back
// to it. An unreadable or corrupt file starts empty; the next write replaces it.
func NewFileAccountInfoStore(path string) *AccountInfoStore {
	return NewSealedAccountInfoStore(path, nil)
}

// NewSealedAccountInfoStore is NewFileAccountInfoStore with the file sealed by
// sealer. A nil sealer stores plain JSON.
func NewSealedAccountInfoStore(path string, sealer AccountInfoSealer) *AccountInfoStore {
	store := NewAccountInfoStore()
	store.path = path
	store.sealer = sealer
	if data, err := os.ReadFile(path); err == nil {
		if sealer != nil {
			if data, err = sealer.Open(data); err != nil {
				return store
			}
		}
		var records map[string]AccountInfoRecord
		if json.Unmarshal(data, &records) == nil && records != nil {
			store.records = records
		}
	}
	return store
}

func accountInfoKey(sourceID, accountID string) string {
	return sourceID + "/" + accountID
}

// Get returns the record for the account when it was read with the same login.
func (s *AccountInfoStore) Get(sourceID, accountID, fingerprint string) (AccountInfoRecord, bool) {
	if s == nil {
		return AccountInfoRecord{}, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	record, ok := s.records[accountInfoKey(sourceID, accountID)]
	if !ok || record.Fingerprint != fingerprint {
		return AccountInfoRecord{}, false
	}
	return record, true
}

// Put replaces the account's record.
func (s *AccountInfoStore) Put(sourceID, accountID string, record AccountInfoRecord) error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.records[accountInfoKey(sourceID, accountID)] = record
	return s.saveLocked()
}

// Retain drops every record whose account is not listed.
func (s *AccountInfoStore) Retain(keep []AccountInfoKey) error {
	if s == nil {
		return nil
	}
	wanted := make(map[string]bool, len(keep))
	for _, key := range keep {
		wanted[accountInfoKey(key.SourceID, key.AccountID)] = true
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	changed := false
	for key := range s.records {
		if !wanted[key] {
			delete(s.records, key)
			changed = true
		}
	}
	if !changed {
		return nil
	}
	return s.saveLocked()
}

func (s *AccountInfoStore) saveLocked() error {
	if s.path == "" {
		return nil
	}
	data, err := json.MarshalIndent(s.records, "", "  ")
	if err != nil {
		return fmt.Errorf("encode account info: %w", err)
	}
	if s.sealer != nil {
		if data, err = s.sealer.Seal(data); err != nil {
			return fmt.Errorf("seal account info: %w", err)
		}
	}
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		return fmt.Errorf("create account info directory: %w", err)
	}
	temporary := s.path + ".tmp"
	if err := os.WriteFile(temporary, data, 0o600); err != nil {
		return fmt.Errorf("write account info: %w", err)
	}
	if err := os.Rename(temporary, s.path); err != nil {
		return fmt.Errorf("replace account info: %w", err)
	}
	return nil
}
