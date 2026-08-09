package auth

// Authenticating a SERVICE, not a person.
//
// Everything else in this package answers "which holistic user is this request", from a session
// cookie the dashboard issued. A hosted session (see internal/shell/hosted.go) has a second
// kind of caller that no cookie can describe: another holistic service, running as its own
// system account, handing remshel the output of a program it is running. It acts on nobody's
// behalf, so it carries no session — and it must not be reachable by a browser at all.
//
// A shared secret is what separates the two. It is read from a file the two service accounts
// can read and nothing else can, exactly the way the shared session secret already is, so it
// belongs to the runtime configuration of an instance and never to a repository.
//
// Fail-closed twice over. Without a secret the provider surface is not "open to everyone", it
// is CLOSED — no session can be opened at all. And a secret too short to be one is refused
// rather than accepted, because a surface that looks configured and is guessable is worse than
// one that is plainly off.

import (
	"crypto/hmac"
	"crypto/sha256"
	"errors"
	"net/http"
	"os"
	"strings"
)

// minProviderSecret is the shortest secret worth calling one. The generated secret is far
// longer; this only catches a hand-edited placeholder.
const minProviderSecret = 24

// ProviderAuth checks the shared secret that identifies a calling service.
type ProviderAuth struct {
	digest [32]byte
	set    bool
}

// LoadProviderSecret reads the service-to-service secret from the runtime configuration:
// REMSHEL_PROVIDER_SECRET_FILE (a path) or REMSHEL_PROVIDER_SECRET (the value itself).
//
// A missing secret is NOT an error — it means this instance runs no provider, and remshel then
// serves shells only. A secret that is present but unusable IS an error: silently disabling the
// surface because somebody left a placeholder in the file would be the kind of quiet gap an
// operator only discovers when a session never appears.
func LoadProviderSecret() ([]byte, error) {
	if path := os.Getenv("REMSHEL_PROVIDER_SECRET_FILE"); path != "" {
		b, err := os.ReadFile(path)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil, nil
			}
			return nil, err
		}
		return checkSecret(strings.TrimSpace(string(b)))
	}
	if env := os.Getenv("REMSHEL_PROVIDER_SECRET"); env != "" {
		return checkSecret(strings.TrimSpace(env))
	}
	return nil, nil
}

func checkSecret(s string) ([]byte, error) {
	if s == "" {
		return nil, nil
	}
	if len(s) < minProviderSecret {
		return nil, errors.New("provider secret is too short to be one")
	}
	return []byte(s), nil
}

// NewProviderAuth builds the checker. A nil or empty secret yields one that refuses everything.
func NewProviderAuth(secret []byte) *ProviderAuth {
	p := &ProviderAuth{}
	if len(secret) > 0 {
		p.digest, p.set = sha256.Sum256(secret), true
	}
	return p
}

// Configured reports whether this instance has a provider secret at all.
func (p *ProviderAuth) Configured() bool { return p != nil && p.set }

// Check authenticates a provider request.
//
// Two conditions, both required. The bearer secret must match — compared over a fixed-size
// digest, in constant time, so neither the secret's length nor how far a guess got can be read
// off the timing. And the request must NOT carry an Origin header: browsers always send one,
// so its absence is what says "this is a service, not a page". A page could not set the bearer
// header cross-origin anyway (remshel answers no CORS preflight), which makes this the second
// of two independent reasons the provider surface is out of a browser's reach.
func (p *ProviderAuth) Check(r *http.Request) bool {
	if !p.Configured() || r.Header.Get("Origin") != "" {
		return false
	}
	presented, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok {
		return false
	}
	got := sha256.Sum256([]byte(strings.TrimSpace(presented)))
	return hmac.Equal(got[:], p.digest[:])
}
