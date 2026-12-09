// Package version carries the build version and the User-Agent every outgoing
// request identifies itself with. Datum's Activity service labels a change by
// the User-Agent the control plane received and nothing else, so a request
// that leaves as Go's default is indistinguishable from any anonymous program.
package version

import (
	"net/http"
	"runtime"
	"strings"
)

// Version is stamped at build time with
// -ldflags "-X github.com/milo-os/assistant/internal/version.Version=v1.2.3".
var Version = "dev"

// Products name the caller in a User-Agent. Activity's classifier keys off
// them, so they are not free to change.
const (
	// Assistant is Patch acting for a user: platform tools and MCP sessions.
	Assistant = "datum-assistant"
	// Controller is the service's own identity: CapabilityBinding reads and
	// status writes, TokenReview and SubjectAccessReview.
	Controller = "datum-assistant-controller"
	// APIServer is assistant-apiserver's delegated authn/authz.
	APIServer = "datum-assistant-apiserver"
	// CLI is the datumctl plugin and the standalone patch binary. The
	// classifier reads datumctl-<plugin> as the CLI.
	CLI = "datumctl-assistant"
)

// UserAgent returns "<product>/<version> (<os>/<arch>)".
func UserAgent(product string) string {
	return product + "/" + sanitize(Version) + " (" + runtime.GOOS + "/" + runtime.GOARCH + ")"
}

// sanitize keeps the version a single User-Agent token: a stray space or
// parenthesis would shift what a parser reads as the product and the comment.
func sanitize(v string) string {
	v = strings.Map(func(r rune) rune {
		switch {
		case r >= 'A' && r <= 'Z', r >= 'a' && r <= 'z', r >= '0' && r <= '9',
			r == '.', r == '_', r == '+', r == '-':
			return r
		}
		return -1
	}, v)
	if v == "" {
		return "dev"
	}
	return v
}

// RoundTripper sets product's User-Agent on requests that carry none.
func RoundTripper(product string, next http.RoundTripper) http.RoundTripper {
	if next == nil {
		next = http.DefaultTransport
	}
	return roundTripper{product: product, next: next}
}

type roundTripper struct {
	product string
	next    http.RoundTripper
}

func (rt roundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Header.Get("User-Agent") == "" {
		req = req.Clone(req.Context())
		req.Header.Set("User-Agent", UserAgent(rt.product))
	}
	return rt.next.RoundTrip(req)
}
