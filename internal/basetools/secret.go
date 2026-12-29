package basetools

import (
	"encoding/base64"
	"fmt"
	"net/url"
	"strconv"
	"strings"

	"github.com/milo-os/assistant/internal/projectapi"
)

// A tool's output goes to the model, and an answer that repeats it is stored
// where people without access to the Secret can read it. So a Secret can be
// read here without its values, and is added or changed on its own page
// rather than through a conversation.

// hiddenValue stands in for a Secret's value.
const hiddenValue = "(hidden)"

const (
	secretData       = "data"
	secretStringData = "stringData"

	// minQuotedLine is the shortest line of a multi-line value looked for on
	// its own. Anything shorter turns up in unrelated text.
	minQuotedLine = 8
)

func isSecret(r projectapi.Resource) bool { return r.Group == "" && r.Kind == "Secret" }

// secretRefusal answers any attempt to write a Secret. It gives the page's
// path without a host, which differs between environments.
func secretRefusal(project string) string {
	return fmt.Sprintf("Secrets cannot be added or changed here, so that their values stay out of the "+
		"conversation. Point the person to this project's Secrets page in the cloud portal, at "+
		"/project/%s/secrets. Do not ask for the value or repeat it. If other resources were part of "+
		"this change, leave the Secret out and carry on with those", url.PathEscape(project))
}

// hideSecretValues returns obj with every value replaced by [hiddenValue], and
// with it any annotation that repeats one.
func hideSecretValues(obj projectapi.Object) projectapi.Object {
	out := deepCopy(obj)
	annotations, _ := projectapi.NestedMap(out, "metadata", "annotations")
	for key, value := range annotations {
		if text, _ := value.(string); repeatsSecretValue(text, obj) {
			annotations[key] = hiddenValue
		}
	}
	for _, field := range []string{secretData, secretStringData} {
		values, _ := projectapi.NestedMap(out, field)
		for key := range values {
			values[key] = hiddenValue
		}
	}
	return out
}

// repeatsSecretValue reports whether text holds one of secret's values.
func repeatsSecretValue(text string, secret projectapi.Object) bool {
	for _, field := range []string{secretData, secretStringData} {
		values, _ := projectapi.NestedMap(secret, field)
		for _, value := range values {
			written, _ := value.(string)
			for _, form := range formsOf(written) {
				if strings.Contains(text, form) {
					return true
				}
			}
		}
	}
	return false
}

// formsOf lists how text could spell a value: as written, encoded, decoded,
// trimmed, escaped the way a quoted value is, or one line of it.
func formsOf(value string) []string {
	plain := []string{value}
	if decoded, err := base64.StdEncoding.DecodeString(value); err == nil {
		plain = append(plain, string(decoded))
	}
	var forms []string
	add := func(form string) {
		if form != "" {
			forms = append(forms, form)
		}
	}
	for _, text := range plain {
		trimmed := strings.TrimSpace(text)
		add(trimmed)
		add(escaped(trimmed))
		add(base64.StdEncoding.EncodeToString([]byte(text)))
		for _, line := range strings.Split(trimmed, "\n") {
			if line = strings.TrimSpace(line); len(line) >= minQuotedLine {
				add(line)
			}
		}
	}
	return forms
}

func escaped(value string) string {
	quoted := strconv.Quote(value)
	return quoted[1 : len(quoted)-1]
}
