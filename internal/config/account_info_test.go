package config

import (
	"strings"
	"testing"
	"time"
)

func TestEffectiveConnectionLimitNeverOverridesAdminValue(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name     string
		admin    int
		provider int
		want     int
		source   string
	}{
		{"admin wins over a larger provider value", 1, 5, 1, ConnectionLimitFromAdmin},
		{"admin wins over a smaller provider value", 4, 2, 4, ConnectionLimitFromAdmin},
		{"admin value without provider info", 3, 0, 3, ConnectionLimitFromAdmin},
		{"provider prefills when admin has not set one", 0, 3, 3, ConnectionLimitFromProvider},
		{"nothing known", 0, 0, 0, ConnectionLimitUnknown},
		{"negative admin value counts as unset", -1, 2, 2, ConnectionLimitFromProvider},
		{"negative provider value is ignored", 0, -2, 0, ConnectionLimitUnknown},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			account := XtreamAccount{ID: "a", ConnectionLimit: tc.admin}
			got, source := account.EffectiveConnectionLimit(tc.provider)
			if got != tc.want || source != tc.source {
				t.Fatalf("got (%d, %q), want (%d, %q)", got, source, tc.want, tc.source)
			}
			if account.ConnectionLimit != tc.admin {
				t.Fatalf("computing the effective limit mutated the admin value: %d", account.ConnectionLimit)
			}
		})
	}
}

func TestConnectionBudgetSumsEnabledPlaybackAccounts(t *testing.T) {
	t.Parallel()

	provider := map[string]int{"catalog": 2, "backup": 3, "off": 50, "incompatible": 40, "unknown": 0}
	lookup := func(account XtreamAccount) int { return provider[account.ID] }
	source := XtreamSource{ID: "s", Enabled: true, Accounts: []XtreamAccount{
		{ID: "catalog", Enabled: true, Catalog: true, Compatible: true},
		{ID: "backup", Enabled: true, Compatible: true, ConnectionLimit: 1},
		{ID: "off", Enabled: false, Compatible: true},
		{ID: "incompatible", Enabled: true, Compatible: false},
	}}
	total, known := source.ConnectionBudget(lookup)
	if !known || total != 3 {
		t.Fatalf("expected budget 3 (2 provider + 1 admin), got %d known=%v", total, known)
	}

	source.Accounts = append(source.Accounts, XtreamAccount{ID: "unknown", Enabled: true, Compatible: true})
	if total, known := source.ConnectionBudget(lookup); known {
		t.Fatalf("an account with no known limit makes the budget unknown, got %d", total)
	}

	if total, known := (XtreamSource{ID: "empty"}).ConnectionBudget(lookup); known || total != 0 {
		t.Fatalf("no accounts means no known budget, got %d known=%v", total, known)
	}
}

func TestAccountExpiryStatusWarnsWithinSevenDays(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC).Unix()
	day := int64(24 * 60 * 60)
	cases := []struct {
		name    string
		expires int64
		want    string
	}{
		{"no expiry reported", 0, ""},
		{"far in the future", now + 90*day, AccountExpiryOK},
		{"just outside the window", now + 7*day + 1, AccountExpiryOK},
		{"exactly seven days", now + 7*day, AccountExpiryExpiring},
		{"tomorrow", now + day, AccountExpiryExpiring},
		{"one second left", now + 1, AccountExpiryExpiring},
		{"expires right now", now, AccountExpiryExpired},
		{"expired yesterday", now - day, AccountExpiryExpired},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := AccountExpiryStatus(tc.expires, now); got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestAccountInfoFingerprintTracksServerAndUsernameOnly(t *testing.T) {
	t.Parallel()

	first := AccountInfoFingerprint("https://provider.example/", "demo")
	if first == "" || strings.Contains(first, "demo") || strings.Contains(first, "provider") {
		t.Fatalf("fingerprint must be opaque, got %q", first)
	}
	if AccountInfoFingerprint(" https://provider.example ", " demo ") != first {
		t.Fatal("whitespace and a trailing slash must not change the fingerprint")
	}
	if AccountInfoFingerprint("https://provider.example", "other") == first || AccountInfoFingerprint("https://other.example", "demo") == first {
		t.Fatal("a different server or username must change the fingerprint")
	}
}
