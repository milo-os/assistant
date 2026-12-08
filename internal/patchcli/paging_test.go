package patchcli

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
)

// pagingAPI serves n conversations, newest first, honoring limit and
// continue the way the apiserver does (milo-os/assistant#100). The token is
// the index of the next row. With legacy set it behaves like a server from
// before paging: at most 100 rows, no continue, whatever was asked.
type pagingAPI struct {
	srv      *httptest.Server
	n        int
	legacy   bool
	stuck    bool // hand back the same continue token forever
	requests []string
}

func newPagingAPI(t *testing.T, n int) *pagingAPI {
	t.Helper()
	api := &pagingAPI{n: n}
	api.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		api.requests = append(api.requests, r.URL.RawQuery)
		q := r.URL.Query()
		start, _ := strconv.Atoi(q.Get("continue"))
		limit, _ := strconv.Atoi(q.Get("limit"))
		if api.legacy || limit <= 0 {
			start, limit = 0, 100
		}
		end := min(start+limit, api.n)
		var items []map[string]any
		for i := start; i < end; i++ {
			items = append(items, map[string]any{
				"metadata": map[string]any{"name": fmt.Sprintf("ctx-%03d", api.n-1-i)},
				"status":   map[string]any{"title": "t"},
			})
		}
		meta := map[string]any{}
		switch {
		case api.stuck:
			meta["continue"] = "again"
		case !api.legacy && end < api.n:
			meta["continue"] = strconv.Itoa(end)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"kind": "ConversationList", "metadata": meta, "items": items})
	}))
	t.Cleanup(api.srv.Close)
	return api
}

func (api *pagingAPI) invocation() Invocation {
	return Invocation{Kind: KindConvList, Project: "demo", APIHost: api.srv.URL, Token: StaticToken("tok")}
}

func TestConversationsListPagesPastOneHundred(t *testing.T) {
	api := newPagingAPI(t, 1203)
	var out capture
	if code := api.invocation().Execute(context.Background(), &out); code != 0 {
		t.Fatalf("code = %d, stderr %s", code, out.err.String())
	}
	if len(api.requests) != 3 {
		t.Fatalf("made %d requests, want 3 pages of 500: %v", len(api.requests), api.requests)
	}
	if api.requests[1] != "continue=500&limit=500" {
		t.Errorf("second request = %q, want the first page's continue", api.requests[1])
	}
	rows := strings.Count(out.out.String(), "\nctx-")
	if rows != 1203 {
		t.Fatalf("printed %d rows, want 1203", rows)
	}
	for _, id := range []string{"ctx-1202", "ctx-000", "ctx-700"} {
		if !strings.Contains(out.out.String(), id) {
			t.Errorf("listing is missing %s", id)
		}
	}
}

func TestConversationsListJSONIsOneCompleteList(t *testing.T) {
	api := newPagingAPI(t, 501)
	inv := api.invocation()
	inv.JSON = true
	var out capture
	if code := inv.Execute(context.Background(), &out); code != 0 {
		t.Fatalf("code = %d, stderr %s", code, out.err.String())
	}
	var list struct {
		Kind     string           `json:"kind"`
		Metadata map[string]any   `json:"metadata"`
		Items    []map[string]any `json:"items"`
	}
	if err := json.Unmarshal([]byte(out.out.String()), &list); err != nil {
		t.Fatalf("output is not one JSON list: %v\n%s", err, out.out.String())
	}
	if list.Kind != "ConversationList" || len(list.Items) != 501 {
		t.Fatalf("got kind %q with %d items, want ConversationList with 501", list.Kind, len(list.Items))
	}
	if _, ok := list.Metadata["continue"]; ok {
		t.Errorf("combined list still carries a continue token: %v", list.Metadata)
	}
}

// A server from before paging sends no continue, so the CLI reads its one page
// and stops, as it always did.
func TestConversationsListAgainstAServerWithoutPaging(t *testing.T) {
	api := newPagingAPI(t, 250)
	api.legacy = true
	var out capture
	if code := api.invocation().Execute(context.Background(), &out); code != 0 {
		t.Fatalf("code = %d, stderr %s", code, out.err.String())
	}
	if len(api.requests) != 1 || strings.Count(out.out.String(), "\nctx-") != 100 {
		t.Fatalf("requests=%d rows=%d, want 1 request and 100 rows", len(api.requests), strings.Count(out.out.String(), "\nctx-"))
	}
}

func TestConversationsListStopsOnARepeatedToken(t *testing.T) {
	api := newPagingAPI(t, 10)
	api.stuck = true
	var out capture
	if code := api.invocation().Execute(context.Background(), &out); code != 1 {
		t.Fatalf("code = %d, want 1", code)
	}
	if !strings.Contains(out.err.String(), "repeated its continue token") || len(api.requests) != 2 {
		t.Fatalf("requests=%d stderr=%q", len(api.requests), out.err.String())
	}
}

// The resume picker reads the same complete listing as `conversations list`.
func TestPickerListLoadsEveryPage(t *testing.T) {
	api := newPagingAPI(t, 640)
	view := ReadView{apiHost: api.srv.URL, token: StaticToken("tok")}
	m := &chatModel{ctx: context.Background(), view: view, project: "demo"}
	msg, ok := m.loadPickerList()().(pickerListMsg)
	if !ok || msg.err != nil {
		t.Fatalf("picker load = %+v", msg)
	}
	if len(msg.items) != 640 {
		t.Fatalf("picker got %d conversations, want 640", len(msg.items))
	}
}
