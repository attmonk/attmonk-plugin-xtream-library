package app

import (
	"context"
	"time"

	"github.com/attmonk/attmonk-plugin-xtream-library/internal/cache"
	"github.com/attmonk/attmonk-plugin-xtream-library/internal/config"
	"github.com/attmonk/attmonk-plugin-xtream-library/internal/upstream/xtream"
)

// accountInfoTimeout bounds each account's login call during a sync so one
// slow provider cannot hold up the refresh.
const accountInfoTimeout = 8 * time.Second

// xtreamAccountInfoClient is implemented by the real provider client. Clients
// that cannot report account details (test doubles, older builds) are skipped.
type xtreamAccountInfoClient interface {
	Authenticate(ctx context.Context) (xtream.AccountInfo, error)
}

// refreshAccountInfo reads expiry and connection counts for each enabled
// account of source with the provider's login call, the only provider request
// that reports them; catalog requests do not. A failed or rejected lookup
// keeps the last known record and never fails the sync. Errors are dropped on
// purpose: they describe the provider, and nothing here needs to log them.
func (s *Service) refreshAccountInfo(ctx context.Context, source config.XtreamSource, nowUnix int64) {
	if s.accountInfo == nil || hasTightDeadline(ctx) {
		return
	}
	for _, account := range source.AllAccounts() {
		if !account.Enabled && !account.Catalog {
			continue
		}
		if ctx.Err() != nil || hasTightDeadline(ctx) {
			return
		}
		reporter, ok := s.xtreamFactory(source.BaseURL, account.Username, account.Password).(xtreamAccountInfoClient)
		if !ok {
			continue
		}
		lookupCtx, cancel := context.WithTimeout(ctx, accountInfoTimeout)
		info, err := reporter.Authenticate(lookupCtx)
		cancel()
		if err != nil {
			continue
		}
		_ = s.accountInfo.Put(source.ID, account.ID, cache.AccountInfoRecord{
			Fingerprint:       config.AccountInfoFingerprint(source.BaseURL, account.Username),
			ExpiresUnix:       info.ExpiresUnix,
			MaxConnections:    info.MaxConnections,
			ActiveConnections: info.ActiveConnections,
			CheckedUnix:       nowUnix,
		})
	}
}

// retainAccountInfo forgets accounts that are no longer configured.
func (s *Service) retainAccountInfo(sources []config.XtreamSource) {
	if s.accountInfo == nil {
		return
	}
	keep := make([]cache.AccountInfoKey, 0, len(sources))
	for _, source := range sources {
		for _, account := range source.AllAccounts() {
			keep = append(keep, cache.AccountInfoKey{SourceID: source.ID, AccountID: account.ID})
		}
	}
	_ = s.accountInfo.Retain(keep)
}
