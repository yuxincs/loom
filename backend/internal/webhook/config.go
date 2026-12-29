// Package webhook stores private destinations and posts signed JSON events.
package webhook

import (
	"crypto/sha256"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"unicode"

	"github.com/yuxincs/loom/backend/internal/problem"
)

// Target keeps the destination and optional signing key out of workflow definitions.
type Target struct {
	url    string
	host   string
	secret []byte
}

// Summary is the only part of a saved receiver that clients can read.
type Summary struct {
	Host   string `json:"host"`
	Signed bool   `json:"signed"`
}

func (t Target) Summary() Summary {
	return Summary{Host: t.host, Signed: len(t.secret) > 0}
}

func NewTarget(address, secret string) (Target, error) {
	u, err := url.Parse(address)
	if err != nil || !validURL(address, u) {
		return Target{}, problem.New(problem.Invalid, "Use an HTTPS URL or a loopback IP address without credentials or a fragment")
	}
	if secret != "" && strings.TrimSpace(secret) == "" {
		return Target{}, problem.New(problem.Invalid, "A signing secret cannot be only whitespace")
	}
	return Target{url: address, host: u.Host, secret: []byte(secret)}, nil
}

func (t Target) WithSecret(secret string) (Target, error) {
	return NewTarget(t.url, secret)
}

// Binding changes when a URL changes. Rotating only the signing key preserves deliveries.
func (t Target) Binding() []byte {
	hash := sha256.Sum256([]byte(t.url))
	return hash[:]
}

func validURL(raw string, u *url.URL) bool {
	if u.Hostname() == "" || u.User != nil || strings.Contains(raw, "#") ||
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
