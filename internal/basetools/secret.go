package basetools

import (
	"fmt"
	"net/url"

	"github.com/milo-os/assistant/internal/projectapi"
)

// A tool's output goes to the model, and an answer that repeats it is stored
// where people without access to the Secret can read it. So a Secret can be
// read here without its values, and is added or changed on its own page
// rather than through a conversation.

// hiddenValue stands in for a Secret's value.
const hiddenValue = "(hidden)"

func isSecret(r projectapi.Resource) bool { return r.Group == "" && r.Kind == "Secret" }

// secretRefusal answers any attempt to write a Secret. The portal's page holds
// the default namespace only, so a Secret elsewhere is sent to datumctl. The
// page's path has no host because that differs between environments.
func secretRefusal(project, namespace string) string {
	where := fmt.Sprintf("Point the person to this project's Secrets page in the cloud portal, at "+
		"/project/%s/secrets", url.PathEscape(project))
	if namespace != defaultNamespace {
		where = fmt.Sprintf("The cloud portal does not show Secrets in the namespace %q, so tell the person "+
			"to make this change themselves with datumctl, using --project %s --namespace %s",
			namespace, project, namespace)
	}
	return "Secrets cannot be added or changed here, so that their values stay out of the conversation. " +
		where + ". Do not ask for the value or repeat it. If other resources were part of this change, " +
		"leave the Secret out and carry on with those"
}

// hideSecretValues returns obj with every value replaced by [hiddenValue].
// Annotations are hidden too: a client can keep a copy of the whole object in
// one, and that copy can hold a value the Secret no longer does.
func hideSecretValues(obj projectapi.Object) projectapi.Object {
	out := deepCopy(obj)
	for _, path := range [][]string{{"data"}, {"stringData"}, {"metadata", "annotations"}} {
		values, _ := projectapi.NestedMap(out, path...)
		for key := range values {
			values[key] = hiddenValue
		}
	}
	return out
}
