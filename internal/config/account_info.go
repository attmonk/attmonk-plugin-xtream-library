package config

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"time"
)

// Where an account's effective connection limit comes from.
const (
	ConnectionLimitFromAdmin    = "admin"
	ConnectionLimitFromProvider = "provider"
	ConnectionLimitUnknown      = "none"
)

// Expiry states reported for an account whose provider gave an expiry date.
const (
	AccountExpiryOK       = "ok"
	AccountExpiryExpiring = "expiring"
	AccountExpiryExpired  = "expired"

	// AccountExpiryWarningWindow is how long before expiry an account is
	// flagged as expiring.
	AccountExpiryWarningWindow = 7 * 24 * time.Hour
)

// AllAccounts lists every account of the source, enabled or not, including the
// implicit catalog account of a source that has no explicit account list.
func (s XtreamSource) AllAccounts() []XtreamAccount {
	if len(s.Accounts) > 0 {
		return s.Accounts
	}
	if account, ok := s.EffectiveCatalogAccount(); ok {
		return []XtreamAccount{account}
	}
	return nil
}

// EffectiveConnectionLimit is the limit that applies to the account and where
// it comes from. A positive admin value always wins; the provider's reported
// max_connections only fills in when the admin has left the limit unset (0).
// It never changes the stored admin value.
func (a XtreamAccount) EffectiveConnectionLimit(providerMax int) (int, string) {
	if a.ConnectionLimit > 0 {
		return a.ConnectionLimit, ConnectionLimitFromAdmin
	}
	if providerMax > 0 {
		return providerMax, ConnectionLimitFromProvider
	}
	return 0, ConnectionLimitUnknown
}

// ConnectionBudget is the sum of the effective limits of the accounts that
// play streams. It is unknown (false) when there are no such accounts or any
// of them has no known limit, since that account could carry any number of
// streams.
func (s XtreamSource) ConnectionBudget(providerMax func(XtreamAccount) int) (int, bool) {
	accounts := s.EffectivePlaybackAccounts()
	if len(accounts) == 0 {
		return 0, false
	}
	total := 0
	for _, account := range accounts {
		provider := 0
		if providerMax != nil {
			provider = providerMax(account)
		}
		limit, _ := account.EffectiveConnectionLimit(provider)
		if limit <= 0 {
			return 0, false
		}
		total += limit
	}
	return total, true
}

// AccountExpiryStatus classifies an expiry date: "" when none is known,
// "expired" once it has passed, "expiring" inside the warning window, and
// "ok" otherwise.
func AccountExpiryStatus(expiresUnix, nowUnix int64) string {
	switch {
	case expiresUnix <= 0:
		return ""
	case expiresUnix <= nowUnix:
		return AccountExpiryExpired
	case expiresUnix-nowUnix <= int64(AccountExpiryWarningWindow/time.Second):
		return AccountExpiryExpiring
	default:
		return AccountExpiryOK
	}
}

// AccountInfoFingerprint identifies the provider login an account's stored
// info was read with, without revealing it. Info read for one server and
// username is never applied to another after the admin edits the account.
func AccountInfoFingerprint(baseURL, username string) string {
	identity := strings.TrimRight(strings.TrimSpace(baseURL), "/") + "\n" + strings.TrimSpace(username)
	sum := sha256.Sum256([]byte(identity))
	return hex.EncodeToString(sum[:8])
}
