package version

import (
	"net/http"
	"net/http/httptest"
	"runtime"
	"testing"
)

func setVersion(t *testing.T, v string) {
	t.Helper()
	prev := Version
	Version = v
	t.Cleanup(func() { Version = prev })
}

func TestUserAgent(t *testing.T) {
	platform := " (" + runtime.GOOS + "/" + runtime.GOARCH + ")"
	cases := []struct {
		name    string
		version string
		want    string
	}{
		{"release", "v1.2.3", "datum-assistant/v1.2.3" + platform},
		{"ci build", "v0.0.0-pr-12-20260101-000000", "datum-assistant/v0.0.0-pr-12-20260101-000000" + platform},
		{"build metadata", "1.2.3+build.5_x", "datum-assistant/1.2.3+build.5_x" + platform},
		{"unsafe characters dropped", "v1.2.3 (dirty)/x\n", "datum-assistant/v1.2.3dirtyx" + platform},
		{"empty", "", "datum-assistant/dev" + platform},
		{"nothing usable", " ()/", "datum-assistant/dev" + platform},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			setVersion(t, tc.version)
			if got := UserAgent(Assistant); got != tc.want {
				t.Fatalf("UserAgent() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestRoundTripper(t *testing.T) {
	setVersion(t, "v1.2.3")
	var got string
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		got = r.Header.Get("User-Agent")
	}))
	defer srv.Close()
	client := &http.Client{Transport: RoundTripper(CLI, nil)}

	t.Run("sets the header when the caller has not", func(t *testing.T) {
		req, _ := http.NewRequest(http.MethodGet, srv.URL, nil)
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if want := UserAgent(CLI); got != want {
			t.Fatalf("User-Agent = %q, want %q", got, want)
		}
		if ua := req.Header.Get("User-Agent"); ua != "" {
			t.Fatalf("the caller's request was mutated: User-Agent = %q", ua)
		}
	})

	t.Run("keeps the caller's own", func(t *testing.T) {
		req, _ := http.NewRequest(http.MethodGet, srv.URL, nil)
		req.Header.Set("User-Agent", "something-else/1")
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if got != "something-else/1" {
			t.Fatalf("User-Agent = %q, want the caller's", got)
		}
	})
}
