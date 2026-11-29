package cache

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestAccountInfoStoreRoundTripAndFingerprint(t *testing.T) {
	t.Parallel()

	store := NewAccountInfoStore()
	record := AccountInfoRecord{Fingerprint: "fp1", ExpiresUnix: 1893456000, MaxConnections: 2, ActiveConnections: 1, CheckedUnix: 100}
	if err := store.Put("source", "account", record); err != nil {
		t.Fatalf("put: %v", err)
	}
	got, ok := store.Get("source", "account", "fp1")
	if !ok || got != record {
		t.Fatalf("got %+v ok=%v, want %+v", got, ok, record)
	}
	if _, ok := store.Get("source", "account", "other-login"); ok {
		t.Fatal("info read with a different login must not be returned")
	}
	if _, ok := store.Get("source", "missing", "fp1"); ok {
		t.Fatal("unknown account must miss")
	}
	if _, ok := store.Get("other-source", "account", "fp1"); ok {
		t.Fatal("info is keyed by source as well as account")
	}
}

func TestAccountInfoStoreNilIsEmpty(t *testing.T) {
	t.Parallel()

	var store *AccountInfoStore
	if _, ok := store.Get("s", "a", "fp"); ok {
		t.Fatal("nil store must be empty")
	}
	if err := store.Put("s", "a", AccountInfoRecord{}); err != nil {
		t.Fatalf("nil store put must be a no-op, got %v", err)
	}
	if err := store.Retain(nil); err != nil {
		t.Fatalf("nil store retain must be a no-op, got %v", err)
	}
}

func TestAccountInfoStoreRetainDropsRemovedAccounts(t *testing.T) {
	t.Parallel()

	store := NewAccountInfoStore()
	for _, account := range []string{"keep", "gone"} {
		if err := store.Put("source", account, AccountInfoRecord{Fingerprint: "fp", MaxConnections: 1}); err != nil {
			t.Fatalf("put: %v", err)
		}
	}
	if err := store.Retain([]AccountInfoKey{{SourceID: "source", AccountID: "keep"}}); err != nil {
		t.Fatalf("retain: %v", err)
	}
	if _, ok := store.Get("source", "keep", "fp"); !ok {
		t.Fatal("retained account must survive")
	}
	if _, ok := store.Get("source", "gone", "fp"); ok {
		t.Fatal("removed account must be dropped")
	}
}

func TestAccountInfoStorePersistsPrivatelyWithoutSecrets(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "nested", "account-info.json")
	store := NewFileAccountInfoStore(path)
	if err := store.Put("source", "account", AccountInfoRecord{Fingerprint: "fp", ExpiresUnix: 1893456000, MaxConnections: 3, CheckedUnix: 5}); err != nil {
		t.Fatalf("put: %v", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("expected mode 600, got %v", info.Mode().Perm())
	}
	data, _ := os.ReadFile(path)
	for _, forbidden := range []string{"password", "username", "http"} {
		if strings.Contains(strings.ToLower(string(data)), forbidden) {
			t.Fatalf("persisted account info must not contain %q: %s", forbidden, data)
		}
	}

	reloaded := NewFileAccountInfoStore(path)
	if got, ok := reloaded.Get("source", "account", "fp"); !ok || got.MaxConnections != 3 {
		t.Fatalf("reload lost the record: %+v ok=%v", got, ok)
	}
}

type reverseSealer struct{}

func (reverseSealer) Seal(data []byte) ([]byte, error) { return reverseBytes(data), nil }
func (reverseSealer) Open(data []byte) ([]byte, error) { return reverseBytes(data), nil }

func reverseBytes(data []byte) []byte {
	out := make([]byte, len(data))
	for i, b := range data {
		out[len(data)-1-i] = b
	}
	return out
}

func TestSealedAccountInfoStoreHidesSourceIdentifiersAtRest(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "account-info.sealed")
	store := NewSealedAccountInfoStore(path, reverseSealer{})
	// Source IDs are derived from the provider host and username.
	if err := store.Put("provider-example-seven-user", "seven-user", AccountInfoRecord{Fingerprint: "fp", MaxConnections: 3}); err != nil {
		t.Fatalf("put: %v", err)
	}
	data, _ := os.ReadFile(path)
	if strings.Contains(string(data), "seven-user") || strings.Contains(string(data), "provider-example") {
		t.Fatalf("sealed file leaks identifiers: %q", data)
	}
	reloaded := NewSealedAccountInfoStore(path, reverseSealer{})
	if got, ok := reloaded.Get("provider-example-seven-user", "seven-user", "fp"); !ok || got.MaxConnections != 3 {
		t.Fatalf("sealed reload lost the record: %+v ok=%v", got, ok)
	}
}

func TestAccountInfoStoreIgnoresCorruptFile(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "account-info.json")
	if err := os.WriteFile(path, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	store := NewFileAccountInfoStore(path)
	if _, ok := store.Get("s", "a", "fp"); ok {
		t.Fatal("corrupt file must load as empty")
	}
	if err := store.Put("s", "a", AccountInfoRecord{Fingerprint: "fp"}); err != nil {
		t.Fatalf("a corrupt file must be replaceable: %v", err)
	}
}
