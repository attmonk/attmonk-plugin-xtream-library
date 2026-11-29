package plugin

import (
	"time"

	"github.com/attmonk/attmonk-plugin-xtream-library/internal/cache"
	"github.com/attmonk/attmonk-plugin-xtream-library/internal/config"
	"github.com/attmonk/attmonk-plugin-xtream-library/internal/upstream/xtream"
)

// accountInfoView is what the admin pages show about one account's provider
// details. It carries numbers and a status only: no credentials, no provider
// URL, and no username.
type accountInfoView struct {
	ExpiresUnix               int64  `json:"expiresUnix,omitempty"`
	ExpiryStatus              string `json:"expiryStatus,omitempty"`
	ProviderMaxConnections    int    `json:"providerMaxConnections,omitempty"`
	ProviderActiveConnections int    `json:"providerActiveConnections,omitempty"`
	InfoCheckedUnix           int64  `json:"infoCheckedUnix,omitempty"`
}

func newAccountInfoView(expiresUnix int64, maxConnections, activeConnections int, checkedUnix, nowUnix int64) accountInfoView {
	return accountInfoView{
		ExpiresUnix:               expiresUnix,
		ExpiryStatus:              config.AccountExpiryStatus(expiresUnix, nowUnix),
		ProviderMaxConnections:    maxConnections,
		ProviderActiveConnections: activeConnections,
		InfoCheckedUnix:           checkedUnix,
	}
}

func (s *HTTPRoutesServer) now() time.Time {
	if s.clock != nil {
		return s.clock()
	}
	return time.Now()
}

// setAccountInfo makes store this server's account info and lets the playback
// pool apply the provider's connection limit. Each tenant gets its own store.
func (s *HTTPRoutesServer) setAccountInfo(store *cache.AccountInfoStore) {
	s.accountInfo = store
	s.accountPool.providerMax = s.providerMaxConnections
}

// WithAccountInfo attaches the shared server's account info store.
func (s *HTTPRoutesServer) WithAccountInfo(store *cache.AccountInfoStore) *HTTPRoutesServer {
	s.setAccountInfo(store)
	return s
}

func (s *HTTPRoutesServer) providerInfo(source config.XtreamSource, account config.XtreamAccount) (cache.AccountInfoRecord, bool) {
	return s.accountInfo.Get(source.ID, account.ID, config.AccountInfoFingerprint(source.BaseURL, account.Username))
}

// providerMaxConnections is the max_connections the provider last reported for
// the account, or 0 when none is known.
func (s *HTTPRoutesServer) providerMaxConnections(source config.XtreamSource, account config.XtreamAccount) int {
	record, _ := s.providerInfo(source, account)
	return record.MaxConnections
}

// accountInfoViewFor describes an account from the stored info.
func (s *HTTPRoutesServer) accountInfoViewFor(source config.XtreamSource, account config.XtreamAccount) accountInfoView {
	record, ok := s.providerInfo(source, account)
	if !ok {
		return accountInfoView{}
	}
	return newAccountInfoView(record.ExpiresUnix, record.MaxConnections, record.ActiveConnections, record.CheckedUnix, s.now().Unix())
}

// connectionBudget is the number of streams the enabled sources can play at
// once: the sum, over enabled accounts, of each account's effective limit.
// It is 0 (unknown) when there are no enabled sources or any enabled account
// has no known limit, so callers keep their default.
func (s *HTTPRoutesServer) connectionBudget() int {
	sources := s.enabledSources()
	if len(sources) == 0 {
		return 0
	}
	total := 0
	for _, source := range sources {
		budget, known := source.ConnectionBudget(func(account config.XtreamAccount) int {
			return s.providerMaxConnections(source, account)
		})
		if !known {
			return 0
		}
		total += budget
	}
	return total
}

// enabledSources lists this server's enabled sources: the shared registry on
// the shared server, the user's own on a tenant.
func (s *HTTPRoutesServer) enabledSources() []config.XtreamSource {
	if s.sourceRegistry == nil || s.settingsProvider == nil {
		return nil
	}
	// Leftover Xtream sources must not cap playback in another source mode.
	if s.settingsProvider().SourceMode != config.SourceModeXtream {
		return nil
	}
	sources, err := s.mutableSourceRegistry()
	if err != nil {
		return nil
	}
	enabled := make([]config.XtreamSource, 0, len(sources))
	for _, source := range sources {
		if source.Enabled {
			enabled = append(enabled, source)
		}
	}
	return enabled
}

// retainAccountInfo forgets accounts that are no longer in the saved sources.
func (s *HTTPRoutesServer) retainAccountInfo(sources []config.XtreamSource) {
	keep := make([]cache.AccountInfoKey, 0, len(sources))
	for _, source := range sources {
		for _, account := range source.AllAccounts() {
			keep = append(keep, cache.AccountInfoKey{SourceID: source.ID, AccountID: account.ID})
		}
	}
	_ = s.accountInfo.Retain(keep)
}

// recordTestedAccount stores what a connection test learned, but only for an
// account that is already saved with the same server and username. A test of
// unsaved credentials says nothing about the saved account.
func (s *HTTPRoutesServer) recordTestedAccount(saved []config.XtreamSource, candidate config.XtreamSource, account config.XtreamAccount, info xtream.AccountInfo) {
	for _, source := range saved {
		if source.ID != candidate.ID || source.BaseURL != candidate.BaseURL {
			continue
		}
		for _, existing := range source.AllAccounts() {
			if existing.ID == account.ID && existing.Username == account.Username {
				_ = s.accountInfo.Put(source.ID, existing.ID, cache.AccountInfoRecord{
					Fingerprint:       config.AccountInfoFingerprint(source.BaseURL, existing.Username),
					ExpiresUnix:       info.ExpiresUnix,
					MaxConnections:    info.MaxConnections,
					ActiveConnections: info.ActiveConnections,
					CheckedUnix:       s.now().Unix(),
				})
				return
			}
		}
	}
}
