package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	authorizationv1 "k8s.io/api/authorization/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apiserver/pkg/server/options"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	"github.com/milo-os/assistant/internal/config"
)

// validate guards the one hard requirement to start: a conversation-store DSN.
// Everything else (auth, serving) is defaulted by RecommendedOptions.
func TestServerOptionsValidate(t *testing.T) {
	cases := []struct {
		name    string
		dsn     string
		wantErr bool
	}{
		{"has dsn", "postgres://u:p@h:5432/db", false},
		{"empty dsn", "", true},
		{"whitespace-only dsn", "   ", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			o := &serverOptions{PostgresDSN: tc.dsn}
			err := o.validate()
			if (err != nil) != tc.wantErr {
				t.Fatalf("validate() err = %v, wantErr = %v", err, tc.wantErr)
			}
		})
	}
}

// Milo's aggregator sends the caller's UID in X-Remote-Uid, and this server
// only reads it when --requestheader-uid-headers names that header — which the
// generic apiserver accepts only while the RemoteRequestHeaderUID gate is on.
// It is Beta/default-on from 1.33, so nothing sets it explicitly; this asserts
// that stays true, because the failure it causes is both total and silent from
// here. A caller whose UID we drop produces a SubjectAccessReview with no UID,
// Milo's OpenFGA authorizer answers that with an error rather than a decision,
// and every request we serve is denied — logged only in another cluster's
// webhook, and indistinguishable from a missing IAM grant.
func TestRequestHeaderUIDHeadersAccepted(t *testing.T) {
	opts := options.NewDelegatingAuthenticationOptions()
	opts.RequestHeader.ClientCAFile = "/etc/kubernetes/pki/trust/ca.crt"
	opts.RequestHeader.UIDHeaders = []string{"X-Remote-Uid"}

	if errs := opts.RequestHeader.Validate(); len(errs) > 0 {
		t.Fatalf("--requestheader-uid-headers rejected, so the caller's UID would "+
			"be dropped and Milo would deny every request: %v", errs)
	}
}

// The delegated clients are built by client-go, which stamps its own default
// User-Agent outside any custom round tripper. This drives a real clientset
// through the wrapper the options carry, because a wrapper that merely
// defaulted the header would be silently overruled.
func TestDelegatedClientsIdentifyThisServer(t *testing.T) {
	var got string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Get("User-Agent")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"kind":"SubjectAccessReview","apiVersion":"authorization.k8s.io/v1"}`))
	}))
	defer srv.Close()

	o := newServerOptions()
	if o.Recommended.Authentication.CustomRoundTripperFn == nil {
		t.Fatal("delegated authentication has no User-Agent round tripper")
	}
	cfg := &rest.Config{Host: srv.URL}
	cfg.Wrap(o.Recommended.Authorization.CustomRoundTripperFn)
	client, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		t.Fatalf("NewForConfig: %v", err)
	}
	_, err = client.AuthorizationV1().SubjectAccessReviews().Create(context.Background(),
		&authorizationv1.SubjectAccessReview{}, metav1.CreateOptions{})
	if err != nil {
		t.Fatalf("SubjectAccessReview: %v", err)
	}
	if !strings.HasPrefix(got, "datum-assistant-apiserver/") {
		t.Fatalf("User-Agent = %q", got)
	}
}

// The endpoint resource advertises the same normalized address the agent card
// and usage events use, and nothing at all when PUBLIC_BASE_URL is unset.
func TestAdvertisedBaseURL(t *testing.T) {
	cases := []struct {
		name string
		env  string
		cfg  string
		want string
	}{
		{"set, trailing slash trimmed by config", "https://assistant.example.com/", "https://assistant.example.com", "https://assistant.example.com"},
		{"unset ignores the localhost fallback", "", "http://localhost:7820", ""},
		{"blank counts as unset", "  ", "http://localhost:7820", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			getenv := func(key string) string {
				if key == "PUBLIC_BASE_URL" {
					return tc.env
				}
				return ""
			}
			got := advertisedBaseURL(getenv, &config.Config{PublicBaseURL: tc.cfg})
			if got != tc.want {
				t.Fatalf("advertisedBaseURL = %q, want %q", got, tc.want)
			}
		})
	}
}
