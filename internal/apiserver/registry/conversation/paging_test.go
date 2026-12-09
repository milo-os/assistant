package conversation

import (
	"context"
	"encoding/base64"
	"fmt"
	"math"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metainternalversion "k8s.io/apimachinery/pkg/apis/meta/internalversion"
	"k8s.io/apimachinery/pkg/fields"

	"github.com/milo-os/assistant/internal/history"
	"github.com/milo-os/assistant/pkg/apis/assistant"
)

// pagingStore is a real MemoryStore holding n conversations in project demo,
// c000 the oldest.
func pagingStore(t *testing.T, n int) *history.MemoryStore {
	t.Helper()
	s := history.NewMemoryStore()
	for i := 0; i < n; i++ {
		if err := s.Append(context.Background(), "demo", fmt.Sprintf("c%03d", i), history.Turn{UserText: "u", AssistantText: "a"}); err != nil {
			t.Fatal(err)
		}
	}
	return s
}

func listPage(t *testing.T, r *ConversationREST, opts *metainternalversion.ListOptions) *assistant.ConversationList {
	t.Helper()
	obj, err := r.List(nsCtx("demo"), opts)
	if err != nil {
		t.Fatalf("List(%+v): %v", opts, err)
	}
	return obj.(*assistant.ConversationList)
}

// The bug in milo-os/assistant#100: a project with more than 100
// conversations listed 100 and gave no sign that more existed.
func TestConversationListPagesPastOneHundred(t *testing.T) {
	r := NewConversationREST(pagingStore(t, 250))

	seen := map[string]bool{}
	var sizes []int
	opts := &metainternalversion.ListOptions{}
	for {
		page := listPage(t, r, opts)
		sizes = append(sizes, len(page.Items))
		for _, c := range page.Items {
			if seen[c.Name] {
				t.Fatalf("%s listed twice", c.Name)
			}
			seen[c.Name] = true
		}
		if page.Continue == "" {
			break
		}
		if len(sizes) > 10 {
			t.Fatal("paging did not terminate")
		}
		opts = &metainternalversion.ListOptions{Continue: page.Continue}
	}
	if len(seen) != 250 {
		t.Fatalf("listed %d conversations, want 250", len(seen))
	}
	if fmt.Sprint(sizes) != "[100 100 50]" {
		t.Fatalf("page sizes = %v, want [100 100 50] at the default limit", sizes)
	}
}

// A client that never sends limit or continue gets what it always got.
func TestConversationListDefaultPageIsTheOldFirstHundred(t *testing.T) {
	r := NewConversationREST(pagingStore(t, 150))
	page := listPage(t, r, nil)
	if len(page.Items) != 100 || page.Items[0].Name != "c149" || page.Items[99].Name != "c050" {
		t.Fatalf("default page = %d items from %s, want the newest 100", len(page.Items), page.Items[0].Name)
	}
	if page.Continue == "" {
		t.Fatal("no continue on a page with more rows after it")
	}
}

// continue is set exactly when another row follows, never for an empty page.
func TestConversationListContinueOnlyWhenMoreRemain(t *testing.T) {
	r := NewConversationREST(pagingStore(t, 6))
	if page := listPage(t, r, &metainternalversion.ListOptions{Limit: 6}); page.Continue != "" {
		t.Fatalf("exact-fit page carries continue %q", page.Continue)
	}
	page := listPage(t, r, &metainternalversion.ListOptions{Limit: 5})
	if page.Continue == "" {
		t.Fatal("no continue with one row left")
	}
	last := listPage(t, r, &metainternalversion.ListOptions{Limit: 5, Continue: page.Continue})
	if len(last.Items) != 1 || last.Items[0].Name != "c000" || last.Continue != "" {
		t.Fatalf("last page = %+v, want only c000 and no continue", last)
	}
}

func TestConversationListPagesTheArchive(t *testing.T) {
	s := pagingStore(t, 9)
	for i := 0; i < 9; i += 2 {
		if err := s.SetArchived(context.Background(), "demo", fmt.Sprintf("c%03d", i), true); err != nil {
			t.Fatal(err)
		}
	}
	r := NewConversationREST(s)
	archived := fields.ParseSelectorOrDie("spec.archived=true")
	total := 0
	opts := &metainternalversion.ListOptions{Limit: 2, FieldSelector: archived}
	for i := 0; i < 10; i++ {
		page := listPage(t, r, opts)
		total += len(page.Items)
		if page.Continue == "" {
			break
		}
		opts = &metainternalversion.ListOptions{Limit: 2, FieldSelector: archived, Continue: page.Continue}
	}
	if total != 5 {
		t.Fatalf("archived listing = %d rows, want 5", total)
	}
}

func TestConversationListRejectsUnusableContinue(t *testing.T) {
	r := NewConversationREST(pagingStore(t, 3))
	page := listPage(t, r, &metainternalversion.ListOptions{Limit: 1})
	if page.Continue == "" {
		t.Fatal("no continue to test with")
	}
	b64 := func(s string) string { return base64.RawURLEncoding.EncodeToString([]byte(s)) }
	cases := map[string]*metainternalversion.ListOptions{
		"other archive side": {Continue: page.Continue, FieldSelector: fields.ParseSelectorOrDie("spec.archived=true")},
		"not base64":         {Continue: "%%%"},
		"not json":           {Continue: b64("nope")},
		"other version":      {Continue: b64(`{"v":2,"lastActiveAt":"2026-12-08T00:00:00Z","name":"c1"}`)},
		"no name":            {Continue: b64(`{"v":1,"lastActiveAt":"2026-12-08T00:00:00Z"}`)},
		"no time":            {Continue: b64(`{"v":1,"name":"c1"}`)},
	}
	for name, opts := range cases {
		if _, err := r.List(nsCtx("demo"), opts); !apierrors.IsBadRequest(err) {
			t.Errorf("%s: err = %v, want BadRequest", name, err)
		}
	}
}

// A valid limit can be as large as int64 allows. Adding the one-row
// lookahead to it used to overflow into a negative store limit, which ended
// the list early with no continue. Any limit above maxListLimit is served
// in pages of maxListLimit, each with a continue, until every row is read.
func TestConversationListLargeLimitPagesEverything(t *testing.T) {
	const total = maxListLimit + 1
	for _, limit := range []int64{math.MaxInt64, math.MaxInt64 - 1, math.MaxInt32 + 1, maxListLimit + 1} {
		t.Run(fmt.Sprint(limit), func(t *testing.T) {
			r := NewConversationREST(pagingStore(t, total))
			first := listPage(t, r, &metainternalversion.ListOptions{Limit: limit})
			if len(first.Items) != maxListLimit || first.Continue == "" {
				t.Fatalf("first page = %d items, continue %q; want %d and a continue", len(first.Items), first.Continue, maxListLimit)
			}
			rest := listPage(t, r, &metainternalversion.ListOptions{Limit: limit, Continue: first.Continue})
			if len(rest.Items) != 1 || rest.Items[0].Name != "c000" || rest.Continue != "" {
				t.Fatalf("second page = %+v, want only c000 and no continue", rest)
			}
		})
	}
}

// The store is never asked for more than one row past the capped page.
func TestConversationListCapsTheStoreLimit(t *testing.T) {
	reader := archiveFixture()
	r := NewConversationREST(reader)
	listNames(t, r, &metainternalversion.ListOptions{Limit: math.MaxInt64})
	if reader.lastList.Limit != maxListLimit+1 {
		t.Fatalf("store asked for limit %d, want %d", reader.lastList.Limit, maxListLimit+1)
	}
}
