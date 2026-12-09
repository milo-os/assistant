package conversation

import (
	"encoding/base64"
	"encoding/json"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"

	"github.com/milo-os/assistant/internal/history"
)

// defaultListLimit is the page size of a List that names no limit. It matches
// the store's own default, which every List was capped at before paging, so
// a client that never sends limit or continue sees the same first page.
const defaultListLimit = 100

// maxListLimit caps how many rows one page holds, whatever limit asks for.
// A larger limit is served in pages of this size, each with a continue
// token, which the Kubernetes list contract allows: limit is a ceiling, and
// continue, not a short page, is what says more rows follow. The cap bounds
// what one request reads and holds in memory, and keeps the one-row
// lookahead List adds from overflowing int on a limit near MaxInt64.
const maxListLimit = 1000

// continueTokenVersion is the only token shape this server reads. A future
// shape bumps it, and a token of another version is a BadRequest, as the
// Kubernetes list contract allows for a continue the server cannot use.
const continueTokenVersion = 1

// continueToken is what a List's metadata.continue carries: a keyset cursor,
// the (lastActiveAt, name) of the last row returned, plus the archive side it
// was issued for. It is opaque to clients: base64url of this JSON.
//
// Nothing about it expires. It names a position in the order rather than a
// snapshot, so the page after it is whatever follows that position now. That
// is why the side is in the token: the same position on the other side of the
// archive is a different listing, and silently answering it would hand the
// client rows from a list it did not start.
type continueToken struct {
	Version      int       `json:"v"`
	Archived     bool      `json:"archived,omitempty"`
	LastActiveAt time.Time `json:"lastActiveAt"`
	Name         string    `json:"name"`
}

// encodeContinue builds the token that resumes a listing after c.
func encodeContinue(c history.Conversation, archived bool) string {
	b, _ := json.Marshal(continueToken{
		Version:      continueTokenVersion,
		Archived:     archived,
		LastActiveAt: c.LastActiveAt,
		Name:         c.ContextID,
	})
	return base64.RawURLEncoding.EncodeToString(b)
}

// decodeContinue reads a continue token for a listing of the given archive
// side. Every way a token can be unusable is a BadRequest that says to start
// the listing again, since there is nothing else a client can do about it.
func decodeContinue(token string, archived bool) (*history.ListCursor, error) {
	invalid := func(why string) error {
		return apierrors.NewBadRequest("invalid continue token: " + why + "; list again without continue")
	}
	b, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil {
		return nil, invalid("not base64url")
	}
	var t continueToken
	if err := json.Unmarshal(b, &t); err != nil {
		return nil, invalid("not a conversations continue token")
	}
	if t.Version != continueTokenVersion {
		return nil, invalid("unsupported version")
	}
	if t.Name == "" || t.LastActiveAt.IsZero() {
		return nil, invalid("incomplete")
	}
	if t.Archived != archived {
		return nil, invalid("issued for the other spec.archived listing")
	}
	return &history.ListCursor{LastActiveAt: t.LastActiveAt, ContextID: t.Name}, nil
}
