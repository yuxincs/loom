// Package webhook posts signed JSON events to destinations configured on the server.
package webhook

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"net/netip"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"unicode"

	"github.com/yuxincs/loom/backend/internal/jsonutil"
)

// Target keeps the destination and optional signing key out of workflow definitions.
type Target struct {
	url    string
	secret []byte
}

// Binding changes when a URL changes. Rotating only the signing key preserves deliveries.
func (t Target) Binding() []byte {
	hash := sha256.Sum256([]byte(t.url))
	return hash[:]
}

var validAlias = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)

// Parse accepts a map of aliases to {url, secret?}. Never echo configuration
// values or URL parsing errors. Even a path or query can contain a credential.
func Parse(raw string) (map[string]Target, error) {
	targets := make(map[string]Target)
	if raw == "" {
		return targets, nil
	}
	var config jsonutil.Fields
	if err := json.Unmarshal([]byte(raw), &config); err != nil {
		return nil, errors.New("LOOM_WEBHOOKS must be a JSON object of named webhook targets")
	}
	for name := range config {
		var fields jsonutil.Fields
		var address, secret string
		if !validAlias.MatchString(name) || !config.Read(name, &fields) || !fields.Read("url", &address) ||
			!validURL(address) {
			return nil, errors.New("Invalid LOOM_WEBHOOKS target. Use an alias of 1–64 letters, digits, dots, underscores or hyphens and an HTTPS or loopback URL")
		}
		if len(fields) > 1 && (len(fields) != 2 || !fields.Read("secret", &secret) || strings.TrimSpace(secret) == "") {
			return nil, errors.New("Each LOOM_WEBHOOKS target accepts only a URL and an optional nonempty signing secret")
		}
		targets[name] = Target{url: address, secret: []byte(secret)}
	}
	return targets, nil
}

func validURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || u.User != nil || strings.Contains(raw, "#") ||
		strings.IndexFunc(raw, unicode.IsSpace) >= 0 || strings.HasSuffix(u.Host, ":") {
		return false
	}
	if port := u.Port(); port != "" {
		if n, err := strconv.ParseUint(port, 10, 16); err != nil || n == 0 {
			return false
		}
	}
	ip, err := netip.ParseAddr(u.Hostname())
	local := err == nil && ip.Zone() == "" && ip.IsLoopback()
	if loopbackOnly && !local {
		return false
	}
	return u.Scheme == "https" || local && u.Scheme == "http"
}
