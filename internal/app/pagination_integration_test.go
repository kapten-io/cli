package app

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/kapten-io/cli/internal/contextstore"
	"github.com/kapten-io/cli/internal/credentialstore"
)

// pagedProjects answers GET /project with one project per page, over the
// given number of pages, and links the next page as the Engine does.
func pagedProjects(t *testing.T, total int) (*httptest.Server, func() []string) {
	t.Helper()
	var mutex sync.Mutex
	var pages []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/project" {
			http.NotFound(w, r)
			return
		}
		page := r.URL.Query().Get("page[number]")
		mutex.Lock()
		pages = append(pages, page)
		mutex.Unlock()
		number := 1
		if page != "" {
			number, _ = strconv.Atoi(page)
		}
		next := any(nil)
		if number < total {
			next = number + 1
			w.Header().Set("Link", fmt.Sprintf(`<?page%%5Bnumber%%5D=%d>; rel="next"`, number+1))
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"records": []any{map[string]any{
				"id":   fmt.Sprintf("00000000-0000-4000-8000-%012d", number),
				"name": fmt.Sprintf("project-%02d", number),
			}},
			"pagination": map[string]any{"total_records": total, "current_page": number, "total_pages": total, "next_page": next, "prev_page": nil},
		})
	}))
	t.Cleanup(server.Close)
	t.Setenv("KAPTEN_CONFIG_DIR", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	t.Setenv("KAPTEN_API_URL", server.URL)
	if err := contextstore.Save(contextstore.Config{Version: 1, Active: "paged", Contexts: []contextstore.Context{{Name: "paged", APIURL: server.URL, CredentialKey: "paged"}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := credentialstore.New("kapten", contextstore.CredentialsPath()).Set("paged", keyed(t, credentialstore.Token{AccessToken: "paged-token", TokenType: "Bearer"})); err != nil {
		t.Fatal(err)
	}
	return server, func() []string {
		mutex.Lock()
		defer mutex.Unlock()
		return append([]string(nil), pages...)
	}
}

func TestListShowsEveryPageIntegration(t *testing.T) {
	_, pages := pagedProjects(t, 2)
	var out, diagnostics bytes.Buffer
	if err := New(&out, &diagnostics).Run([]string{"kapten", "projects", "list", "--rsh-no-cache"}); err != nil {
		t.Fatalf("list failed: %v; %s", err, &diagnostics)
	}
	for _, name := range []string{"project-01", "project-02"} {
		if !strings.Contains(out.String(), name) {
			t.Fatalf("output misses %s: %s", name, &out)
		}
	}
	if got := strings.Join(pages(), ","); got != ",2" {
		t.Fatalf("pages requested = %q, want the first page, then 2", got)
	}
}

func TestListJSONHoldsEveryPageIntegration(t *testing.T) {
	pagedProjects(t, 2)
	var out, diagnostics bytes.Buffer
	if err := New(&out, &diagnostics).Run([]string{"kapten", "projects", "list", "--rsh-no-cache", "-o", "json"}); err != nil {
		t.Fatalf("list failed: %v; %s", err, &diagnostics)
	}
	if !strings.Contains(out.String(), "project-01") || !strings.Contains(out.String(), "project-02") {
		t.Fatalf("JSON misses a page: %s", &out)
	}
	var body struct {
		Records    []any          `json:"records"`
		Pagination map[string]any `json:"pagination"`
	}
	if err := json.Unmarshal(out.Bytes(), &body); err != nil {
		t.Fatalf("JSON output: %v; %s", err, &out)
	}
	if len(body.Records) != 2 || body.Pagination["next_page"] != nil {
		t.Fatalf("records = %d, next_page = %v; want 2 records and no page left", len(body.Records), body.Pagination["next_page"])
	}
}

func TestListShowsMoreThanTwentyFivePagesIntegration(t *testing.T) {
	_, pages := pagedProjects(t, 30)
	var out, diagnostics bytes.Buffer
	if err := New(&out, &diagnostics).Run([]string{"kapten", "projects", "list", "--rsh-no-cache", "-o", "json"}); err != nil {
		t.Fatalf("list failed: %v; %s", err, &diagnostics)
	}
	if !strings.Contains(out.String(), "project-30") || len(pages()) != 30 {
		t.Fatalf("pages requested = %d, want 30; %s", len(pages()), &diagnostics)
	}
}

func TestListKeepsAPageCapAskedForIntegration(t *testing.T) {
	for _, test := range []struct {
		total    int
		requests int
		next     any
	}{
		{total: 5, requests: 3, next: float64(4)},
		{total: 2, requests: 2, next: nil},
	} {
		_, pages := pagedProjects(t, test.total)
		var out, diagnostics bytes.Buffer
		if err := New(&out, &diagnostics).Run([]string{"kapten", "projects", "list", "--rsh-no-cache", "--rsh-max-pages", "3", "-o", "json"}); err != nil {
			t.Fatalf("list failed: %v; %s", err, &diagnostics)
		}
		if got := len(pages()); got != test.requests {
			t.Fatalf("%d pages: pages requested = %d, want %d", test.total, got, test.requests)
		}
		var body struct {
			Pagination map[string]any `json:"pagination"`
		}
		if err := json.Unmarshal(out.Bytes(), &body); err != nil {
			t.Fatalf("JSON output: %v; %s", err, &out)
		}
		if body.Pagination["next_page"] != test.next {
			t.Fatalf("%d pages: next_page = %v, want %v", test.total, body.Pagination["next_page"], test.next)
		}
	}
}

func TestListOfOnePageIntegration(t *testing.T) {
	_, pages := pagedProjects(t, 3)
	var out, diagnostics bytes.Buffer
	if err := New(&out, &diagnostics).Run([]string{"kapten", "-o", "json", "projects", "list", "--rsh-no-cache", "--page-number", "2"}); err != nil {
		t.Fatalf("list failed: %v; %s", err, &diagnostics)
	}
	if strings.Contains(out.String(), "project-01") || !strings.Contains(out.String(), "project-02") {
		t.Fatalf("output = %s, want page 2 only", &out)
	}
	if got := strings.Join(pages(), ","); got != "2" {
		t.Fatalf("pages requested = %s, want 2", got)
	}
}
