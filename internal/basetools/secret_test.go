package basetools_test

import (
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"

	"github.com/milo-os/assistant/internal/basetools"
)

const (
	secretDiscovery = `{"resources":[{"name":"secrets","kind":"Secret","namespaced":true}]}`

	storedPassword = "stored-hunter2"
	storedCert     = "stored-certificate"
	typedPassword  = "typed-hunter3"

	secretName = "db"
)

func b64(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }

// storedSecret is a Secret as the platform returns it.
func storedSecret() string {
	raw, _ := json.Marshal(map[string]any{
		"apiVersion": "v1", "kind": "Secret", "type": "Opaque",
		"metadata": map[string]any{"name": secretName, "namespace": "default", "resourceVersion": "7"},
		"data":     map[string]string{"password": b64(storedPassword), "tls.crt": b64(storedCert)},
	})
	return string(raw)
}

func secretPlatform(t *testing.T) *platform {
	return newPlatform(t).
		route("/api/v1", ok(secretDiscovery)).
		route("/secrets/"+secretName, ok(storedSecret())).
		route("/secrets", ok(storedSecret()))
}

func secretManifest(kind string) string {
	return "apiVersion: v1\nkind: " + kind + "\nmetadata:\n  name: " + secretName +
		"\nstringData:\n  password: " + typedPassword + "\n"
}

func assertNoValues(t *testing.T, output string, values ...string) {
	t.Helper()
	for _, value := range values {
		for _, form := range []string{value, b64(value)} {
			if strings.Contains(output, form) {
				t.Errorf("output carries the value %q as %q:\n%s", value, form, output)
			}
		}
	}
}

func TestResourcesGetHidesSecretValuesAndKeepsTheirKeys(t *testing.T) {
	for _, kind := range []string{"Secret", "secret", "secrets"} {
		t.Run(kind, func(t *testing.T) {
			out := call(t, secretPlatform(t).tools(t, "demo", "tok"),
				basetools.ResourcesGetToolName, `{"version":"v1","kind":"`+kind+`","name":"db"}`)

			assertNoValues(t, out, storedPassword, storedCert)
			for _, key := range []string{"password:", "tls.crt:"} {
				if !strings.Contains(out, key) {
					t.Errorf("the key %q is missing:\n%s", key, out)
				}
			}
		})
	}
}

// A kind that only shares the name keeps its fields: what is hidden is the
// platform's own Secret, not any field called data.
func TestResourcesGetLeavesOtherKindsAlone(t *testing.T) {
	p := newPlatform(t).
		route("/api/v1", ok(`{"resources":[{"name":"configmaps","kind":"ConfigMap","namespaced":true}]}`)).
		route("/configmaps/settings", ok(`{"apiVersion":"v1","kind":"ConfigMap",
			"metadata":{"name":"settings"},"data":{"mode":"fast"}}`))
	out := call(t, p.tools(t, "demo", "tok"), basetools.ResourcesGetToolName,
		`{"version":"v1","kind":"ConfigMap","name":"settings"}`)
	if !strings.Contains(out, "mode: fast") {
		t.Fatalf("out = %s", out)
	}
}

// Some clients keep a copy of the whole object in an annotation of their own,
// and that copy goes stale: it can hold a value the Secret no longer does, so
// comparing it with the current ones is not enough.
func TestResourcesGetHidesASecretsAnnotationValues(t *testing.T) {
	const previous = "previous-hunter1"
	for name, copied := range map[string]string{
		"current value":  `{"data":{"password":"` + b64(storedPassword) + `"}}`,
		"previous value": `{"data":{"password":"` + b64(previous) + `"}}`,
		"typed value":    `{"stringData":{"password":"` + previous + `"}}`,
	} {
		t.Run(name, func(t *testing.T) {
			p := newPlatform(t).
				route("/api/v1", ok(secretDiscovery)).
				route("/secrets/"+secretName, ok(strings.Replace(storedSecret(), `"name":"db"`,
					`"name":"db","annotations":{"kapp.k14s.io/original":`+quote(copied)+`}`, 1)))
			out := call(t, p.tools(t, "demo", "tok"), basetools.ResourcesGetToolName,
				`{"version":"v1","kind":"Secret","name":"db"}`)
			assertNoValues(t, out, storedPassword, previous)
			if !strings.Contains(out, "kapp.k14s.io/original:") {
				t.Errorf("the annotation's key is missing:\n%s", out)
			}
		})
	}
}

// A label is free text too, so a Secret's are hidden wherever they are shown.
func TestASecretsLabelValuesAreHiddenInGetAndList(t *testing.T) {
	labelled := strings.Replace(storedSecret(), `"name":"db"`,
		`"name":"db","labels":{"team":"`+storedPassword+`"}`, 1)
	p := newPlatform(t).
		route("/api/v1", ok(secretDiscovery)).
		route("/secrets/"+secretName, ok(labelled)).
		route("/secrets", ok(`{"items":[`+labelled+`]}`))

	for tool, input := range map[string]string{
		basetools.ResourcesGetToolName:  `{"version":"v1","kind":"Secret","name":"db"}`,
		basetools.ResourcesListToolName: `{"version":"v1","kind":"secrets"}`,
	} {
		t.Run(tool, func(t *testing.T) {
			out := call(t, p.tools(t, "demo", "tok"), tool, input)
			assertNoValues(t, out, storedPassword, storedCert)
			for _, want := range []string{secretName, "team", "(hidden)"} {
				if !strings.Contains(out, want) {
					t.Errorf("%q is missing:\n%s", want, out)
				}
			}
		})
	}
}

// A Secret is added and changed on its own page, so its value never has to
// pass through a conversation.
func TestSecretsCannotBeWrittenAndThePersonIsToldWhereTo(t *testing.T) {
	for _, tool := range []string{basetools.ResourcesValidateToolName, basetools.ResourcesPlanToolName} {
		for _, kind := range []string{"Secret", "secrets"} {
			t.Run(tool+"/"+kind, func(t *testing.T) {
				p := secretPlatform(t)
				raw := call(t, p.writeTools(t, "demo", "tok"), tool, manifestsInput(secretManifest(kind)))

				assertNoValues(t, raw, storedPassword, storedCert, typedPassword)
				out := decodeInto[basetools.PlanOutput](t, raw)
				if out.Valid || out.PlanToken != "" || len(out.Results[0].Errors) != 1 {
					t.Fatalf("out = %+v, want one refusal and no token", out)
				}
				assertPointsToSecretsPage(t, out.Results[0].Errors[0].Message)
				assertSecretNeverTouched(t, p)
			})
		}
	}
}

// The whole plan is refused, so the person never agrees to a change that
// would quietly leave the Secret out.
func TestAPlanHoldingASecretMintsNoToken(t *testing.T) {
	p := writePlatform(t).route("/api/v1", ok(secretDiscovery))
	out := planOf(t, p.writeTools(t, "demo", "tok"), workloadManifest, secretManifest("Secret"))
	if out.Valid || out.PlanToken != "" {
		t.Fatalf("out = %+v, want no token", out)
	}
	if !out.Results[0].Valid || out.Results[1].Valid {
		t.Fatalf("results = %+v, want only the Secret refused", out.Results)
	}
	assertPointsToSecretsPage(t, out.Results[1].Errors[0].Message)
}

// The Secrets page and datumctl cover the default namespace only, so neither
// is offered for a Secret anywhere else.
func TestASecretInAnotherNamespaceIsNotSentWhereItCannotBeChanged(t *testing.T) {
	p := secretPlatform(t)
	manifest := strings.Replace(secretManifest("Secret"), "  name: db\n", "  name: db\n  namespace: team-a\n", 1)
	out := planOf(t, p.writeTools(t, "demo", "tok"), manifest)

	if out.Valid || out.PlanToken != "" || len(out.Results[0].Errors) != 1 {
		t.Fatalf("out = %+v, want one refusal and no token", out)
	}
	message := out.Results[0].Errors[0].Message
	if strings.Contains(message, "/project/demo/secrets") {
		t.Errorf("message = %q, want no page that cannot hold this Secret", message)
	}
	for _, want := range []string{`"team-a"`, `only the "default" namespace`} {
		if !strings.Contains(message, want) {
			t.Errorf("message = %q, want it to name %q", message, want)
		}
	}
	assertSecretNeverTouched(t, p)
}

func TestApplyRefusesASecret(t *testing.T) {
	p := secretPlatform(t)
	message := callErr(t, p.writeTools(t, "demo", "tok"), basetools.ResourcesApplyToolName,
		applyInput("any.token", secretManifest("Secret")))

	assertNoValues(t, message, storedPassword, typedPassword)
	assertPointsToSecretsPage(t, message)
	if !strings.Contains(message, "nothing was changed") || strings.Contains(message, "could not be read") {
		t.Errorf("message = %q, want a refusal rather than an unreadable manifest", message)
	}
	assertSecretNeverTouched(t, p)
}

func assertPointsToSecretsPage(t *testing.T, message string) {
	t.Helper()
	for _, want := range []string{"Secrets page", "/project/demo/secrets"} {
		if !strings.Contains(message, want) {
			t.Errorf("message = %q, want it to name %q", message, want)
		}
	}
}

func assertSecretNeverTouched(t *testing.T, p *platform) {
	t.Helper()
	for _, r := range p.seen() {
		if strings.Contains(r.path, "/secrets") {
			t.Errorf("the platform was asked about the Secret: %s %s", r.method, r.path)
		}
	}
}
