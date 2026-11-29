package xtream

import (
	"encoding/json"
	"math"
	"strconv"
	"strings"
)

const (
	// Values outside these bounds are provider noise (for example a
	// far-future sentinel or a connection count in the millions), so they are
	// dropped rather than shown or applied as a limit.
	maxAccountExpiryUnix       = 253402300799 // 9999-12-31T23:59:59Z
	maxAccountConnectionsValue = 10000
)

// UserInfo is the user_info block of the player_api.php login response.
// Providers send the numeric fields as strings, numbers, null or not at all,
// so they stay raw until AccountInfo reads them.
type UserInfo struct {
	Auth           json.RawMessage `json:"auth"`
	Status         string          `json:"status"`
	ExpDate        json.RawMessage `json:"exp_date"`
	MaxConnections json.RawMessage `json:"max_connections"`
	ActiveCons     json.RawMessage `json:"active_cons"`
}

// AccountInfo is what a provider reports about one account. Zero means
// "not reported": no expiry date (null, "0" or missing), no connection limit,
// no active connections. It never carries credentials.
type AccountInfo struct {
	ExpiresUnix       int64
	MaxConnections    int
	ActiveConnections int
}

// AccountInfo extracts the account details, treating anything missing,
// malformed, negative or implausible as not reported.
func (u UserInfo) AccountInfo() AccountInfo {
	info := AccountInfo{}
	if value, ok := wholeNumber(u.ExpDate); ok && value <= maxAccountExpiryUnix {
		info.ExpiresUnix = value
	}
	if value, ok := wholeNumber(u.MaxConnections); ok && value <= maxAccountConnectionsValue {
		info.MaxConnections = int(value)
	}
	if value, ok := wholeNumber(u.ActiveCons); ok && value <= maxAccountConnectionsValue {
		info.ActiveConnections = int(value)
	}
	return info
}

// wholeNumber reads a JSON number or numeric string as a positive whole
// number. It reports false for null, empty, zero, negative, fractional-only,
// non-numeric and other JSON types.
func wholeNumber(raw json.RawMessage) (int64, bool) {
	text := strings.TrimSpace(string(raw))
	if text == "" || text == "null" {
		return 0, false
	}
	if strings.HasPrefix(text, `"`) {
		var unquoted string
		if err := json.Unmarshal(raw, &unquoted); err != nil {
			return 0, false
		}
		text = strings.TrimSpace(unquoted)
	}
	if text == "" {
		return 0, false
	}
	if value, err := strconv.ParseInt(text, 10, 64); err == nil {
		return value, value > 0
	}
	// "1893456000.0" and "2e0" are numbers some panels emit.
	number, err := strconv.ParseFloat(text, 64)
	if err != nil || math.IsNaN(number) || math.IsInf(number, 0) || number < 1 || number > float64(math.MaxInt64/2) {
		return 0, false
	}
	return int64(number), true
}
