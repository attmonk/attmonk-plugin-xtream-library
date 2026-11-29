package xtream

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestParseAccountInfoHandlesProviderVariants(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		body string
		want AccountInfo
	}{
		{"string numbers", `{"user_info":{"auth":1,"exp_date":"1893456000","max_connections":"3","active_cons":"1"}}`, AccountInfo{ExpiresUnix: 1893456000, MaxConnections: 3, ActiveConnections: 1}},
		{"json numbers", `{"user_info":{"auth":1,"exp_date":1893456000,"max_connections":2,"active_cons":0}}`, AccountInfo{ExpiresUnix: 1893456000, MaxConnections: 2}},
		{"null expiry means none", `{"user_info":{"auth":1,"exp_date":null,"max_connections":"1","active_cons":"0"}}`, AccountInfo{MaxConnections: 1}},
		{"zero string expiry means none", `{"user_info":{"auth":1,"exp_date":"0","max_connections":"1"}}`, AccountInfo{MaxConnections: 1}},
		{"empty string expiry means none", `{"user_info":{"auth":1,"exp_date":"","max_connections":""}}`, AccountInfo{}},
		{"missing fields", `{"user_info":{"auth":1}}`, AccountInfo{}},
		{"missing user_info", `{}`, AccountInfo{}},
		{"far-future expiry is ignored", `{"user_info":{"auth":1,"exp_date":"99999999999999","max_connections":"1"}}`, AccountInfo{MaxConnections: 1}},
		{"malformed strings", `{"user_info":{"auth":1,"exp_date":"soon","max_connections":"many","active_cons":"x"}}`, AccountInfo{}},
		{"wrong json types", `{"user_info":{"auth":1,"exp_date":{"a":1},"max_connections":[1],"active_cons":true}}`, AccountInfo{}},
		{"negative values dropped", `{"user_info":{"auth":1,"exp_date":"-5","max_connections":"-2","active_cons":"-1"}}`, AccountInfo{}},
		{"absurd values dropped", `{"user_info":{"auth":1,"exp_date":"99999999999999999999","max_connections":"999999","active_cons":"999999"}}`, AccountInfo{}},
		{"float seconds", `{"user_info":{"auth":1,"exp_date":"1893456000.0","max_connections":"2.0"}}`, AccountInfo{ExpiresUnix: 1893456000, MaxConnections: 2}},
		{"padded string", `{"user_info":{"auth":1,"exp_date":" 1893456000 ","max_connections":" 4 "}}`, AccountInfo{ExpiresUnix: 1893456000, MaxConnections: 4}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var envelope struct {
				UserInfo UserInfo `json:"user_info"`
			}
			if err := json.Unmarshal([]byte(tc.body), &envelope); err != nil {
				t.Fatalf("decode: %v", err)
			}
			if got := envelope.UserInfo.AccountInfo(); got != tc.want {
				t.Fatalf("got %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestAuthenticateReturnsAccountInfoWithoutExtraCalls(t *testing.T) {
	t.Parallel()

	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.URL.Query().Get("action") != "" {
			t.Errorf("authentication must not use a catalog action, got %q", r.URL.Query().Get("action"))
		}
		_, _ = w.Write([]byte(`{"user_info":{"auth":1,"status":"Active","exp_date":"1893456000","max_connections":"2","active_cons":"1"}}`))
	}))
	t.Cleanup(server.Close)

	info, err := NewClient(server.URL, "demo", "secret").Authenticate(t.Context())
	if err != nil {
		t.Fatalf("authenticate: %v", err)
	}
	if info != (AccountInfo{ExpiresUnix: 1893456000, MaxConnections: 2, ActiveConnections: 1}) {
		t.Fatalf("unexpected info %+v", info)
	}
	if calls != 1 {
		t.Fatalf("expected one provider call, got %d", calls)
	}
}

func TestAuthenticateRejectedAccountLeaksNothing(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"user_info":{"auth":0,"status":"Expired","exp_date":"1","max_connections":"9"}}`))
	}))
	t.Cleanup(server.Close)

	info, err := NewClient(server.URL, "demo-user", "demo-secret").Authenticate(t.Context())
	if err == nil {
		t.Fatal("expected a rejected account to fail")
	}
	if info != (AccountInfo{}) {
		t.Fatalf("a rejected account must not report info, got %+v", info)
	}
	for _, secret := range []string{"demo-user", "demo-secret", server.URL} {
		if strings.Contains(err.Error(), secret) {
			t.Fatalf("error leaks %q: %v", secret, err)
		}
	}
}
