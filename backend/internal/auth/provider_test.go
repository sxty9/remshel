package auth

import (
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

// The provider surface is reached by services and by nothing else. These pin down both halves
// of that: the secret has to be right, and the caller has to not be a browser.
func TestProviderCheck(t *testing.T) {
	const secret = "a-provider-secret-long-enough-to-be-one"
	p := NewProviderAuth([]byte(secret))

	for _, tc := range []struct {
		name          string
		authorization string
		origin        string
		want          bool
	}{
		{"the right secret", "Bearer " + secret, "", true},
		{"the right secret, padded", "Bearer  " + secret + " ", "", true},
		{"no header at all", "", "", false},
		{"the wrong secret", "Bearer not-the-secret-but-long-enough", "", false},
		{"a prefix of the secret", "Bearer " + secret[:10], "", false},
		{"the secret without the scheme", secret, "", false},
		{"another scheme", "Basic " + secret, "", false},
		{"the right secret, from a page", "Bearer " + secret, "https://example.invalid", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest("POST", "/", nil)
			if tc.authorization != "" {
				r.Header.Set("Authorization", tc.authorization)
			}
			if tc.origin != "" {
				r.Header.Set("Origin", tc.origin)
			}
			if got := p.Check(r); got != tc.want {
				t.Fatalf("Check = %t, want %t", got, tc.want)
			}
		})
	}
}

// An instance that configures no provider has the surface SHUT, not standing open: without a
// secret nothing authenticates, including a request that presents none.
func TestWithoutASecretNothingAuthenticates(t *testing.T) {
	for _, p := range []*ProviderAuth{NewProviderAuth(nil), NewProviderAuth([]byte(""))} {
		if p.Configured() {
			t.Fatal("an empty secret counts as configured")
		}
		r := httptest.NewRequest("POST", "/", nil)
		if p.Check(r) {
			t.Fatal("a request with no credentials was accepted")
		}
		r.Header.Set("Authorization", "Bearer ")
		if p.Check(r) {
			t.Fatal("an empty bearer token was accepted")
		}
	}
}

func TestLoadProviderSecret(t *testing.T) {
	const good = "a-provider-secret-long-enough-to-be-one"

	t.Run("from the environment", func(t *testing.T) {
		t.Setenv("REMSHEL_PROVIDER_SECRET", good)
		got, err := LoadProviderSecret()
		if err != nil || string(got) != good {
			t.Fatalf("got %q, %v", got, err)
		}
	})

	t.Run("from a file", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "secret")
		if err := os.WriteFile(path, []byte(good+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("REMSHEL_PROVIDER_SECRET_FILE", path)
		got, err := LoadProviderSecret()
		if err != nil || string(got) != good {
			t.Fatalf("got %q, %v", got, err)
		}
	})

	// A file that is not there means this instance runs no provider — an ordinary state, not a
	// fault. remshel then serves shells and says the hosted surface is off.
	t.Run("no file", func(t *testing.T) {
		t.Setenv("REMSHEL_PROVIDER_SECRET_FILE", filepath.Join(t.TempDir(), "absent"))
		got, err := LoadProviderSecret()
		if err != nil || got != nil {
			t.Fatalf("got %q, %v", got, err)
		}
	})

	// A secret that is present but too short to be one is refused rather than accepted: a
	// surface that looks configured and is guessable is worse than one that is plainly off.
	t.Run("a placeholder", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "secret")
		if err := os.WriteFile(path, []byte("changeme\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("REMSHEL_PROVIDER_SECRET_FILE", path)
		if _, err := LoadProviderSecret(); err == nil {
			t.Fatal("a placeholder was accepted as a secret")
		}
	})

	t.Run("an empty file", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "secret")
		if err := os.WriteFile(path, []byte("  \n"), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("REMSHEL_PROVIDER_SECRET_FILE", path)
		got, err := LoadProviderSecret()
		if err != nil || got != nil {
			t.Fatalf("got %q, %v", got, err)
		}
	})
}
